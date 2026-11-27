package qqdriver

import (
	"context"
	"errors"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/adapter"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/qq"
)

// newOfflineClient 返回一个不会发出能成功的网络请求的客户端。
//
// 地址指向回环地址的 1 号端口（几乎必然拒绝连接）：
// 这些测试都不真正发包，只验证包装层的行为。
// 万一某条测试真的发了包，它会立刻失败而不是打到线上。
func newOfflineClient() *qq.Client {
	return qq.NewClient("http://127.0.0.1:1", "test-app-id", "test-app-secret")
}

// newTestDriver 创建一个不发网络的驱动，用于测试包装层逻辑。
//
// Client 的地址指向一个不存在的本地端口：这些测试都不真正发包，
// 只验证包装层的行为（类型适配、回执翻译、回调转发）。
func newTestDriver() *Driver {
	return New(Options{
		// APIBaseURL 写成不可达地址，确保测试不会误发真实请求。
		Client:         newOfflineClient(),
		Intents:        1 << 25,
		AccountID:      "declared-account",
		Scope:          "s1",
		ReconnectDelay: 0,
	})
}

// Descriptor 必须满足 adapter.Driver 的契约：ID / Kind / Platform 都对。
func TestDescriptor(t *testing.T) {
	d := newTestDriver()
	desc := d.Descriptor()

	if desc.DriverID != DriverID {
		t.Fatalf("DriverID = %q, 期望 %q", desc.DriverID, DriverID)
	}
	if desc.Kind != adapter.KindNative {
		t.Fatalf("Kind = %q, 期望 %q", desc.Kind, adapter.KindNative)
	}
	if desc.Platform != Platform {
		t.Fatalf("Platform = %q, 期望 %q", desc.Platform, Platform)
	}
	// 网关没 READY 时用配置里声明的账号。
	if desc.AccountID != "declared-account" {
		t.Fatalf("AccountID = %q, 期望 declared-account", desc.AccountID)
	}
	if desc.Scope != "s1" {
		t.Fatalf("Scope = %q, 期望 s1", desc.Scope)
	}
}

// 驱动能注册进注册表并按路由解析出来。
// 这是「适配器抽象真的接上了」的最小证据。
func TestRegistersIntoTypedRegistry(t *testing.T) {
	d := newTestDriver()
	r := adapter.NewRegistry()
	r.MustRegister(d, 0)

	route := adapter.MustRouteKey(Platform, "declared-account", "s1")
	got, err := r.Resolve(route)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(got) != 1 || got[0].Descriptor.DriverID != DriverID {
		t.Fatalf("解析结果 = %+v", got)
	}

	// 平台名大小写不该影响匹配（RouteKey 会规范化）。
	got, err = r.Resolve(adapter.MustRouteKey("QQ", "declared-account", "s1"))
	if err != nil {
		t.Fatalf("大写平台名解析失败: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("大写平台名解析出 %d 个", len(got))
	}
}

// Segments 类型不对时必须报错，不能当成「发了个空消息」静默放过。
//
// 静默放过的现象是「插件日志显示发送成功，群里什么都没有」。
func TestSendRejectsWrongSegmentType(t *testing.T) {
	d := newTestDriver()

	receipt, err := d.Send(context.Background(), adapter.OutboundMessage{
		InternalMessageID: "m1",
		Scene:             "group",
		TargetID:          "g1",
		Segments:          "这是错的类型",
	}, adapter.MustRouteKey(Platform, "", ""))

	if err == nil {
		t.Fatal("Segments 类型错误时应该报错")
	}
	if receipt.Status != adapter.DeliveryFailed {
		t.Fatalf("回执状态 = %q, 期望 failed", receipt.Status)
	}
	if receipt.InternalMessageID != "m1" {
		t.Fatalf("回执没带上内部消息 ID: %q", receipt.InternalMessageID)
	}
	if receipt.Error == "" {
		t.Fatal("回执错误信息不能为空")
	}
}

// 空段列表不该发出去，也不该报错（qq 层的既有语义）。
func TestSendEmptySegments(t *testing.T) {
	d := newTestDriver()

	receipt, err := d.Send(context.Background(), adapter.OutboundMessage{
		InternalMessageID: "m1",
		Scene:             "group",
		TargetID:          "g1",
		Segments:          []domain.Segment{},
	}, adapter.MustRouteKey(Platform, "", ""))

	if err != nil {
		t.Fatalf("空段不该报错: %v", err)
	}
	// qq 层对空段返回空结果，包装层应视为成功且没有外部 ID。
	if receipt.Status != adapter.DeliverySent {
		t.Fatalf("回执状态 = %q, 期望 sent", receipt.Status)
	}
	if receipt.ExternalMessageID != "" {
		t.Fatalf("空段不该有外部消息 ID，实际 %q", receipt.ExternalMessageID)
	}
}

// 入站回调要能收到消息，且路由键按平台 + 账号 + scope 正确构造。
func TestForwardInboundBuildsRoute(t *testing.T) {
	d := newTestDriver()

	var got adapter.InboundMessage
	d.OnInbound(func(_ context.Context, msg adapter.InboundMessage) error {
		got = msg
		return nil
	})

	// 直接调内部转发逻辑，绕开真实网关。
	msg := &domain.Message{
		ID:        "i1",
		Platform:  "qq",
		MessageID: "ext-1",
		PlainText: "你好",
	}
	d.forwardInbound(msg, "group", "g1", "account-from-gateway")

	if got.ExternalMessageID != "ext-1" {
		t.Fatalf("ExternalMessageID = %q, 期望 ext-1", got.ExternalMessageID)
	}
	if got.DriverID != DriverID {
		t.Fatalf("DriverID = %q", got.DriverID)
	}
	if got.Scene != "group" || got.TargetID != "g1" {
		t.Fatalf("Scene/TargetID = %q/%q, 期望 group/g1", got.Scene, got.TargetID)
	}
	// 路由用的是网关回填的真实账号，不是配置里的声明值。
	if got.RouteKey.AccountID != "account-from-gateway" {
		t.Fatalf("路由账号 = %q, 期望 account-from-gateway", got.RouteKey.AccountID)
	}
	if got.RouteKey.Platform != Platform {
		t.Fatalf("路由平台 = %q", got.RouteKey.Platform)
	}
	// 原始消息必须原样带上去，上层要靠它拿段、引用、附件。
	if got.Message != msg {
		t.Fatal("原始消息没有原样传递")
	}
}

// 管理命令返回 true 时，消息不进聊天流。
//
// 这条很关键：/assign_id 这类命令如果进了聊天流，
// 模型会把它当成普通发言去回复。
func TestCommandShortCircuitsInbound(t *testing.T) {
	d := newTestDriver()

	called := 0
	d.OnInbound(func(_ context.Context, _ adapter.InboundMessage) error {
		called++
		return nil
	})

	var commandSeen []string
	d.OnCommand(func(_ *domain.Message, scene, target string) bool {
		commandSeen = append(commandSeen, scene+"/"+target)
		return true // 已处理
	})

	msg := &domain.Message{ID: "i1", MessageID: "ext-1"}
	d.forwardInbound(msg, "group", "g1", "acc")

	if len(commandSeen) != 1 {
		t.Fatalf("命令回调被调用 %d 次, 期望 1", len(commandSeen))
	}
	if called != 0 {
		t.Fatalf("命令已处理，入站回调不该被调用，实际调用 %d 次", called)
	}
}

// 命令回调返回 false 时消息继续进聊天流。
func TestCommandPassesThrough(t *testing.T) {
	d := newTestDriver()

	called := 0
	d.OnInbound(func(_ context.Context, _ adapter.InboundMessage) error {
		called++
		return nil
	})
	d.OnCommand(func(_ *domain.Message, _, _ string) bool { return false })

	d.forwardInbound(&domain.Message{MessageID: "ext-1"}, "group", "g1", "acc")

	if called != 1 {
		t.Fatalf("命令未处理，入站回调应被调用 1 次，实际 %d", called)
	}
}

// 没有入站回调时消息被丢弃，不该 panic。
func TestInboundWithoutHandlerDoesNotPanic(t *testing.T) {
	d := newTestDriver()
	// 故意不注册 handler。
	d.forwardInbound(&domain.Message{MessageID: "ext-1"}, "private", "u1", "acc")
}

// 上层拒绝消息（回调返回错误）不能影响驱动本身。
func TestInboundHandlerErrorIsContained(t *testing.T) {
	d := newTestDriver()
	d.OnInbound(func(_ context.Context, _ adapter.InboundMessage) error {
		return errors.New("上层拒绝")
	})

	// 不该 panic，也不该让错误冒到驱动外。
	d.forwardInbound(&domain.Message{MessageID: "ext-1"}, "private", "u1", "acc")
}

// Adapter() 返回内部 qq.Adapter，供 app 层拿 Sender。
func TestAdapterAccessor(t *testing.T) {
	d := newTestDriver()
	if d.Adapter() == nil {
		t.Fatal("Adapter() 不该返回 nil")
	}
}

// Stop 幂等：重复调用不 panic。
func TestStopIdempotent(t *testing.T) {
	d := newTestDriver()
	if err := d.Stop(); err != nil {
		t.Fatalf("首次 Stop 失败: %v", err)
	}
	if err := d.Stop(); err != nil {
		t.Fatalf("二次 Stop 失败: %v", err)
	}
}
