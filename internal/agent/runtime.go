package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/chat"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/embedding"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/gate"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/llm"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/memory"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/prompt"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/tool"
)

// Sender 是 runtime 需要的发送能力。
// 用接口而不是直接依赖 qq 包，避免循环引用。
type Sender interface {
	// SendText 发送纯文本，返回消息 ID 列表。
	//
	// passiveTo 是要占用的被动回复目标（触发本轮的那条入站消息），
	// quote 是要挂的引用卡片。两者指向不同的消息、键空间也不同，
	// 所以必须是两个参数而不是一个。
	SendText(ctx context.Context, scene, target string, text string, passiveTo string, quote domain.Reference) (domain.SendResult, error)
	// SendSegments 发送一段由消息段组成的内容。
	//
	// 需要 @ 与图片时必须走这个接口：QQ 侧 @ 只能靠 markdown 段的
	// <qqbot-at-user /> 渲染，图片要靠富媒体段，纯文本接口表达不了。
	SendSegments(ctx context.Context, scene, target string, segments []domain.Segment, passiveTo string, quote domain.Reference) (domain.SendResult, error)
}

// emojiPicker 是按情绪选表情包的最小能力。
//
// 由 emoji.Manager 的 PickEmoji 方法实现。这里刻意声明成接口而不是
// 直接写 *emoji.Manager，有两个理由：
//
//  1. 装配口 RuntimeOptions.Emoji 是 any（由 router.Hub 转发，
//     Hub 手里的类型是 router.EmojiCollector 接口）。断言到这个接口
//     就能用，不需要 router 侧做类型断言。
//  2. 返回值全是基础类型。若返回 emoji.Pick 这类自定义结构，
//     接口签名就必须逐字相同，跨包断言必然失败 —— 而 Go 的接口
//     不认「字段一样」的两个类型。
//
// 返回 ok=false 而不是 error：选不到（库空、没有贴合的）是正常情况，
// 不是错误 —— 报错会让模型以为自己操作错了然后重试，白烧一轮。
type emojiPicker interface {
	PickEmoji(ctx context.Context, emotion string) (hash, path, description string, ok bool)
}

// Runtime 是一个聊天流的状态机。
//
// 对应 MaiBot 的 MaisakaHeartFlowChatting。
//
// 并发模型：每个会话一个 goroutine 独占所有状态，外界通过 inbox 投递消息。
// 这样无锁、无竞态，所有状态机逻辑都在单 goroutine 里顺序执行。
// Runtime 是单个会话的运行时。
//
// 并发模型（改之前先看清这一节，越界的字段必须加锁或改原子）：
//   - run() 协程拥有 history / pending / botReplies / cancel / 调度器等全部状态；
//   - Post() 由网关协程调用，只碰 inbox 与 closed；
//   - Close() 由 Hub 的 sweep 协程（或 Hub.Close）调用，只碰 closed 与 quit；
//   - LastActive() 同理被 sweep 协程读。
//
// 所以 closed 与 lastActiveAt 是唯二真正跨协程的字段，必须原子访问。
// 曾经 closed 是裸 bool，sweep 协程 Close() 与网关协程 Post() 并发读写，
// 是实打实的数据竞争（且只有 -race 看得到，功能测试全绿）。
type Runtime struct {
	cfg     *config.Store
	store   *store.DB
	llm     *llm.Client
	prompts *prompt.Manager
	loop    *Loop
	replyer *Replyer
	sender  Sender

	// inbox 是外部投递消息的入口。
	inbox chan *domain.Message

	// waitRequest 把 wait 秒数从 think() 传回主循环去设置定时器。
	waitRequest chan float64

	// 长期记忆摘要器。数据库不可用时为 nil，所有相关功能自动跳过。
	summarizer *memory.Summarizer

	// embedding 客户端。未配置 embedding 模型时为 nil，
	// 记忆检索会自动降级为关键词检索。
	embedding *embedding.Client

	// emojiPicker 是按情绪选表情包的能力，可以为 nil。
	//
	// 声明成小的本地接口而不是 *emoji.Manager 或 any：
	//   - agent 不直接 import emoji 包，选图算法与 agent 运行时可独立演进
	//   - 测试可以注入一个只有三行的假实现，不必造真库真文件
	//
	// 为 nil 时表情包功能整体不可用（PickEmoji 返回 false），
	// 这与「表情包开关关闭」的表现一致 —— 调用方本来就按「选不到」处理，
	// 不会报错也不会重试。
	emojiPicker emojiPicker

	// 人物画像生成器。数据库不可用时为 nil。
	profileBuilder *memory.ProfileBuilder

	// 会话标识。
	key       domain.SessionKey
	sessionID string
	isGroup   bool
	targetID  string // 出站目标（群 openid 或用户 openid）
	accountID string

	// 状态机。
	debouncer *chat.Debouncer
	scheduler *gate.Scheduler
	filter    *chat.Filter

	// 上下文。
	history    []*domain.Message
	pending    []*domain.Message
	botReplies []BotReply

	// toolTurns 是本会话最近几轮的工具调用段落（成对的
	// assistant(tool_calls) + tool 结果）。
	//
	// 对应参考实现 reasoning_engine.py:1735-1746：每个工具结果都 append 到
	// `_chat_history`，所以下一批 Planner 请求能看到上一批查到了什么。
	//
	// 三条约束（改之前先看）：
	//  1. **只在内存里、重启即丢**。工具结果可能带 base64 图片，
	//     绝不能进 DB（AGENTS 第 24 条）。参考实现同样不落库（那是会话内状态）；
	//  2. tool_call_id 必须原样保留并配对，缺一半服务端直接 400；
	//  3. 条数按 toolTurnsMaxMessages 封顶（一次思考最多 16 轮 × 若干工具），
	//     否则长跑会话的上下文会被工具结果吃掉。
	//
	// 只由 run 协程读写（与 history/pending 同一条协程），不需要加锁。
	toolTurns []llm.Message

	// summaryText / summaryAt 是最近一次「聊天回想」摘要，作为常驻参考注入。
	//
	// 对应参考实现 context/compaction.py:48-83 的 ContextSummaryMessage：
	// 裁切上下文时把被丢掉的那段压成一条摘要，插在历史**最前面**，
	// 且每次请求都带（chat_loop_service.py:1621-1638 的 always-selected）。
	//
	// 为什么不塞进 r.history：会被 trimHistory 再次裁掉，
	// 也会被 historyBefore 当成外部消息做位置截断 —— 它的角色是
	// 「内部参考」，不是聊天消息。
	//
	// 只保留最新一条（参考实现也是单条滚动状态），否则长跑后会累积成几十条。
	//
	// 写在两个协程里：run 协程写、run 协程读（摘要 goroutine 通过
	// 投递 channel 交回，见 summaryResult），所以仍然不需要锁。
	summaryText string
	summaryAt   time.Time

	// pendingSummary 是等着被摘要的消息。
	//
	// 原来「摘要正在跑时整批丢弃」（`if r.summarizing { return }`），
	// 被裁掉的那批就永久消失了 —— 既进不了摘要，也已经从 history 里删了。
	// 现在改成排队合并：当前摘要完成后再跑一批（参考实现 compaction 也是
	// 「一批压缩一次」，不会因为上一批还没完就丢掉新材料）。
	pendingSummary []*domain.Message

	// pendingWaitReceipt 是等着补进下一次请求的 wait 到期回执。
	//
	// 依赖 toolTurns 那套机制：tool 消息必须与 assistant 的 tool_calls 配对，
	// 所以这里存的是**成对的两条**（tool_calls 已在 toolTurns 里时只存 tool 一条）。
	// 见 onWaitFired 与 think。
	pendingWaitReceipt []llm.Message

	// summaryResult 是摘要 goroutine 把结果交回 run 协程的通道。
	//
	// 走 channel 而不是让 goroutine 直接写 r.summaryText：
	// 那会变成跨协程裸字段写入（AGENTS 第 68 条那类问题）。
	summaryResult chan summaryOutcome

	// waitStartedAt 是本次 wait 的开始时刻，用于回执里的 elapsed_seconds。
	waitStartedAt time.Time
	// waitRequestedSeconds 是本次 wait 的原始秒数（回执里的 requested_seconds）。
	waitRequestedSeconds float64

	// lastBatch 是当前这轮思考的触发消息批次。
	//
	// 工具层需要它做两件事：
	//   - 关键词反应只匹配「正在回复的那条」，而不是整批历史
	//   - 人物画像注入需要知道本轮谁在说话
	// 它是每轮 think 开始时的一份快照，不参与持久化。
	lastBatch []*domain.Message

	// 打断控制。
	cancel context.CancelFunc

	// lastPromptTokens 是最近一次 Planner 请求的输入 token 数，
	// 供 token 模式下的上下文裁切判断使用。
	//
	// 只由 run 协程写（think 里拿到 TurnResult 后），也只由它读
	// （trimHistory 在 onMessage 里被调用 —— 那是同一条协程）。
	lastPromptTokens int

	// 工具运行时。
	toolState *State
	registry  *tool.Registry
	botName   string

	// quoteCounter 记录最近 100 条普通消息，供引用判定取快照。
	// 对应 MaiBot 的 ReplyQuoteCounter（maisaka/quote/counter.py）。
	quoteCounter *chat.QuoteCounter

	// onSaved 在出站消息落库成功后回调（hub 注入，驱动 WebUI 实时刷新）。
	// 可以为 nil。只在 run 协程里调用，不需要并发保护。
	onSaved func(sessionID string, isSelf bool)

	// 命中过强制触发（@ 或提及）。
	forcedTrigger bool

	// interruptCtl 管理「思考中来新消息要不要打断」。
	// 对应参考实现 runtime.py:103 PlannerInterruptController。
	interruptCtl *PlannerInterruptController

	// resumeAfterWait 表示这次 think 是 wait 到期后的「继续想想」，
	// 允许在 pending 为空的情况下仍进入一轮判断。
	resumeAfterWait bool

	// 生命周期。
	ctx  context.Context
	quit context.CancelFunc
	wg   sync.WaitGroup
	log  *logx.Logger

	// closed 会被网关协程（Post）与回收协程（Close）同时访问。
	closed atomic.Bool

	// 后台任务的并发闸门（摘要与画像各自限流）。
	summaryMu       sync.Mutex
	summarizing     bool
	updatingProfile bool

	// 统计。lastActiveAt 由 run 协程写、sweep 协程读，用原子存纳秒。
	lastActiveNano atomic.Int64
}

// RuntimeOptions 是创建 Runtime 的参数。
type RuntimeOptions struct {
	Config    *config.Store
	Store     *store.DB
	LLM       *llm.Client
	Prompts   *prompt.Manager
	Registry  *tool.Registry
	Sender    Sender
	Filter    *chat.Filter
	Key       domain.SessionKey
	SessionID string
	TargetID  string
	AccountID string
	BotName   string
	// Embedding 可以为 nil（未配置向量模型时）。
	Embedding *embedding.Client
	// Emoji 是按情绪选表情包的能力，可以为 nil。
	//
	// 用 any 而不是具体类型：填写方是 router.Hub，而 Hub 不该 import
	// agent 里的 EmojiRef，更不该和 emoji 包的类型绑定。
	// 装配期在这里做一次能力断言（鸭子类型），断言失败静默降级。
	Emoji any
	// OnSaved 在出站消息落库成功后回调。可以为 nil。
	// sessionID 由 Runtime 自己填（回调签名带参数是为了与
	// router.MessageNotifier 对齐，hub 直接把方法值传进来）。
	OnSaved func(sessionID string, isSelf bool)
}

// NewRuntime 创建并启动一个会话 runtime。
func NewRuntime(parent context.Context, opts RuntimeOptions) *Runtime {
	ctx, cancel := context.WithCancel(parent)

	// 构造期读一次快照就够了：下面这些只用于一次性初始化
	// （门控调度器、要不要建摘要器）。运行期一律走 r.cfg.Get()，
	// 这样 WebUI 改配置后下一轮就生效。
	cfg := opts.Config.Get()

	r := &Runtime{
		cfg:          opts.Config,
		store:        opts.Store,
		llm:          opts.LLM,
		prompts:      opts.Prompts,
		sender:       opts.Sender,
		inbox:        make(chan *domain.Message, 64),
		waitRequest:  make(chan float64, 4),
		summaryResult: make(chan summaryOutcome, 4),
		key:          opts.Key,
		sessionID:    opts.SessionID,
		isGroup:      opts.Key.Scope == domain.ScopeGroup,
		targetID:     opts.TargetID,
		accountID:    opts.AccountID,
		debouncer:    chat.NewDebouncer(),
		quoteCounter: chat.NewQuoteCounter(),
		interruptCtl: NewPlannerInterruptController(),
		filter:       opts.Filter,
		registry:     opts.Registry,
		botName:      opts.BotName,
		onSaved:      opts.OnSaved,
		ctx:          ctx,
		quit:         cancel,
		log:          logx.Get("agent.runtime"),
	}
	r.touchActive()

	// 门控调度。
	//
	// 一个 Scheduler 对应一个会话：批次去重与轮次记账都是每会话状态。
	// 对齐参考实现 turn_trigger/scheduler.py + scenes/{group,private}/scheduling.py。
	r.scheduler = gate.NewScheduler(r.isGroup, nil)

	// 工具运行时状态。
	r.toolState = &State{
		maxRounds: DefaultMaxInternalRounds,
		registry:  opts.Registry,
		botName:   opts.BotName,
	}

	// 组件。
	pb := NewPromptBuilder(opts.Config, opts.Prompts)
	r.loop = NewLoop(opts.Config, opts.LLM, pb, opts.Store)
	r.replyer = NewReplyer(opts.Config, opts.LLM, pb, opts.Store)
	if opts.Store != nil && cfg.Memory.Enabled {
		r.summarizer = memory.NewSummarizer(opts.Config, opts.LLM, opts.Store, opts.Embedding)
		r.profileBuilder = memory.NewProfileBuilder(opts.Config, opts.LLM, opts.Store)
	}
	r.embedding = opts.Embedding
	r.emojiPicker = resolveEmojiPicker(opts.Emoji)

	// 从数据库恢复最近上下文。
	//
	// 对应 MaiBot runtime._restore_recent_context_from_db。
	// 不恢复的后果很直接：进程重启后模型只能看到新到的这一条消息，
	// 完全不知道刚才聊了什么，于是合理地选择 stop —— 表现就是「失忆」。
	r.restoreRecentContext()

	r.wg.Add(1)
	go r.run()

	return r
}

// resolveEmojiPicker 把装配进来的任意对象断言成选图能力。
//
// 装配方是 router.Hub，它手里只有 router.EmojiCollector 接口
// （那是「收表情包」的能力，不是「选表情包」）。所以这里必须做能力断言：
// 断言失败就静默降级成 nil，表情包发送退化为「选不到」。
//
// 为什么打 debug 日志而不是错误日志：mock harness 与部分部署本来就不装配
// 表情包管理器（Emoji 为 nil），那是合法状态。但如果是「装配了却断言失败」，
// 表现会是「配了表情包但它还是随机发 / 根本不发」而无迹可查 ——
// 一行 debug 日志是唯一的线索，别删。
func resolveEmojiPicker(v any) emojiPicker {
	if v == nil {
		return nil
	}
	p, ok := v.(emojiPicker)
	if !ok {
		logx.Get("agent.runtime").Debug("装配的 Emoji 未实现选图能力，表情包发送将不可用",
			"type", fmt.Sprintf("%T", v))
		return nil
	}
	return p
}

// restoreRecentContext 从消息库载入最近上下文。
func (r *Runtime) restoreRecentContext() {
	if r.store == nil {
		return
	}

	ctx, cancel := context.WithTimeout(r.ctx, 10*time.Second)
	defer cancel()

	limit := r.cfg.Get().SessionContextSize(r.isGroup)
	if limit <= 0 {
		return
	}

	msgs, err := r.store.Messages().Recent(ctx, r.sessionID, limit)
	if err != nil {
		r.log.Warn("恢复最近上下文失败", "session", r.sessionID, "err", err)
		return
	}
	if len(msgs) == 0 {
		return
	}

	// 恢复上下文时必须同步喂给引用计数器。
	//
	// 参考实现（runtime.py:_restore_recent_context_from_db）在循环里
	// 对每条恢复的消息都调 `self._quote_counter.record(message)`。
	// 漏掉这一步的后果：重启后计数器是空的，于是
	//   - 目标消息全部「不在窗口内」→ 每次都直接引用（永远引用）
	//   - 「上一条是不是我说的」「连发几条」全部归零
	// 表现就是重启后引用行为突然变得异常频繁。
	restoringQuoteCounter(r.quoteCounter, msgs)

	// 按来源拆分：自己发的进 botReplies，别人发的进 history。
	//
	// 对应参考实现 runtime.py:526 的 _resolve_restored_message_source_kind：
	// 自己发的标记成 guided_reply，渲染时带 is_self_message 属性。
	// 不拆的后果很隐蔽 —— 机器人自己的话会被当成「某个用户说的」渲染，
	// 于是模型以为自己没说过，重复自己；而 Replyer 也会看到
	// 一个冒充用户的自己在说话。
	restoredHistory, restoredReplies := splitRestoredMessages(msgs, r.accountID)
	r.history = restoredHistory
	r.botReplies = restoredReplies

	r.log.Info("已恢复最近上下文",
		"session", r.sessionID,
		"count", len(restoredHistory),
		"bot_replies", len(restoredReplies),
	)
}

// splitRestoredMessages 把恢复出来的消息按来源拆成两路。
//
// 判定优先用 IsSelf 字段（入库时的来源标记），
// 退化到 accountID 比对 —— 老数据里 IsSelf 全是 0，
// 但机器人账号还能对上，这样升级后也能正确拆分历史。
//
// 超过 20 条的自发消息只留最近 20 条：与 RememberReply 的窗口一致，
// 上下文里不需要无限多的「我说过什么」。
func splitRestoredMessages(msgs []*domain.Message, accountID string) ([]*domain.Message, []BotReply) {
	history := make([]*domain.Message, 0, len(msgs))
	replies := make([]BotReply, 0, len(msgs))

	for _, m := range msgs {
		if m == nil {
			continue
		}
		self := m.IsSelf || (accountID != "" && m.UserID == accountID)
		if !self {
			history = append(history, m)
			continue
		}
		replies = append(replies, BotReply{Text: m.PlainText, At: m.ReceivedAt})
	}

	if len(replies) > 20 {
		replies = replies[len(replies)-20:]
	}
	return history, replies
}

// SessionID 返回聊天流 ID。
func (r *Runtime) SessionID() string { return r.sessionID }

// Post 投递一条消息。
// 非阻塞：inbox 满了就丢弃并记录，避免拖住网关读取循环。
func (r *Runtime) Post(msg *domain.Message) bool {
	if r.closed.Load() {
		return false
	}
	select {
	case r.inbox <- msg:
		return true
	default:
		r.log.Warn("会话 inbox 已满，丢弃消息", "session", r.sessionID, "msg_id", msg.MessageID)
		return false
	}
}

// Close 停止 runtime。
//
// 幂等：Hub 的 sweep 回收与 Hub.Close 可能都调到同一个 runtime。
func (r *Runtime) Close() {
	if r.closed.Swap(true) {
		return
	}
	r.quit()
	r.wg.Wait()
}

// LastActive 返回最近活跃时间，供 hub 做回收判断。
//
// 从未记录过时返回 time.Now()（视为刚活跃），而不是 time.Time{} 的零值。
// 零值早于任何 cutoff，会让「手工构造的、还没来得及记一次活跃的 runtime」
// 在第一次回收时就被当成过期会话关掉。宁可不回收也不能误关。
func (r *Runtime) LastActive() time.Time {
	n := r.lastActiveNano.Load()
	if n == 0 {
		return time.Now()
	}
	return time.Unix(0, n)
}

// touchActive 刷新最近活跃时间。只由 run 协程与构造函数调用。
func (r *Runtime) touchActive() {
	r.lastActiveNano.Store(time.Now().UnixNano())
}

// run 是主循环。
//
// select 同时监听：
//   - 新消息
//   - 防抖到期
//   - 延迟检查到期
//   - wait 到期
//   - 退出
func (r *Runtime) run() {
	defer r.wg.Done()

	// 定时器。
	var (
		debounceTimer *time.Timer
		debounceCh    <-chan time.Time
		delayTimer    *time.Timer
		delayCh       <-chan time.Time
		waitTimer     *time.Timer
		waitCh        <-chan time.Time
	)

	stopTimer := func(t *time.Timer) {
		if t != nil {
			t.Stop()
		}
	}
	defer func() {
		stopTimer(debounceTimer)
		stopTimer(delayTimer)
		stopTimer(waitTimer)
	}()

	armDebounce := func(deadline float64) {
		stopTimer(debounceTimer)
		remaining := deadline - chat.Monotonic()
		if remaining < 0 {
			remaining = 0
		}
		debounceTimer = time.NewTimer(time.Duration(remaining * float64(time.Second)))
		debounceCh = debounceTimer.C
	}

	armDelay := func(seconds float64) {
		stopTimer(delayTimer)
		if seconds <= 0 {
			seconds = 0.1
		}
		delayTimer = time.NewTimer(time.Duration(seconds * float64(time.Second)))
		delayCh = delayTimer.C
	}

	armWait := func(seconds float64) {
		stopTimer(waitTimer)
		if seconds <= 0 {
			seconds = 1
		}
		waitTimer = time.NewTimer(time.Duration(seconds * float64(time.Second)))
		waitCh = waitTimer.C
	}

	for {
		select {
		case <-r.ctx.Done():
			return

		case msg := <-r.inbox:
			r.onMessage(msg, armDebounce)

		case <-debounceCh:
			debounceCh = nil
			r.onDebounceFired(armDelay)

		case <-delayCh:
			delayCh = nil
			r.onDebounceFired(armDelay)

		case <-waitCh:
			waitCh = nil
			r.onWaitFired(armWait)

		case seconds := <-r.waitRequest:
			armWait(seconds)

		case outcome := <-r.summaryResult:
			r.applySummaryOutcome(outcome)
		}
	}
}

// onMessage 处理一条新到达的消息。
func (r *Runtime) onMessage(msg *domain.Message, armDebounce func(float64)) {
	r.touchActive()

	// 过滤。
	if r.filter != nil {
		if reason := r.filter.BanReason(msg); reason != "" {
			r.log.Debug("消息被过滤", "reason", reason, "msg_id", msg.MessageID)
			return
		}
	}

	// 记入历史。
	r.recordInboundQuote(msg)
	r.history = append(r.history, msg)
	r.pending = append(r.pending, msg)
	r.trimHistory()

	// 到达间隔采样已删除。
	//
	// 它原本只服务于 frequency.go 的空窗补偿（1.3.12 的
	// FrequencyThresholdTurnGate）。1.4.8 把整套阈值门控删掉了，
	// 换成「每批一次抽签 + 静默查看」，不再需要平均间隔。
	// 留着只会让后来人以为平均间隔还在影响门控。

	// 强制触发判定。
	//
	// 逐字对齐参考实现 refs/MaiBot/src/maisaka/scenes/group/behavior.py:68-74：
	//
	//	boost >= 1.0
	//	or (is_at and inevitable_at_reply)
	//	or (is_mentioned and mentioned_bot_reply)
	//
	// 这里曾经写成 `msg.IsAt || (IsMentioned && MentionedBotReply) || (IsAt && InevitableAtReply)`。
	// 第一项 `msg.IsAt ||` 把后两项全部短路了，后果是
	// **`inevitable_at_reply` 变成死配置** —— 界面上能关，行为不变。
	// 而 cfgaudit 查不出来：那个字段确实被「读」了，只是读到的结果被前面短路掉。
	// 回归：TestInevitableAtReplyDisabledDoesNotForce。
	if (msg.IsAt && r.cfg.Get().Chat.Timing.InevitableAtReply) ||
		(msg.IsMentioned && r.cfg.Get().Chat.Timing.MentionedBotReply) {
		r.forcedTrigger = true
		// 强制触发保留当前群的轮数欠债。
		// 对齐参考实现 group/scheduling.py:69-70 的 reset_backoff 空实现：
		// 1.4.8 里「重置」是空操作，欠债不会因为被 @ 就清零。
		// 早先这里会 Reset 退避，那套机制已随 idle_backoff.py 一起删除。
		r.log.Info("检测到 @ 或提及，强制进入 Planner", "msg_id", msg.MessageID)
	}

	// 打断正在进行的思考。
	//
	// 这里走控制器而不是直接 cancel：无节制的打断会让模型永远跑不完一轮，
	// 群里连发时表现为「机器人完全不理人」。
	// 上限来自 chat.timing.planner_interrupt_max_consecutive_count，
	// 值为 0（默认）时不打断，等当前请求自然完成。
	if r.interruptCtl != nil {
		result := r.interruptCtl.Request(r.cfg.Get().Chat.Timing.PlannerInterruptMaxConsecutiveCount)
		switch result {
		case InterruptRequest:
			r.log.Info("发起 Planner 打断",
				"session", r.sessionID,
				"msg_id", msg.MessageID,
				"consecutive", r.interruptCtl.Consecutive(),
				"limit", r.cfg.Get().Chat.Timing.PlannerInterruptMaxConsecutiveCount,
			)
		case InterruptLimit:
			r.log.Debug("已达 Planner 连续打断上限，等当前请求完成",
				"session", r.sessionID,
				"consecutive", r.interruptCtl.Consecutive(),
				"limit", r.cfg.Get().Chat.Timing.PlannerInterruptMaxConsecutiveCount,
			)
		}
	} else if r.cancel != nil {
		// 兜底：单测里手工构造的 Runtime 可能没有控制器。
		r.cancel()
		r.cancel = nil
	}

	// 更新防抖截止时间。
	bareImage := r.isBareImage(msg)
	pureEmoji := r.isPureEmoji(msg)
	reason := r.debouncer.Observe(
		msg.UserID,
		bareImage, pureEmoji, msg.IsAt,
		// 群聊与私聊用两张不同的档位表：群里一句话常被拆成几条发、
		// 或别人插话后本人继续补充，用私聊时长会让机器人「抢话」。
		// 对齐参考实现 controller.py:67 的 `GROUP_WAIT_PROFILES if is_group`。
		r.isGroup,
		float64(msg.ReceivedAt.UnixNano())/1e9,
		chat.WallNow(),
		chat.Monotonic(),
		chat.DebounceMode(r.cfg.Get().Chat.Timing.DebounceMode),
	)

	if deadline, ok := r.debouncer.Deadline(); ok {
		armDebounce(deadline)
	}

	r.log.Debug("防抖更新",
		"session", r.sessionID,
		"pending", len(r.pending),
		"reason", reason,
	)
}

// onDebounceFired 在防抖到期后判断是否进入 Planner。
func (r *Runtime) onDebounceFired(armDelay func(float64)) {
	if len(r.pending) == 0 {
		r.debouncer.Consume()
		return
	}

	input := gate.Input{
		PendingCount:      len(r.pending),
		PendingMessageIDs: messageIDs(r.pending),
		Frequency:         r.effectiveFrequency(),
		HasForcedTrigger:  r.forcedTrigger,
		// DebounceRemaining 恒为 0：能走到这里说明防抖已经到期。
		// 参考实现是异步定时器，所以要把「还没收齐」作为流水线第一步；
		// 我们的防抖到期是本函数的触发条件，等价于「已收齐」。
	}

	outcome := r.scheduler.Schedule(input)

	r.log.Info("回复调度",
		"session", r.sessionID,
		"enqueue", outcome.Enqueue,
		"silent", outcome.Silent,
		"detail", outcome.Detail,
	)

	// 记录门控事件。
	//
	// 参考实现把每次门控判断作为 timing_gate.result 事件放进时间线
	// （TimingGateCard，maisaka-monitor.tsx:1031），显示「反应」标签、
	// 三种动作（继续执行/等待/不回复）与耗时。
	// 这是我们原来完全没有的一环：界面上看不到「为什么这次没回复」。
	r.recordGateEvent(input, outcome)

	if outcome.DeferSeconds > 0 {
		armDelay(outcome.DeferSeconds)
		return
	}

	if !outcome.Enqueue {
		// 不放行：批次已消费，消息留在 pending 里等下一次。
		// 但防抖状态要清掉，否则永远不再重新调度。
		r.debouncer.Consume()
		return
	}

	if outcome.Silent {
		// 静默消费：消息进历史但不触发思考。
		r.pending = nil
		r.debouncer.Consume()
		r.forcedTrigger = false
		return
	}

	r.debouncer.Consume()
	r.think()
}

// recordGateEvent 记录一次门控判断。
//
// 为什么值得记：「机器人刚才为什么没理我」是最常被问的问题，
// 而门控是唯一的答案来源。只写日志的话只能翻控制台，
// 而且日志会滚动丢掉。
func (r *Runtime) recordGateEvent(in gate.Input, out gate.Outcome) {
	if r.store == nil {
		return
	}

	payload := struct {
		PendingCount int     `json:"pending_count"`
		IsGroup      bool    `json:"is_group"`
		Frequency    float64 `json:"frequency"`
		Forced       bool    `json:"forced_trigger"`
		Debt         int     `json:"round_debt"`
		Action       string  `json:"action"`
		DeferSeconds float64 `json:"defer_seconds,omitempty"`
		Detail       string  `json:"detail"`
	}{
		PendingCount: in.PendingCount,
		IsGroup:      r.isGroup,
		Frequency:    in.Frequency,
		Forced:       in.HasForcedTrigger,
		Debt:         r.scheduler.Budget().Debt(),
		Action:       gateAction(out),
		DeferSeconds: out.DeferSeconds,
		Detail:       out.Detail,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), 3*time.Second)
	defer cancel()

	now := time.Now()
	if err := r.store.Reasoning().Save(ctx, &store.ReasoningRecord{
		SessionID:   r.sessionID,
		Kind:        "gate",
		Name:        gateAction(out),
		Payload:     clipText(string(raw)),
		CreatedAt:   now.Unix(),
		CreatedAtMS: now.UnixMilli(),
	}); err != nil {
		r.log.Warn("写入门控事件失败", "err", err)
	}
}

// gateAction 把门控结论映射成参考实现的三个动作名。
//
// 对应 maisaka-monitor.tsx:1039 的 actionConfig：
// continue（继续执行）/ wait（等待）/ no_action（不回复）。
func gateAction(out gate.Outcome) string {
	switch {
	case out.DeferSeconds > 0:
		return "wait"
	case out.Silent:
		return "no_action"
	case out.Enqueue:
		return "continue"
	default:
		return "no_action"
	}
}

// onWaitFired 在 wait 到期后继续。
//
// wait 的语义是「等一会儿再想想」，所以即使没有新消息也要再进一轮判断。
//
// 但 1.4.8 给这一步加了概率闸门：群聊里到期时按当时生效的查看概率
// 再抽一次签（参考实现 group/scheduling.py:46-50 `accept_wait_timeout`），
// 未中就结束等待回到空闲。私聊恒为 true（private/scheduling.py 不覆盖
// 基类默认实现，基类 `accept_wait_timeout` 返回 True）。
//
// 这条与 AGENTS.md 第 11 条「wait 到期后必须继续思考」有张力，我们照抄参考：
// 群聊 talk_value 低时确实可能「等完了也不看」—— 那正是低频群的预期行为。
// 私聊保持无条件唤醒，所以「wait 退化成停止」的担忧不成立。
//
// # 到期回执（参考实现 reasoning_engine.py:1227-1247）
//
// 醒来时上下文里必须留下「你刚等完了」的痕迹，否则模型看到的上下文
// 和 wait 之前一模一样，只能再等一次或直接结束。
// 回执作为 **tool 消息**回填（tool_name="wait"），所以必须与发起 wait 的
// assistant tool_calls 配对 —— 那条 assistant 消息已经由 loop 放进 toolTurns，
// 但工具结果当时被**故意延后**了（HISTORY_DEFERRED_TOOL_RESULT_NAMES），
// 这里补的就是它。
func (r *Runtime) onWaitFired(_ func(float64)) {
	// 欠债期间不许定时唤醒：否则「想太久 → 欠债」会被「等下再看」绕过。
	// 对齐 group/scheduling.py:37-39 的 allows_timed_wakeup。
	if !r.scheduler.Budget().AllowsTimedWakeup() {
		r.log.Info("轮次欠债未清，忽略本次 wait 到期",
			"session", r.sessionID,
			"debt", r.scheduler.Budget().Debt(),
		)
		return
	}
	hasNewMessages := len(r.pending) > 0
	if !r.scheduler.AcceptWaitTimeout(r.effectiveFrequency()) {
		r.log.Info("wait 到期未抽中查看概率，结束等待",
			"session", r.sessionID,
			"frequency", r.effectiveFrequency(),
		)
		// 没抽中也要补回执：参考实现 reasoning_engine.py:876-884 在
		// 「未抽中」分支里同样 append 了一份 wait_completed，然后才进 stop 态。
		// 不补的话，那条 assistant tool_calls 会永远缺配对的 tool 消息。
		r.buildWaitReceipt(hasNewMessages)
		return
	}
	r.buildWaitReceipt(hasNewMessages)
	r.resumeAfterWait = true
	r.think()
}

// buildWaitReceipt 构造等待结束回执并挂起，等下一次请求带上。
//
// 内容逐字照抄参考实现的 prompt（planner_wait_completed.prompt）：
//
//	[等待结束]
//	本次等待状态：{"elapsed_seconds":…,"requested_seconds":…,"has_new_messages":…}
//
// elapsed_seconds 用真实经过时间（参考实现内部是 round(…, 1)）。
func (r *Runtime) buildWaitReceipt(hasNewMessages bool) {
	callID := r.toolState.ConsumeWaitCallID()
	if strings.TrimSpace(callID) == "" {
		// 没有调用 ID 时不能补 tool 消息：没有配对的 tool_calls，
		// 服务端直接 400。这种情况只出现在单测手工构造的状态里。
		return
	}

	elapsed := 0.0
	if !r.waitStartedAt.IsZero() {
		elapsed = time.Since(r.waitStartedAt).Seconds()
	}

	// JSON 手拼而不是用 map：参考实现是 `json.dumps({...}, ensure_ascii=False)`
	// 一个固定顺序的 dict，字段顺序必须是
	// elapsed_seconds → requested_seconds → has_new_messages。
	// Go 的 map 序列化虽然也按 key 排序，但排在前面的是 elapsed、然后
	// has_new_messages、最后 requested_seconds —— 与参考不一致。
	//
	// requested_seconds 为 null 表示「未记录时长」，逐字对齐模板里的说明
	// （planner_wait_completed.prompt 第 3 行）。
	requestedText := "null"
	if r.waitRequestedSeconds > 0 {
		requestedText = strconv.FormatFloat(r.waitRequestedSeconds, 'f', -1, 64)
	}
	waitState := fmt.Sprintf(
		`{"elapsed_seconds": %s, "requested_seconds": %s, "has_new_messages": %t}`,
		strconv.FormatFloat(roundTo1(elapsed), 'f', -1, 64),
		requestedText,
		hasNewMessages,
	)
	content := prompt.WaitCompleted(r.prompts, waitState)

	r.pendingWaitReceipt = []llm.Message{{
		Role:       llm.RoleTool,
		Content:    content,
		ToolCallID: callID,
		Name:       "wait",
	}}
	r.waitStartedAt = time.Time{}
	r.waitRequestedSeconds = 0
}

// roundTo1 把秒数保留一位小数。
//
// 对应参考实现的 `round(elapsed_seconds, 1)`：毫秒精度对模型没有意义，
// 多几位小数只是噪声。
func roundTo1(v float64) float64 {
	return math.Round(v*10) / 10
}

// think 执行一次完整的思考。
//
// 用循环而不是递归处理「被新消息打断后立刻重新思考」，
// 避免极端情况下递归过深。
func (r *Runtime) think() {
	for {
		// 没有待处理消息时也允许进入一轮思考：wait 到期后的「继续想想」
		// 就是这种情况 —— 此时 pending 为空，但需要基于已有上下文重新判断。
		if len(r.pending) == 0 && !r.resumeAfterWait {
			return
		}

		batch := r.pending
		r.pending = nil
		r.resumeAfterWait = false
		r.forcedTrigger = false
		r.toolState.ResetForNewTurn()
		r.toolState.ClearWait()
		r.lastBatch = batch

		// 轮次额度与内部轮次上限。
		//
		// 对齐参考实现 group/scheduling.py:96-105：
		// 只在**逻辑回合**变化时重算额度与上限，同一回合内多次进 Planner
		// 不重置 —— 否则「想太久 → 欠债」永远积不起来，整套机制失效。
		//
		// 逻辑回合的判定：这一轮如果带着新消息（batch 非空）或
		// 刚从 wait 醒来以外的原因进入，就算新回合。这里用一个更朴素的
		// 等价条件：只要不是同一次 think 循环里的后续迭代，就是新回合一。
		// 我们的 think 是循环 + return，没有「同回合并发进入」的情况，
		// 所以每次进 think 都算新回合即可。
		freq := r.effectiveFrequency()
		r.scheduler.Budget().StartTurn(freq)
		r.toolState.maxRounds = r.scheduler.Budget().MaxRounds(freq)

		// 为本轮建立可取消的 context，用于打断。
		ctx, cancel := context.WithCancel(r.ctx)
		r.cancel = cancel
		if r.interruptCtl != nil {
			r.interruptCtl.Bind(cancel)
		}

		// batch 为空时 history 就是全部上下文。
		history := r.historyBefore(batch)

		// 本轮要带上的 wait 到期回执（如果有）。
		//
		// 取走并清空：回执只能补一次，补两次会在上下文里出现
		// 两条指向同一 tool_call 的 tool 消息。
		receipt := r.pendingWaitReceipt
		r.pendingWaitReceipt = nil

		in := TurnInput{
			SessionID:   r.sessionID,
			IsGroup:     r.isGroup,
			GroupID:     r.key.TargetID,
			Messages:    batch,
			History:     history,
			BotReplies:  r.botReplies,
			Now:         time.Now(),
			Summary:     r.summaryText,
			ToolTurns:   r.toolTurns,
			WaitReceipt: receipt,
			AliasMap:    aliasMapForMessages(r.sentHistoryForAlias(batch)),
		}

		// 记下 wait 的起点与原始秒数：到期回执要算真实 elapsed_seconds。
		// 起点在「真的 arm 了定时器」那一刻记录（见下面的 CycleEndWaitTool 分支），
		// 不在这里记 —— think 跑到这里时可能还要再循环几轮，先把时间记下来
		// 会让 elapsed_seconds 比真实值大出这几轮的耗时。
		_ = r.waitStartedAt

		result, err := r.loop.RunTurn(ctx, in, r, r.toolState)
		cancel()
		r.cancel = nil
		if r.interruptCtl != nil {
			// 被新消息打断才算「连续打断」，自然结束会清零计数。
			r.interruptCtl.Unbind(err == nil && result.Interrupted)
		}

		if err != nil {
			r.log.Error("思考失败", "session", r.sessionID, "err", err)
			return
		}

		// 本轮的工具段落并进持久上下文。
		//
		// 对应参考实现 reasoning_engine.py:1735-1746：工具结果写进 `_chat_history`，
		// 下一批请求就能看到「上一轮查到什么」。只在内存里（可能带 base64 图片，
		// 绝不能进 DB —— AGENTS 第 24 条）。
		r.mergeToolTurns(result.ToolTurns)

		r.log.Info("思考结束",
			"session", r.sessionID,
			"reason", result.End.Reason,
			"rounds", result.Rounds,
		)

		// 记下这次请求的输入 token 数，供 token 模式的裁切判断。
		// 只在有值时才覆盖：模型没返回 usage 时保持上一次的读数，
		// 否则会被 0 覆盖成「上下文很空」，裁切永远不触发。
		if result.LastPromptTokens > 0 {
			r.lastPromptTokens = result.LastPromptTokens
		}

		// 轮次记账：一次有效 Planner 运行可能让本回合超额度，产出欠债。
		//
		// 对齐参考实现 reasoning_engine.py:971-974 的口径：
		// 只有「有响应、没被中断、不是因为出错退出」的那次才计轮。
		// 把出错/打断也计进去会让低频群无端积累欠债，
		// 表现是「明明没想几次却越来越不爱说话」。
		if result.End.Reason != CycleEndError && !result.Interrupted {
			r.scheduler.Budget().RecordRun()
		}

		switch result.End.Reason {
		case CycleEndWaitTool:
			requested, seconds, reason := r.toolState.WaitState()
			if !requested {
				return
			}
			// 连续 wait 不设上限、不强制休息。
			//
			// 参考实现 runtime.py:1685 的注释写得很直接：
			// 「增加连续等待计数，但绝不强制停止」。
			// 1.4.8 的做法是「连续三次之后在 Planner 请求尾部追加提醒」
			// （mode_policy.py:21 build_consecutive_wait_reminders），
			// 让模型自己决定延长等待或结束本轮。
			//
			// 我们早期是自己加了个 max_consecutive_wait_count 配置项、
			// 到了就强制休息并退出，那是自作聪明：模型明明还在等一个
			// 有价值的目标（比如等对方补全一句话），被我们硬掐断了。
			// 这个配置项已删除，改由提示词引导。
			//
			// reason 可能是 "reply:wait"（reply 的 after_reply=wait 带秒数）：
			// 两条路径共用同一个出口，参考实现也是这么映射的
			// （reasoning_engine.py:796-799 的 reply:wait → tool_pause:wait）。
			_ = reason
			// 记下等待起点与原始秒数：到期回执里要用它们算
			// elapsed_seconds / requested_seconds（参考实现 reasoning_engine.py:1238-1242）。
			r.waitStartedAt = time.Now()
			r.waitRequestedSeconds = seconds
			r.armWaitFromThink(seconds)
			return

		case CycleEndReplied:
			r.toolState.ResetWaits()
			// 群聊的 record_reply 在参考实现里是空实现
			// （group/scheduling.py:63-64「查看概率不再根据实际回复次数调整」），
			// 私聊同理（private/scheduling.py:17-18）。所以这里不需要记账。
			// 回复后如果恰好又攒了新消息，继续处理。
			if len(r.pending) == 0 {
				return
			}
			continue

		case CycleEndInterrupted:
			// 被新消息打断：如果确实有新消息，立刻重新判断。
			if len(r.pending) == 0 {
				return
			}
			continue

		default:
			return
		}
	}
}

// toolTurnsMaxMessages 是 toolTurns 的条数上限。
//
// 一条工具轮次 = 1 条 assistant(tool_calls) + N 条 tool 结果，
// 一次思考最多 16 轮（DefaultMaxInternalRounds）。留两倍余量
// （一轮通常 1 个工具，加上 reply/wait 也会占位），
// 目的是防止长跑会话把上下文全部让给工具结果。
//
// 参考实现的 `_chat_history` 没有显式上限，但它靠 count_in_context=False
// 让工具结果不占窗口条数；我们的 trimHistory 也不数它们，
// 所以这里只需要一个防无限增长的硬上限。
const toolTurnsMaxMessages = 64

// mergeToolTurns 把本轮产生的工具段落并入持久上下文。
//
// 三条规则：
//  1. **成对保留**：assistant(tool_calls) 与其后的 tool 结果是一个协议原子段。
//     截断时只能按「以 assistant 开头」的边界切，否则会留下孤儿 tool 消息，
//     服务端直接 400（参考实现为此专门写了 normalize_tool_call_result_pairs）。
//  2. 只保留最近 toolTurnsMaxMessages 条。
//  3. 不写库：可能带 base64 图片（AGENTS 第 24 条），重启即丢是有意的。
func (r *Runtime) mergeToolTurns(turns []llm.Message) {
	if len(turns) == 0 {
		return
	}
	r.toolTurns = append(r.toolTurns, turns...)
	if len(r.toolTurns) <= toolTurnsMaxMessages {
		return
	}

	// 从尾部往回数够上限，再往前找到最近的 assistant 边界。
	start := len(r.toolTurns) - toolTurnsMaxMessages
	for start < len(r.toolTurns) && r.toolTurns[start].Role != llm.RoleAssistant {
		start++
	}
	if start >= len(r.toolTurns) {
		// 找不到边界（理论上不可能）时整体清空：
		// 留一段没有 assistant 打头的工具段落必然导致服务端 400。
		r.toolTurns = nil
		return
	}
	r.toolTurns = append([]llm.Message(nil), r.toolTurns[start:]...)
}

// sentHistoryForAlias 返回本次请求实际发送给模型的那些消息。
//
// 别名的映射**只按它建**：不能全库建，否则模型编造一个短 ID
// 也可能被换成一个它没见过的消息（参考实现 runtime.py:1126-1132
// 同样是按当前 `_chat_history` 建）。
func (r *Runtime) sentHistoryForAlias(batch []*domain.Message) []*domain.Message {
	out := make([]*domain.Message, 0, len(r.history)+len(batch))
	out = append(out, r.history...)
	out = append(out, batch...)
	return out
}

// summaryOutcome 是摘要 goroutine 交回 run 协程的结果。
type summaryOutcome struct {
	text string
	at   time.Time
}

// applySummaryOutcome 把摘要结果存成常驻参考。
//
// 只保留最新一条（参考实现也是单条滚动状态 ContextSummaryMessage）。
// 拿到结果之后如果还有排队的消息，立刻再跑一批。
func (r *Runtime) applySummaryOutcome(out summaryOutcome) {
	if s := strings.TrimSpace(out.text); s != "" {
		r.summaryText = s
		r.summaryAt = out.at
		r.log.Info("聊天回想已注入上下文",
			"session", r.sessionID,
			"chars", len([]rune(s)),
		)
	}
	// 当前这把跑完了，放行排队的那批。
	r.summaryMu.Lock()
	r.summarizing = false
	pending := r.pendingSummary
	r.pendingSummary = nil
	r.summaryMu.Unlock()

	if len(pending) > 0 {
		r.startSummary(pending)
	}
}

// armWaitFromThink 在思考返回后安排 wait 定时器。
//
// 因为定时器变量在 run() 的闭包里，这里通过向 inbox 之外的方式传递不合适，
// 所以用一个专门的 channel 通知主循环。
func (r *Runtime) armWaitFromThink(seconds float64) {
	select {
	case r.waitRequest <- seconds:
	default:
		// 已经有挂起的等待请求，忽略。
	}
}

// waitRequest 用于把 wait 秒数从 think 传回 run。
// 有缓冲，避免阻塞。

// historyBefore 返回本批消息之前的上下文。
func (r *Runtime) historyBefore(batch []*domain.Message) []*domain.Message {
	if len(r.history) <= len(batch) {
		return nil
	}
	return r.history[:len(r.history)-len(batch)]
}

// 上下文裁切的保留常量。
//
// 逐字对齐参考实现 refs/MaiBot/src/maisaka/context/post_processor.py:16-17：
//
//	TRIM_TARGET_RATIO = 0.2
//	MIN_RETAINED_CHAT_MESSAGES = 5
//
// 这两个数字的分工：`MIN_RETAINED_CHAT_MESSAGES` 是**下限保护** ——
// 无论上限多小、无论裁得多狠，最近 5 条必须留着。没有它的话，
// 上限设成 3 条时裁完只剩 0~1 条，模型看不见当前在聊什么，
// 表现是「答非所问」而日志里一切正常。
//
// `TRIM_TARGET_RATIO` 是**裁到多少**：不是裁到上限，而是裁到上限的 20%。
// 裁到刚好等于上限的做法会导致「每来一条消息就裁一次」——
// 每次裁切都要重算摘要、都让缓存失效。一次裁狠一点、然后攒一段时间，
// 是更省的做法。
const (
	trimTargetRatio         = 0.2
	minRetainedChatMessages = 5
)

// trimHistory 裁剪上下文到配置上限。
//
// 裁掉的消息不能白白丢掉 —— 它们正是「聊天回想」的原料。
// 参考实现在同一个位置触发 mid_term memory 构建（裁切时把被丢掉的那段压缩成回想），
// 这里保持一致：裁得够多就丢一个后台任务去摘要，不阻塞消息处理。
//
// 触发条件有两套（对齐 post_processor.py:57-60）：
//   - 条数模式：剩余条数 >= 配置条数上限
//   - token 模式：上一轮模型返回的 prompt_tokens >= 配置 token 上限
//
// 裁切目标统一是 `max(5, base * 0.2)`（post_processor.py:62-63）。
func (r *Runtime) trimHistory() {
	limit := r.cfg.Get().SessionContextSize(r.isGroup)
	if limit <= 0 {
		return
	}

	// 决定「够不够裁」以及「按哪个基数算目标」。
	base := limit
	shouldTrim := len(r.history) >= limit
	if tokens := r.cfg.Get().MaxContextTokens(r.isGroup); tokens > 0 {
		// token 模式下，条数不再是触发器；基数换成当前剩余条数。
		// 对齐 post_processor.py:58-62 的
		// `retained_base = remaining_context_count if max_context_tokens is not None`。
		shouldTrim = r.lastPromptTokens >= tokens
		base = len(r.history)
	}
	if !shouldTrim || len(r.history) <= minRetainedChatMessages {
		return
	}

	target := int(float64(base) * trimTargetRatio)
	if target < minRetainedChatMessages {
		target = minRetainedChatMessages
	}
	// 目标不能比现在多，否则「裁」会变成「不裁」。
	if target >= len(r.history) {
		return
	}

	excess := len(r.history) - target
	removed := r.history[:excess]
	r.history = r.history[excess:]

	// 记录裁切事件。
	//
	// 参考实现的 flow.step: context.trimmed 是时间线上的一类独立事件
	// （ContextTrimCard，maisaka-monitor.tsx:2166），
	// 因为它意味着「模型从这一刻起看不到更早的内容了」——
	// 排查「机器人怎么忘了刚才说的」时，这是唯一线索。
	r.recordTrimEvent(len(removed), target)

	r.queueSummary(removed)
}

// recordTrimEvent 记录一次上下文裁切。
func (r *Runtime) recordTrimEvent(removed, keep int) {
	if r.store == nil || removed <= 0 {
		return
	}
	payload := fmt.Sprintf(`{"removed":%d,"keep":%d}`, removed, keep)

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), 3*time.Second)
	defer cancel()

	now := time.Now()
	if err := r.store.Reasoning().Save(ctx, &store.ReasoningRecord{
		SessionID:   r.sessionID,
		Kind:        "trim",
		Name:        "context.trimmed",
		Payload:     payload,
		CreatedAt:   now.Unix(),
		CreatedAtMS: now.UnixMilli(),
	}); err != nil {
		r.log.Warn("写入裁切事件失败", "err", err)
	}
}

// queueSummary 把被裁掉的消息交给摘要器。
//
// 异步且失败不报错：摘要只是「让模型以后还能想起来」的优化，
// 它既不能阻塞回复，也不能因为模型抽风而影响主流程。
//
// 节流：同一会话最多同时跑一个摘要任务。
// 历史一下子裁掉一大批时，逐条触发会瞬间打出去几十个请求。
//
// # 以前这里是「忙就直接丢」
//
// 旧代码是 `if r.summarizing { return }` —— 被裁掉的那批既进不了摘要、
// 也已经从 history 里删了，**永久消失**。现在改成排队合并：
// 把待摘要消息 append 到 pendingSummary，当前这把跑完再跑一批。
// 参考实现的压缩也是一批一批做的，不会因为上一批没完就丢掉新材料。
func (r *Runtime) queueSummary(removed []*domain.Message) {
	if r.summarizer == nil || len(removed) == 0 {
		return
	}
	if !r.cfg.Get().Memory.Enabled || !r.cfg.Get().Memory.SummaryEnabled {
		return
	}
	if len(removed) < r.cfg.Get().Memory.SummaryMinMessages {
		return
	}

	// 抄一份：removed 是底层数组的切片，后续 history 追加会覆盖它。
	batch := make([]*domain.Message, len(removed))
	copy(batch, removed)

	r.summaryMu.Lock()
	if r.summarizing {
		// 排队而不是丢弃。合并成一批跑：分多次请求既慢又更贵，
		// 而它们本来就是「同一段被裁掉的历史」。
		r.pendingSummary = append(r.pendingSummary, batch...)
		r.summaryMu.Unlock()
		r.log.Debug("摘要任务进行中，本批排队合并",
			"session", r.sessionID,
			"queued", len(r.pendingSummary),
		)
		return
	}
	r.summarizing = true
	r.summaryMu.Unlock()

	r.startSummary(batch)
}

// startSummary 起一个摘要 goroutine。
//
// 调用方负责在调用前把 r.summarizing 置 true（或由 applySummaryOutcome 放行后调用）。
// 结果通过 summaryResult 通道交回 run 协程，绝不跨协程直接写字段
// （AGENTS 第 68 条那类问题：裸字段跨协程写只有 -race 看得到）。
func (r *Runtime) startSummary(batch []*domain.Message) {
	if len(batch) == 0 {
		r.summaryMu.Lock()
		r.summarizing = false
		r.summaryMu.Unlock()
		return
	}

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()

		ctx, cancel := context.WithTimeout(r.ctx, 120*time.Second)
		defer cancel()

		summary, err := r.summarizer.Summarize(ctx, r.sessionID, r.key.TargetID, batch)
		if err != nil {
			r.log.Warn("生成聊天回想失败", "session", r.sessionID, "err", err)
			// 失败也要放行排队：否则闸门永远关着，之后每批都只能排队，
			// 内存里 pendingSummary 会无限涨。
			r.postSummaryOutcome(summaryOutcome{})
			return
		}
		if summary == nil {
			r.postSummaryOutcome(summaryOutcome{})
			return
		}
		r.postSummaryOutcome(summaryOutcome{text: summary.Summary, at: time.Now()})
	}()
}

// postSummaryOutcome 把结果交给 run 协程。
//
// 用阻塞式发送而不是 select+default：通道有缓冲（4），
// 且 run 协程每轮 select 都会收；丢掉一次结果会让「摘要完成」
// 这个信号彻底丢失，排队的那批就永远等不到放行。
// ctx 结束时也要能退出，所以带 ctx.Done。
func (r *Runtime) postSummaryOutcome(out summaryOutcome) {
	select {
	case r.summaryResult <- out:
	case <-r.ctx.Done():
	}
}

// effectiveFrequency 返回当前会话生效的回复频率。
//
// 私聊暂停时返回 0（= 静默消费）。
//
// 为什么不直接 return 0 而是走「频率 0」这条路：
// 门控里「频率 <= 0」的含义就是**静默消费** —— 消息进历史但不触发思考，
// 那正是「只接收消息并维护历史」的语义（参考 official_configs.py:676-680）。
// 另建一条「暂停」分支会让「暂停」与「静默」出现两套代码路径，
// 而它们的差别只有日志文案。
//
// 为什么 paused 优先于 private_talk_value：
// 1.4.8 已删掉 private_talk_value，paused 才是新版界面上能改的那个开关。
// 两者并存时以新版语义为准（private_talk_value 保留只是为了不破坏旧配置）。
func (r *Runtime) effectiveFrequency() float64 {
	// 走 TalkValueFor（带 platform + targetID）而不是 TalkValue：
	// 只有它才能匹配动态发言规则组（「这个群晚上少说话」这类配置）。
	// 用无上下文的简化版会让规则表配了却永远不生效 —— 那是第 50 条
	// 那类「改完没反应」的配置陷阱。
	return r.cfg.Get().TalkValueFor("qq", r.key.TargetID, r.isGroup, time.Now())
}



// messageShape 返回消息的「形状」，供防抖逻辑使用。
//
// 逐字照抄参考实现 refs/MaiBot/src/chat/debounce/message_adapter.py:get_message_shape：
//
//	kind = 1 if "image" in names else 2 if "emoji" in names else 3 if ... else 0
//	return kind, len(text)   # text 只来自 TextComponent
//
// kind: 0 = 纯文本/未知，1 = 含图片，2 = 含表情包（无图片），3 = 语音/文件/转发等。
//
// 为什么不能用 PlainText 判空：PlainText 是把段渲染成可读文本的结果，
// 图片会变成 "[图片]"、表情包会变成 "[表情包]" —— 它永远不会为空。
// 早期用 PlainText 判空导致 isBareImage / isPureEmoji 恒为 false，
// 于是「裸图开批至少 4 秒」与「纯表情包不延长等待」两条规则静默失效。
func messageShape(msg *domain.Message) (kind, textLen int) {
	if msg == nil {
		return 0, 0
	}

	var (
		hasImage bool
		hasEmoji bool
		hasOther bool // 语音 / 文件 / 转发
		text     strings.Builder
	)
	for _, seg := range msg.Segments {
		switch seg.Type {
		case domain.SegmentText:
			text.WriteString(seg.Text)
		case domain.SegmentImage:
			hasImage = true
		case domain.SegmentEmoji:
			hasEmoji = true
		case domain.SegmentVoice, domain.SegmentFile, domain.SegmentForward:
			hasOther = true
		}
	}

	switch {
	case hasImage:
		kind = 1
	case hasEmoji:
		kind = 2
	case hasOther:
		kind = 3
	default:
		kind = 0
	}

	return kind, len([]rune(strings.TrimSpace(text.String())))
}

// isBareImage 判断是否只有图片没有文字。
//
// 对应参考实现 runtime.py: is_bare_image=kind == 1 and length == 0。
func (r *Runtime) isBareImage(msg *domain.Message) bool {
	kind, length := messageShape(msg)
	return kind == 1 && length == 0
}

// isPureEmoji 判断是否只有表情包。
//
// 对应参考实现 runtime.py: is_pure_emoji=kind == 2 and length == 0。
func (r *Runtime) isPureEmoji(msg *domain.Message) bool {
	kind, length := messageShape(msg)
	return kind == 2 && length == 0
}

// ============ tool.Runtime 接口实现 ============

// IsGroup 返回是否群聊。
func (r *Runtime) IsGroup() bool { return r.isGroup }

// BotName 返回机器人名字。
func (r *Runtime) BotName() string { return r.botName }

// Conversation 返回最近的对话历史。
//
// 与 BuildReplyerMessages 保持同一套角色约定：机器人的发言是 assistant。
// 两边不一致的话，WebUI 时间线与“模型实际看到的上下文”会打架。
func (r *Runtime) Conversation() []llm.Message {
	items := mergeHistoryItems(r.history, r.botReplies, r.botName)
	out := make([]llm.Message, 0, len(items))
	for _, item := range items {
		if item.isSelf {
			if s := strings.TrimSpace(item.body); s != "" {
				out = append(out, llm.Message{Role: llm.RoleAssistant, Content: s})
			}
			continue
		}
		out = append(out, llm.Message{Role: llm.RoleUser, Content: item.text})
	}
	return out
}

// Wait 请求等待。
//
// 连续 wait 不设上限：参考实现 runtime.py:1685 的注释明确写着
// 「增加连续等待计数，但绝不强制停止」，到了 3 次之后靠提示词引导
// （mode_policy.py:21 build_consecutive_wait_reminders），不靠代码掐断。
// 早期这里有个 MaxConsecutiveWaitCount 上限，已连同配置项一起删除。
func (r *Runtime) Wait(seconds float64, reason string) error {
	r.toolState.waitRequested = true
	r.toolState.waitSeconds = seconds
	r.toolState.waitReason = reason
	return nil
}

// ConsecutiveWaits 返回当前已连续 wait 的次数（不含本次）。
//
// wait 工具要用它拼回执里的「连续 wait 次数：N。」（参考实现
// wait.py:73 的 consecutive_wait_count）。计数住在 State 里，
// 工具自己存一份会与循环里的计数各数各的。
func (r *Runtime) ConsecutiveWaits() int {
	if r.toolState == nil {
		return 0
	}
	return r.toolState.ConsecutiveWaits()
}

// Stop 结束本轮思考。
func (r *Runtime) Stop(reason string) {
	r.toolState.stopped = true
	r.toolState.stopReason = reason
}

// Reply 执行一次真实回复。
//
// 这是两段式的交界处：Planner 请求回复 → Replyer 生成正文 → 发送。
//
// 发送阶段的顺序严格对齐参考实现（refs/MaiBot/src/maisaka/builtin_tool/reply.py
// 与 builtin_tool/context.py:post_process_reply_message_items_async）：
//
//	第一条：@前缀 + 正文（引用挂在第一条上）
//	后续各条：正文分段，不重复 @ 也不重复引用
//	最后：图片、表情包各自单独一条（平台限制：一条消息只能一种内容）
func (r *Runtime) Reply(req tool.ReplyRequest) (tool.ReplyOutcome, error) {
	// 目标消息校验必须在**生成正文之前**做（参考实现 reply.py:559-572）：
	//   - 查不到就硬失败，并把 msg_id 回给模型，让它自己改
	//   - 静默继续的后果是「回复挂到了错误的目标上」，且日志里一句异常都没有
	//
	// msg_id 为空是合法的（1.4.8 允许「向当前会话主动发言」，reply.py:153-156）。
	targetID := strings.TrimSpace(req.MsgID)
	if targetID != "" && r.findMessageByID(targetID) == nil {
		return tool.ReplyOutcome{}, fmt.Errorf("%w，msg_id=%s",
			tool.ErrTargetMessageNotFound, toDisplayMessageID(targetID))
	}

	ctx, cancel := context.WithTimeout(r.ctx, 90*time.Second)
	defer cancel()

	// 第二段：生成正文。
	//
	// 三份补充材料在这里一起准备好：
	//   - 关键词反应：命中配置规则时给 Replyer 的硬要求
	//   - 表达习惯：从群里学到的句式与语气
	//
	// 两者都只影响「怎么说」，不改变「说什么」，所以放在 Replyer 而不是 Planner。
	// 参考实现也是这么分的：Planner 看不到 expression_habits 与 keyword_reaction。
	text, err := r.replyer.Generate(ctx, ReplyInput{
		SessionID:        r.sessionID,
		TurnID:           req.TurnID,
		IsGroup:          r.isGroup,
		History:          r.history,
		BotReplies:       r.botReplies,
		Reference:        req.Reference,
		Style:            req.Style,
		TargetMsgID:      req.MsgID,
		Now:              time.Now(),
		KeywordReaction:  r.buildKeywordReaction(),
		ExpressionHabits: r.buildExpressionHabits(),
		// 附件告诉 Replyer 而不是只告诉发送层：
		// 不说的话模型会在正文里写「（图）」或描述一张它杜撰的图。
		AttachPics:  req.AttachPics,
		AttachEmoji: req.AttachEmoji,
	})
	if err != nil {
		return tool.ReplyOutcome{}, err
	}

	// 分割成多条。参数映射（含唯一一处语义取反）在 splitConfigFrom 里。
	chunks := chat.SplitResponse(text, splitConfigFrom(r.cfg.Get()))
	if len(chunks) == 0 {
		return tool.ReplyOutcome{}, fmt.Errorf("回复内容为空")
	}
	// 参考实现就是这么做的：`_resolve_reply_quote` 只对首段正文抽样。
	//
	// 注意 quote 与 passiveTo 是两件不同的事：
	//   passiveTo = req.MsgID  占哪条入站消息的被动回复额度
	//   quote                 引用卡片指向哪条消息（REFIDX_ 形态）
	// 把两者混成一个参数正是之前引用发不出的原因之一。
	quote := r.decideQuote(req.MsgID, chunks[0])

	// @ 前缀只挂在第一条上，与参考实现一致。
	atSegments := r.buildAtSegments(req.AttachAt)

	var allIDs []string
	var allRefIdxs []string
	for i, chunk := range chunks {
		if i > 0 {
			// 多条之间留一点间隔，像人在连续打字。
			delay := chat.CalculateTypingTime(chunk, chat.TypingConfig{
				Speed:   r.cfg.Get().Response.TypingSpeed,
				Enabled: r.cfg.Get().Response.TypingSpeed > 0,
			})
			select {
			case <-ctx.Done():
				return tool.ReplyOutcome{
					Text:       strings.Join(chunks[:i], ""),
					MessageIDs: allIDs,
					RefIdxs:    allRefIdxs,
				}, ctx.Err()
			case <-time.After(delay):
			}
		}

		// 首条带 @ 前缀，后续各条只有正文。
		// 引用卡片也只在首条上挂（由 Send 内部处理）。
		segments := make([]domain.Segment, 0, len(atSegments)+1)
		var chunkQuote domain.Reference
		if i == 0 {
			segments = append(segments, atSegments...)
			chunkQuote = quote
		}
		segments = append(segments, domain.Text(chunk))

		sent, err := r.sender.SendSegments(ctx, r.scene(), r.targetID, segments, req.MsgID, chunkQuote)
		if err != nil {
			return tool.ReplyOutcome{Text: text, MessageIDs: allIDs, RefIdxs: allRefIdxs}, err
		}
		allIDs = append(allIDs, sent.MessageIDs...)
		allRefIdxs = append(allRefIdxs, sent.RefIdxs...)

		// 发出去的内容必须落库：重启后恢复上下文要靠它，
		// WebUI 的会话页也要能看到机器人说过什么。
		// 用独立 ctx，避免发送成功后调用方 ctx 已经取消而静默丢写。
		storeCtx, cancelStore := outboundContext(r.ctx)
		r.recordOutbound(storeCtx, segments, sent, chunkQuote.RefIdx)
		cancelStore()
	}

	// 图片：每条单独发，各自占一个被动回复序号。
	imgIDs, err := r.sendAttachedImages(ctx, req.MsgID, req.AttachPics)
	allIDs = append(allIDs, imgIDs...)
	if err != nil {
		// 正文已经发出去了，附件失败不该让上层以为整条回复失败。
		r.log.Warn("附加图片发送失败", "session", r.sessionID, "err", err)
	}

	// 刚发出的消息也要进引用计数器，否则下一轮的「上一句是不是我说的」是错的。
	r.recordOutboundQuote(allIDs)

	// 顺手更新本轮说话人的画像。
	//
	// 放在「回复成功之后」而不是「收到消息时」：回复成功说明这轮对话
	// 有实质内容且模型判断值得回应，是画像更新的好时机；
	// 而且不满足阈值时它立即返回，不产生任何模型调用。
	r.queueProfileUpdate()

	// 表情包：与图片一样单独一条。
	//
	// 异步发、不等结果：表情包只是锦上添花，不值得让整条回复多等一次上传。
	// 失败只记日志 —— 正文已经发出去了。
	if emo := strings.TrimSpace(req.AttachEmoji); emo != "" {
		if ref, ok := r.PickEmoji(emo); ok {
			if ids, eerr := r.sendEmojiWithAnchor(ref, req.MsgID); eerr == nil {
				allIDs = append(allIDs, ids...)
			} else {
				r.log.Warn("附带表情包发送失败", "session", r.sessionID, "err", eerr)
			}
		}
	}

	return tool.ReplyOutcome{Text: text, MessageIDs: allIDs, RefIdxs: allRefIdxs}, nil
}

// queueProfileUpdate 在后台更新本轮说话人的画像。
//
// 异步：画像要花一次模型调用，绝不能拖住回复。
// 同一时刻只跑一个：几个人同时说话时，串行更新比并发更省，
// 也不会因为并发写同一条画像记录互相覆盖。
func (r *Runtime) queueProfileUpdate() {
	if r.profileBuilder == nil || len(r.lastBatch) == 0 {
		return
	}
	if !r.cfg.Get().Memory.Enabled || !r.cfg.Get().Memory.ProfileEnabled {
		return
	}

	r.summaryMu.Lock()
	if r.updatingProfile {
		r.summaryMu.Unlock()
		return
	}
	r.updatingProfile = true
	r.summaryMu.Unlock()

	batch := make([]*domain.Message, len(r.lastBatch))
	copy(batch, r.lastBatch)

	// 本轮可能有多人说话，逐个尝试；不满足阈值的会立即返回。
	targets := make([]struct{ id, name string }, 0, 4)
	seen := make(map[string]struct{}, 4)
	for _, m := range batch {
		if m == nil || m.UserID == "" {
			continue
		}
		if _, dup := seen[m.UserID]; dup {
			continue
		}
		seen[m.UserID] = struct{}{}
		targets = append(targets, struct{ id, name string }{m.UserID, m.UserName})
		if len(targets) >= 4 {
			break
		}
	}

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer func() {
			r.summaryMu.Lock()
			r.updatingProfile = false
			r.summaryMu.Unlock()
		}()

		ctx, cancel := context.WithTimeout(r.ctx, 120*time.Second)
		defer cancel()

		for _, t := range targets {
			if _, err := r.profileBuilder.UpdateIfNeeded(
				ctx, r.key.Platform, t.id, r.sessionID, t.name, batch,
			); err != nil {
				r.log.Warn("更新人物画像失败", "user", t.id, "err", err)
			}
		}
	}()
}

// buildKeywordReaction 返回命中关键词反应的提示文本。
//
// 传进去的是「最近一条用户消息」，与参考实现一致：
// 只对正在回复的那条消息做匹配，而不是整个批次 ——
// 否则一条旧消息的关键词会在之后每条回复里反复触发。
func (r *Runtime) buildKeywordReaction() string {
	m := newKeywordMatcher(r.cfg.Get().Keyword.Rules)
	if m == nil {
		return ""
	}

	botIDs := make(map[string]struct{}, 2)
	if id := r.cfg.Get().Bot.AccountID; id != "" {
		botIDs[id] = struct{}{}
	}
	if id := r.cfg.Get().QQ.UnifiedAccountID; id != "" {
		botIDs[id] = struct{}{}
	}

	return m.match(lastUserText(r.lastBatch, botIDs))
}

// buildExpressionHabits 取几条学到的表达拼成注入文本。
func (r *Runtime) buildExpressionHabits() string {
	if r.store == nil || !r.cfg.Get().Learning.ExpressionEnabled {
		return ""
	}

	ctx, cancel := context.WithTimeout(r.ctx, 3*time.Second)
	defer cancel()

	items, err := r.store.Memory().ListExpressions(ctx, r.sessionID, r.cfg.Get().Learning.ExpressionMaxUsed)
	if err != nil {
		r.log.Warn("读取表达习惯失败", "session", r.sessionID, "err", err)
		return ""
	}
	if len(items) == 0 {
		return ""
	}

	lines := make([]string, 0, len(items))
	ids := make([]int64, 0, len(items))
	for _, it := range items {
		line := formatExpression(it.Situation, it.Style)
		if line == "" {
			continue
		}
		lines = append(lines, line)
		ids = append(ids, it.ID)
	}
	if len(lines) == 0 {
		return ""
	}

	// 用了就记一次，靠 used_count 做轮换：老是同几条会让说话方式变僵。
	if err := r.store.Memory().MarkExpressionsUsed(ctx, ids, time.Now()); err != nil {
		r.log.Warn("记录表达使用失败", "err", err)
	}

	return buildExpressionHabits(lines)
}

// buildAtSegments 把 attach_at 的 msg_id 列表解析成 at 段。
func (r *Runtime) buildAtSegments(msgIDs []string) []domain.Segment {
	if len(msgIDs) == 0 {
		return nil
	}

	out := make([]domain.Segment, 0, len(msgIDs))
	seen := make(map[string]struct{}, len(msgIDs))
	for _, raw := range msgIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		target := r.findMessageByID(id)
		if target == nil {
			r.log.Warn("attach_at 目标消息不在上下文内，跳过", "msg_id", id)
			continue
		}
		if target.UserID == "" {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, domain.At(target.UserID, target.UserName))
	}
	return out
}

// sendAttachedImages 发送随回复附带的图片。
//
// 图片来源是上下文消息里的 image/emoji 段：解析出二进制后重新上传发送。
// 参考实现对应的入口是 resolve_context_image。
//
// passiveTo 必须透传本轮触发的入站消息 ID（参考实现 reply.py:879 给
// 附加图片传 `reply_message=target_message`）：
//
//   - 传空串时被动额度用不上，只能按**主动消息**发。
//     这是纯损失 —— 被动额度有限额但免费，主动消息是另一套配额，
//     不该因为「附件是后发的一条」就把主动配额烧掉。
//   - 更糟的是它**不会报错**：消息照样发出去，只是配额口径悄悄错了。
//     早期版本这里传的就是空串，属于「按 1.3.x 旧语义写的、1.4.8 已废除」。
func (r *Runtime) sendAttachedImages(ctx context.Context, passiveTo string, pics []tool.AttachPic) ([]string, error) {
	if len(pics) == 0 {
		return nil, nil
	}

	var (
		ids     []string
		lastErr error
	)
	for _, pic := range pics {
		target := r.findMessageByID(pic.MsgID)
		if target == nil {
			r.log.Warn("attach_pic 目标消息不在上下文内，跳过", "msg_id", pic.MsgID)
			continue
		}
		binary, ok := pickImageBinary(target, pic.Index)
		if !ok {
			r.log.Warn("attach_pic 找不到对应图片", "msg_id", pic.MsgID, "index", pic.Index)
			continue
		}

		segments := []domain.Segment{{
			Type:   domain.SegmentImage,
			Binary: binary,
			URL:    pic.MsgID,
		}}
		sent, err := r.sender.SendSegments(ctx, r.scene(), r.targetID, segments, passiveTo, domain.Reference{})
		if err != nil {
			lastErr = err
			continue
		}
		ids = append(ids, sent.MessageIDs...)

		storeCtx, cancelStore := outboundContext(r.ctx)
		r.recordOutbound(storeCtx, segments, sent, "")
		cancelStore()
	}
	return ids, lastErr
}

// pickImageBinary 从消息里挑出第 index 张图片的二进制。
//
// 只认 image/emoji 段：这两类才有可能带二进制数据。
func pickImageBinary(msg *domain.Message, index int) ([]byte, bool) {
	if index < 0 {
		index = 0
	}
	seen := 0
	for _, seg := range msg.Segments {
		if seg.Type != domain.SegmentImage && seg.Type != domain.SegmentEmoji {
			continue
		}
		if len(seg.Binary) == 0 {
			// 没有二进制（例如来自数据库回填的占位段）时不算一张图。
			continue
		}
		if seen == index {
			return seg.Binary, true
		}
		seen++
	}
	return nil, false
}

// scene 返回出站场景。
func (r *Runtime) scene() string {
	if r.isGroup {
		return "group"
	}
	return "private"
}
// splitConfigFrom 把配置转成分割参数。
//
// 单独抽成函数是为了能被测试直接覆盖：这里藏着唯一一处
// **语义取反**（参考的 `remove_bracket_content` 默认 true = 剥离，
// 而 `chat.SplitConfig.KeepBracketContent` 的零值必须表示「保留」）。
//
// 取反写漏或接错字段的症状是「界面上能开关、行为一点不变」，
// 而 tools/cfgaudit 查不出来 —— 那个字段确实被读取了。
func splitConfigFrom(cfg *config.Config) chat.SplitConfig {
	return chat.SplitConfig{
		Enable:            cfg.Response.EnableSplit,
		MaxLength:         cfg.Response.MaxLength,
		MaxSentenceNum:    cfg.Response.MaxSentenceNum,
		MaxSplitNum:       cfg.Response.MaxSplitNum,
		ProtectKaomoji:    cfg.Response.ProtectKaomoji,
		OverflowReturnAll: cfg.Response.OverflowReturnAll,
		KeepBracketContent: !cfg.Response.RemoveBracketContent,
		Nickname:          cfg.Bot.Nickname,
	}
}

// SessionName 返回当前会话的显示名（可能为空）。
//
// 日程工具用它把「在哪个群建的」记下来（参考 schedule.py:130-133
// 的 `chat_manager.get_session_name`），到期时日志与回执里能看出是哪。
func (r *Runtime) SessionName() string {
	if r.store == nil || r.sessionID == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(r.ctx, 2*time.Second)
	defer cancel()
	sess, err := r.store.Sessions().Get(ctx, r.sessionID)
	if err != nil || sess == nil {
		return ""
	}
	return sess.DisplayName
}

// FindSourceMessage 按 msg_id 在当前上下文里反查消息，返回发言人。
//
// 日程工具的 `trigger_message_ids` 用它把「发起人」记成真实的
// user_id + 显示名，而不是信任模型给的 user_id
// （参考 schedule.py:110-126 的 `find_source_message_by_id`）。
//
// 先查 history（含本批），再查 botReplies 之外的历史 —— 不查库：
// 这个函数在工具执行路径上，而查库要连 SQLite；上下文里的消息
// 已经够覆盖「用户刚发的那条」这个实际用法。
func (r *Runtime) FindSourceMessage(msgID string) (string, string, bool) {
	msg := r.findMessageByID(msgID)
	if msg == nil || msg.UserID == "" {
		return "", "", false
	}
	name := msg.UserCardName
	if name == "" {
		name = msg.UserName
	}
	if name == "" {
		name = msg.UserID
	}
	return msg.UserID, name, true
}