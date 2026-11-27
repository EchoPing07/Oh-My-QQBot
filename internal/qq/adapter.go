package qq

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
)

// Adapter 把 QQ 网关、编解码、发送器组装成一个可用的适配器。
//
// 对应 MaiBot-QQ-Adapter 插件里的 handle_qq_official_gateway。
type Adapter struct {
	client  *Client
	gateway *Gateway
	sender  *Sender
	log     *logx.Logger

	// dispatcher 是入站事件的有界 worker（见 inbound.go）。
	//
	// 网关读循环里只做入队，真正的处理（下载附件、查群名、头像）
	// 在 worker 里跑，避免一条 10 张图的消息把读循环按住几百秒。
	dispatcher *inboundDispatcher

	// deduper 是入站去重器（见 inbound.go 的 inboundDeduper）。
	deduper *inboundDeduper

	// onMessage 是入站回调，由 app 层注入。
	onMessage func(msg *domain.Message, scene, target, accountID string)

	mu      sync.Mutex
	account string
	name    string

	// aliasNames 是 bot.alias_names，用于提及判定。
	// 空表示只按主名字判断。
	aliasNames []string

	// 管理命令回调，处理 /assign_id 这类命令。
	onCommand func(msg *domain.Message, scene, target string) bool

	// baseCtx 是事件回调可用的生命周期 context，由 Run 注入。
	// 入站附件下载要挂一个能随进程退出而取消的 context，
	// 但 handleEvent 本身没有 ctx 参数。
	baseCtx context.Context

	wg sync.WaitGroup
}

// NewAdapter 创建适配器。
//
// intents 来自配置 qq.intents；<= 0 时网关自己取默认值。
func NewAdapter(client *Client, intents int) *Adapter {
	a := &Adapter{
		client:  client,
		sender:  NewSender(client),
		log:     logx.Get("qq.adapter"),
		baseCtx: context.Background(),
		deduper: newInboundDeduper(inboundDedupeTTL, inboundDedupeMax),
	}
	// 网关回调只负责入队（非阻塞），处理在 worker 里做。
	a.dispatcher = newInboundDispatcher(a.handleEvent, a.log)
	a.gateway = NewGateway(client, intents, a.enqueueEvent)
	return a
}

// SetAliasNames 注入机器人的别名列表。
//
// 别名只用于「有没有人提到机器人」的判定，不参与 at 段的展示名。
// 参考实现 scenes/mentions.py:26 是 `keywords = [nickname] + alias_names`。
//
// 必须在 Run 之前调用（app 启动时注入一次）。这里用锁保护是因为
// handleEvent 在网关协程读，注入在主协程写。
func (a *Adapter) SetAliasNames(names []string) {
	clean := make([]string, 0, len(names))
	for _, n := range names {
		if s := strings.TrimSpace(n); s != "" {
			clean = append(clean, s)
		}
	}
	a.mu.Lock()
	a.aliasNames = clean
	a.mu.Unlock()
}

// OnMessage 注册入站消息回调。
func (a *Adapter) OnMessage(fn func(msg *domain.Message, scene, target, accountID string)) {
	a.onMessage = fn
}

// OnCommand 注册管理命令回调。
// 返回 true 表示已处理，消息不再进入聊天流。
func (a *Adapter) OnCommand(fn func(msg *domain.Message, scene, target string) bool) {
	a.onCommand = fn
}

// Sender 返回发送器，供 agent 层使用。
func (a *Adapter) Sender() *Sender { return a.sender }

// AccountID 返回机器人账号。
func (a *Adapter) AccountID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.account
}

// BotName 返回机器人名字。
func (a *Adapter) BotName() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.name
}

// botNames 返回主名字 + 全部别名，供提及判定使用。
//
// 主名字必须排第一：Decode 里用它作 at 段的展示名。
func (a *Adapter) botNames() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.aliasNames)+1)
	if a.name != "" {
		out = append(out, a.name)
	}
	out = append(out, a.aliasNames...)
	return out
}

// Run 启动网关。阻塞直到 ctx 取消。
func (a *Adapter) Run(ctx context.Context, reconnectDelay time.Duration) error {
	// 等 READY 事件回填账号后，把账号同步给发送器与上层。
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.syncAccountLoop(ctx)
	}()

	hctx, cancel := context.WithCancel(ctx)
	defer cancel()

	a.mu.Lock()
	a.baseCtx = hctx
	a.mu.Unlock()

	// worker 必须在网关开始推事件之前起来，否则早期事件会退化同步执行。
	//
	// defer Stop 不能省：Run 返回后 hctx 会被 cancel、worker 自然退出，
	// 但 dispatcher.started 仍是 true —— 之后再调一次 Run（宿主重启驱动）
	// 就会因为 started 而跳过启动，事件全落进没有人消费的队列里，
	// 表现是「重启后机器人完全不理人，日志里只有一条队列已满」。
	a.dispatcher.Start(hctx)
	defer a.dispatcher.Stop()

	return a.gateway.Run(hctx, reconnectDelay)
}

// syncAccountLoop 轮询等待 READY，把账号信息同步出来。
func (a *Adapter) syncAccountLoop(ctx context.Context) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !a.gateway.Ready() {
				continue
			}
			id := a.gateway.BotID()
			name := a.gateway.BotName()
			if id == "" {
				continue
			}

			a.mu.Lock()
			changed := a.account != id
			a.account = id
			a.name = name
			a.mu.Unlock()

			if changed {
				a.log.Info("QQ 账号已就绪", "account", id, "name", name)
			}
			return
		}
	}
}

// Stop 停止适配器。
func (a *Adapter) Stop() {
	a.gateway.Stop()
	// worker 收尾：先把在跑的那条消息跑完，再退出。
	a.dispatcher.Stop()
	a.wg.Wait()
}

// enqueueEvent 是网关回调：只入队，绝不在这里做网络请求。
//
// 契约从「同步处理」改成「非阻塞入队」，理由见 inbound.go 文件头注释。
func (a *Adapter) enqueueEvent(ev GatewayEvent) {
	a.dispatcher.Submit(ev)
}

// handleEvent 处理网关推送的事件（在 worker 里执行）。
func (a *Adapter) handleEvent(ev GatewayEvent) {
	// 先无差别记录事件类型，用于确认「网关到底推送了哪些事件」。
	// intents 配得对不对，看这一行日志就知道。
	a.log.Debug("网关事件", "type", ev.Type, "seq", ev.Sequence)

	// 需要账号 ID 才能判断是否 @ 了机器人。没就绪时丢弃，README 的行为也是如此。
	accountID := a.gateway.BotID()
	if accountID == "" {
		a.log.Warn("收到消息事件但机器人身份未就绪，丢弃", "type", ev.Type)
		return
	}

	result, err := Decode(ev.Type, ev.Data, accountID, a.botNames())
	if err != nil {
		a.log.Warn("解码消息失败", "err", err, "type", ev.Type)
		return
	}

	msg := result.Message

	// 入站去重（§2.1）。
	//
	// 参考实现把 message_id 当 dedupe_key 交给宿主的 dedupe.py
	// （plugin.py:1129），语义是「同一条外部消息在 TTL 内只进 Core 一次」。
	// 触发场景都是真实存在的：适配器重试、网关重连后补发、双路径并存。
	//
	// 放在这里而不是更早（解码之前）有两个理由：
	//  1. 解码才能拿到 MessageID 与 ReceivedAt；
	//  2. 去重只在「真的要投递」时才需要，解码失败的路径本来就 return 了。
	//
	// 必须在 RecordInbound / onMessage 之前：重复投递的后果是
	// 又跑一轮 Planner、又回一条消息、又占一份被动额度。
	dedupeKey := inboundDedupeKey(msg, result.Scene, result.TargetID)
	if !a.deduper.markSeen(dedupeKey, time.Now()) {
		a.log.Debug("入站消息重复，已跳过",
			"msg_id", msg.MessageID, "scene", result.Scene, "user_id", msg.UserID)
		return
	}

	// 立刻下载图片/表情/语音附件。
	//
	// 必须在投递进聊天流之前做完：QQ 给的附件地址是有时效的签名 URL，
	// 晚点再取大概率 403。下载失败的段保留占位文本，不影响消息本身。
	a.mu.Lock()
	baseCtx := a.baseCtx
	a.mu.Unlock()
	hydrateInboundMedia(baseCtx, msg, a.log)

	// 引用里带的图片也要下（参考实现 quoted_media.py）。
	//
	// 单独处理而不是塞进 msg.Segments：塞进去会污染正文
	// （BuildPlainText 会把它们渲染成 [图片]，模型以为当前消息带图）。
	// 下载后的二进制挂到 Additional 之外的地方——用 msg 的一个临时字段
	// 不好，所以直接在下面把它们挂成 Additional 的媒体快照，供 prompt 层取用。
	if len(result.QuotedImages) > 0 {
		quoted := &domain.Message{Segments: result.QuotedImages}
		hydrateInboundMedia(baseCtx, quoted, a.log)
		// 只保留成功下载的那些。
		// 下载失败的段已经被换成纯文本占位（media.go 的 §2.9 改动），
		// Binary 为空，所以这里按二进制筛一遍即可。
		kept := make([]domain.Segment, 0, len(quoted.Segments))
		for _, seg := range quoted.Segments {
			if len(seg.Binary) > 0 {
				kept = append(kept, seg)
			}
		}
		if len(kept) > 0 {
			msg.QuotedImages = kept
			a.log.Debug("引用图片已下载", "count", len(kept), "msg_id", msg.MessageID)
		}
	}

	// 群名回填。
	//
	// 为什么需要：入站事件的 payload 里有时带 group_name，但**不保证**，
	// 缺了的话 WebUI 会话列表只能显示一串 group_openid。参考实现
	// （plugin.py:1370-1399）额外调 /v2/groups/{}/info 补齐。
	//
	// 放在这里而不是 codec 里：codec 是纯解码，不该发网络请求。
	// 放在投递进聊天流之前：聊天流拿到的 GroupName 就已经是补全过的。
	//
	// 失败只记 debug 日志、不做任何阻断 —— 群名是锦上添花，
	// 取不到就用原样的 openid（缓存已经保证不会每条消息都重试）。
	if msg.IsGroup && strings.TrimSpace(msg.GroupName) == "" && msg.GroupID != "" {
		if name, err := a.client.GetGroupName(baseCtx, msg.GroupID); err == nil && name != "" {
			msg.GroupName = name
		} else if err != nil {
			a.log.Debug("群名获取失败，继续用群 openid",
				"group", msg.GroupID, "err", err)
		}
	}

	// 记录被动回复窗口，后续发送可以用 msg_id 免额度。
	//
	// 注意这里传的是**本条入站消息自己的 ID**：被动额度属于「哪条入站消息」，
	// 不能拿同会话其它消息的额度顶替（参考实现 plugin.py:2038 的
	// 「只使用宿主明确传入的回复锚点，不借用同会话最近消息的额度」）。
	a.sender.RecordInbound(result.Scene, result.TargetID, msg.MessageID, time.Now())

	// 头像回填。
	//
	// 事件里带 author.avatar 时 codec 已经存好了；没带时按 OpenID 拼
	// 官方头像路由（参考实现 plugin.py:1479-1484 的 _openid_avatar_url）。
	// 放在这里而不是 codec 里：拼路由要 AppID，而 codec 是纯解码。
	a.fillAvatar(msg)

	// 入站日志。排查「消息到底有没有到」时这是第一手证据。
	a.log.Info("收到消息",
		"scene", result.Scene,
		"group", msg.GroupID,
		"user", msg.UserName,
		"user_id", msg.UserID,
		"at", msg.IsAt,
		"text", msg.PlainText,
	)

	// 管理命令优先处理。
	//
	// 当前**没有注册方**：原来挂在这里的 /assign_id 与 /assign_group_id 已按
	// 参考实现判为不该存在（openid_map 写库零读取方），整个 command.go 删了。
	//
	// 这个扩展点保留，理由与「删掉不用的字段」不同：
	//   - 它是适配器对外的扩展点，删了会让「加一条管理命令」变成改 adapter，
	//     而 adapter 是平台接缝层，不该为业务命令反复动。
	//   - 它仍有读取方（就是下面这两行），不是死代码。
	//
	// 但如果长期没人注册，这段就该按 AGENTS 第 56 条删掉 —— 判断标准是
	// 「有没有注册方」，不是「代码是否有分支」。
	if a.onCommand != nil && a.onCommand(msg, result.Scene, result.TargetID) {
		return
	}

	if a.onMessage != nil {
		a.onMessage(msg, result.Scene, result.TargetID, accountID)
	}
}

// fillAvatar 给消息补上发送者头像地址。
//
// 优先级与参考实现一致：
//  1. 事件自带（codec 已写进 additional）—— 平台给的真实地址更准，不覆盖；
//  2. 否则按 AppID + OpenID 拼官方头像路由
//     （plugin.py:1479-1484 的 _openid_avatar_url）。
//
// 拼不出来（未配 AppID）就留空：前端退回首字头像。
// 塞一个必然 404 的地址会让每条消息都多一次失败的图片请求。
func (a *Adapter) fillAvatar(msg *domain.Message) {
	if msg == nil || a.client == nil {
		return
	}
	if msg.Additional != nil && msg.Additional[domain.AdditionalAvatarURL] != "" {
		return
	}
	avatar := a.client.UserAvatarURL(msg.UserID)
	if avatar == "" {
		return
	}
	if msg.Additional == nil {
		msg.Additional = make(map[string]string, 1)
	}
	msg.Additional[domain.AdditionalAvatarURL] = avatar
}
