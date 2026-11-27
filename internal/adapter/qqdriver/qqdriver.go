// Package qqdriver 把 internal/qq 的 Adapter 包装成 adapter.Driver。
//
// # 为什么要单独一个包而不是直接在 qq 包里实现 Driver
//
// 因为 internal/qq 是 QQ 平台的具体实现，它不该知道「路由键」「驱动标识」
// 「投递回执」这些跨平台的概念。反过来，adapter 包也不该依赖 qq。
// 这个包装层是两者的接缝：它依赖双方，双方互不依赖。
//
// 加第二个平台时（比如 Telegram），照这份文件再写一个包装即可，
// router 与 agent 一行都不用改。
//
// # 行为约束
//
// 这一层**不改变 qq 包的任何行为**：不重试、不改超时、不吞错误。
// 它只做三件事：
//  1. 把 InboundHandler 适配成 qq.Adapter 需要的回调签名
//  2. 把 adapter.OutboundMessage 还原成 qq 侧的调用参数
//  3. 把 qq 的发送结果翻译成 adapter.DeliveryReceipt
package qqdriver

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/adapter"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/qq"
)

// Platform 是 QQ 官方机器人适配器负责的平台名。
//
// 与参考实现的 PLATFORM 常量一致（refs/MaiBot-QQ-Adapter/plugin.py 里的 "qq"）。
// 小写，因为 adapter.RouteKey 会把平台名规范化成小写。
const Platform = "qq"

// DriverID 是注册表里的驱动标识。
//
// 与 platform 分开是因为一个平台可能有多个驱动（多账号、不同协议）。
// 内置的 QQ 官方适配器用这个固定 ID；将来接 OneBot 可以用 "qq.onebot"。
const DriverID = "qq.official"

// Options 是构造 QQ 驱动需要的参数。
type Options struct {
	// Client 是 QQ OpenAPI 客户端。
	Client *qq.Client
	// Intents 是网关订阅的事件类型，来自配置 qq.intents。
	Intents int
	// AccountID 是配置里声明的机器人账号，用于构造路由键。可空。
	//
	// 优先用配置值而不是等网关 READY 回填：注册表需要在启动阶段
	// 就能解析路由，而 READY 是异步的。真正就绪后由 Descriptor 现读网关值。
	AccountID string
	// Scope 是额外路由作用域，一般留空。
	Scope string
	// ReconnectDelay 是网关断线重连间隔。<= 0 时用 qq 包的默认值。
	ReconnectDelay time.Duration
	// AliasNames 是 bot.alias_names，用于「有没有人提到机器人」的判定。
	//
	// 不传的后果是「别人用小名叫机器人，它完全没反应」——
	// 配置里能填、界面上能改，但永远不生效。
	AliasNames []string
}

// Driver 是 QQ 官方机器人适配器的驱动包装。
type Driver struct {
	inner *qq.Adapter
	desc  adapter.DriverDescriptor
	delay time.Duration
	log   *logx.Logger

	// handler 是注入的入站回调。
	//
	// 不加锁的读写在 Start 之前完成（宿主先 OnInbound 再 Start），
	// 但 Stop 可能在运行期被调用，所以用 mu 保护可变字段。
	mu      sync.RWMutex
	handler adapter.InboundHandler

	// onCommand 是管理命令回调，由宿主注入。
	//
	// 命令必须比聊天消息先处理：/assign_id 这类绑定命令如果进了聊天流，
	// 模型会把它当成普通发言。参考实现同样是在消息进入处理链之前拦。
	onCommand func(msg *domain.Message, scene, target string) bool

	// stopCancel 用于从外部打断 Start 的阻塞。
	//
	// qq.Adapter.Run 只认 ctx，而 Driver.Start 的契约是「阻塞直到 ctx 取消」。
	// 这里自己派生一个 ctx，Stop 时 cancel 它，从而满足 Stop 幂等的要求
	// （宿主可能重复调 Stop，也可能在 Start 之前就调）。
	stopCancel context.CancelFunc
}

// New 创建一个 QQ 驱动。
func New(opts Options) *Driver {
	d := &Driver{
		inner: qq.NewAdapter(opts.Client, opts.Intents),
		delay: opts.ReconnectDelay,
		log:   logx.Get("adapter.qq"),
		desc: adapter.DriverDescriptor{
			DriverID:  DriverID,
			Kind:      adapter.KindNative,
			Platform:  Platform,
			AccountID: opts.AccountID,
			Scope:     opts.Scope,
		},
	}

	// 把 qq 的入站回调接到驱动层。
	// 别名必须在 Run 之前注入：handleEvent 在网关协程读它做提及判定。
	d.inner.SetAliasNames(opts.AliasNames)
	d.inner.OnMessage(d.forwardInbound)
	return d
}

// Adapter 返回内部的 qq.Adapter。
//
// 给 app 层用：Sender（agent.Sender）和入站接线还在它身上。
// 抽象层只是加了一层身份与路由，不试图把 qq 包全部吃掉 ——
// 那会把这次改动从「加一层」变成「重写一遍」，风险完全不同。
func (d *Driver) Adapter() *qq.Adapter { return d.inner }

// Descriptor 实现 adapter.Driver。
//
// AccountID 优先取网关回填的真实账号：多账号部署时，配置里的值可能为空
// 或与实际不一致，而路由必须按真实账号走，否则消息会发到错的账号上。
func (d *Driver) Descriptor() adapter.DriverDescriptor {
	desc := d.desc
	if actual := d.inner.AccountID(); actual != "" {
		desc.AccountID = actual
	}
	return desc
}

// OnInbound 实现 adapter.Driver。
func (d *Driver) OnInbound(handler adapter.InboundHandler) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.handler = handler
}

// OnCommand 注册管理命令回调。
//
// 这是驱动层自己的扩展点，不属于 adapter.Driver 的最小契约 ——
// 不是每个平台都有「绑定命令」这种概念。app 层按需调用。
func (d *Driver) OnCommand(fn func(msg *domain.Message, scene, target string) bool) {
	d.onCommand = fn
}

// Start 实现 adapter.Driver：启动网关，阻塞直到 ctx 取消或 Stop 被调用。
func (d *Driver) Start(ctx context.Context) error {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()

	d.mu.Lock()
	d.stopCancel = cancel
	d.mu.Unlock()

	err := d.inner.Run(rctx, d.delay)

	// ctx 取消导致的退出是正常的，不当成错误。
	// 区分这两种情况很重要：上层要据此判断「是宿主让停」还是「网关崩了」，
	// 前者不该触发重启或告警。
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

// Stop 实现 adapter.Driver。幂等。
func (d *Driver) Stop() error {
	d.mu.Lock()
	cancel := d.stopCancel
	d.stopCancel = nil
	d.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	d.inner.Stop()
	return nil
}

// Send 实现 adapter.Driver：把出站消息翻译成 qq 侧调用。
func (d *Driver) Send(ctx context.Context, msg adapter.OutboundMessage, route adapter.RouteKey) (adapter.DeliveryReceipt, error) {
	receipt := adapter.DeliveryReceipt{
		InternalMessageID: msg.InternalMessageID,
		RouteKey:          route,
		DriverID:          DriverID,
		DriverKind:        adapter.KindNative,
	}

	segments, ok := msg.Segments.([]domain.Segment)
	if !ok {
		// 类型不对是装配期的编程错误，不能当成「发了个空消息」静默放过。
		// 静默放过的现象是「插件日志显示发送成功，群里什么都没有」。
		receipt.Status = adapter.DeliveryFailed
		receipt.Error = fmt.Sprintf("qqdriver: Segments 类型应为 []domain.Segment，实际 %T", msg.Segments)
		return receipt, fmt.Errorf("%s", receipt.Error)
	}

	quote, _ := msg.Quote.(domain.Reference)

	result, err := d.inner.SendSegments(ctx, msg.Scene, msg.TargetID, segments, msg.PassiveTo, quote)
	if err != nil {
		receipt.Status = adapter.DeliveryFailed
		receipt.Error = err.Error()
		return receipt, err
	}

	receipt.Status = adapter.DeliverySent
	if len(result.MessageIDs) > 0 {
		receipt.ExternalMessageID = result.MessageIDs[0]
	}
	return receipt, nil
}

// forwardInbound 把 qq 的入站消息转成 adapter.InboundMessage 再交给上层。
//
// 路由键必须在这里就定好：上层不知道「这条消息属于哪个驱动的哪个账号」，
// 而发送时正是靠路由键找回同一个驱动的。
func (d *Driver) forwardInbound(msg *domain.Message, scene, target, accountID string) {
	// 管理命令优先处理，不进聊天流。
	// 参考实现同样在消息进入处理链之前拦命令。
	if d.onCommand != nil && d.onCommand(msg, scene, target) {
		return
	}

	d.mu.RLock()
	handler := d.handler
	d.mu.RUnlock()

	if handler == nil {
		d.log.Warn("收到消息但没有入站回调，丢弃", "message_id", msg.MessageID)
		return
	}

	route, err := adapter.NewRouteKey(Platform, accountID, d.desc.Scope)
	if err != nil {
		d.log.Warn("构造路由键失败，丢弃消息", "err", err)
		return
	}

	inbound := adapter.InboundMessage{
		RouteKey:          route,
		DriverID:          DriverID,
		DriverKind:        adapter.KindNative,
		ExternalMessageID: msg.MessageID,
		Scene:             scene,
		TargetID:          target,
		// 把原始消息挂在 context 之外的地方：
		// 上层需要 domain.Message 全文（段、引用、附件），
		// 而 InboundMessage 只描述路由与去重所需的字段。
		Message: msg,
	}

	if err := handler(context.Background(), inbound); err != nil {
		d.log.Warn("入站消息被上层拒绝", "err", err, "message_id", msg.MessageID)
	}
}
