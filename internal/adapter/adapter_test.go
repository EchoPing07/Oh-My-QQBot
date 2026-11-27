package adapter

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

// fakeDriver 是测试用的驱动。
type fakeDriver struct {
	desc DriverDescriptor
	// sendResult 是 Send 返回的回执，零值时返回成功。
	sendResult DeliveryReceipt
	// sendErr 是 Send 返回的错误。
	sendErr error
	// startErr 是 Start 返回的错误。
	startErr error
	// handler 是注入的入站回调。
	handler InboundHandler
	// sent 记录收到过的出站消息。
	sent []OutboundMessage

	mu      sync.Mutex
	started int
	stopped int
}

func newFakeDriver(id, platform, account, scope string) *fakeDriver {
	return &fakeDriver{desc: DriverDescriptor{
		DriverID:  id,
		Kind:      KindNative,
		Platform:  platform,
		AccountID: account,
		Scope:     scope,
	}}
}

func (f *fakeDriver) Descriptor() DriverDescriptor { return f.desc }
func (f *fakeDriver) Start(ctx context.Context) error {
	f.mu.Lock()
	f.started++
	f.mu.Unlock()
	if f.startErr != nil {
		return f.startErr
	}
	<-ctx.Done()
	return nil
}
func (f *fakeDriver) Stop() error {
	f.mu.Lock()
	f.stopped++
	f.mu.Unlock()
	return nil
}
func (f *fakeDriver) OnInbound(h InboundHandler) { f.handler = h }

// sentCount 返回收到过的出站投递次数。
func (f *fakeDriver) sentCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}
func (f *fakeDriver) Send(_ context.Context, msg OutboundMessage, route RouteKey) (DeliveryReceipt, error) {
	f.mu.Lock()
	f.sent = append(f.sent, msg)
	f.mu.Unlock()

	if f.sendErr != nil {
		return DeliveryReceipt{
			InternalMessageID: msg.InternalMessageID,
			RouteKey:          route,
			Status:            DeliveryFailed,
			DriverID:          f.desc.DriverID,
			Error:             f.sendErr.Error(),
		}, f.sendErr
	}
	if f.sendResult.Status != "" {
		return f.sendResult, nil
	}
	return DeliveryReceipt{
		InternalMessageID: msg.InternalMessageID,
		RouteKey:          route,
		Status:            DeliverySent,
		DriverID:          f.desc.DriverID,
		ExternalMessageID: "ext-" + msg.InternalMessageID,
	}, nil
}

// RouteKey 规范化：platform 转小写、去空白、空串视为未设置。
func TestNewRouteKeyNormalizes(t *testing.T) {
	k, err := NewRouteKey("  QQ  ", " 123 ", " ")
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	if k.Platform != "qq" {
		t.Fatalf("Platform = %q, 期望 qq（应转小写并去空白）", k.Platform)
	}
	if k.AccountID != "123" {
		t.Fatalf("AccountID = %q, 期望 123", k.AccountID)
	}
	if k.Scope != "" {
		t.Fatalf("Scope = %q, 期望空（纯空白应视为未设置）", k.Scope)
	}
}

// platform 为空必须报错，不能静默接受。
// 静默接受的表现是消息永远投不出去、且没有任何报错。
func TestNewRouteKeyRejectsEmptyPlatform(t *testing.T) {
	if _, err := NewRouteKey("", "", ""); err == nil {
		t.Fatal("空 platform 应该报错")
	}
	if _, err := NewRouteKey("   ", "", ""); err == nil {
		t.Fatal("纯空白 platform 应该报错")
	}
}

// 回退顺序必须与参考实现 types.py:RouteKey.resolution_order() 逐条一致。
//
// 参考实现的分支：
//
//	account + scope 都有 → 自身 / 只 account / 只 scope / 全默认  （4 项）
//	只有 account        → 自身 / 全默认                          （2 项）
//	只有 scope          → 自身 / 全默认                          （2 项）
//	都没有              → 自身                                  （1 项，不重复追加）
func TestResolutionOrder(t *testing.T) {
	cases := []struct {
		name  string
		input RouteKey
		want  []RouteKey
	}{
		{
			name:  "account 和 scope 都有",
			input: RouteKey{Platform: "qq", AccountID: "a1", Scope: "s1"},
			want: []RouteKey{
				{Platform: "qq", AccountID: "a1", Scope: "s1"},
				{Platform: "qq", AccountID: "a1"},
				{Platform: "qq", Scope: "s1"},
				{Platform: "qq"},
			},
		},
		{
			name:  "只有 account",
			input: RouteKey{Platform: "qq", AccountID: "a1"},
			want: []RouteKey{
				{Platform: "qq", AccountID: "a1"},
				{Platform: "qq"},
			},
		},
		{
			name:  "只有 scope",
			input: RouteKey{Platform: "qq", Scope: "s1"},
			want: []RouteKey{
				{Platform: "qq", Scope: "s1"},
				{Platform: "qq"},
			},
		},
		{
			name:  "都没有，只有自身不重复",
			input: RouteKey{Platform: "qq"},
			want:  []RouteKey{{Platform: "qq"}},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := c.input.ResolutionOrder()
			if len(got) != len(c.want) {
				t.Fatalf("回退链 %d 项, 期望 %d 项（实际 %v）", len(got), len(c.want), got)
			}
			for i := range c.want {
				if got[i] != c.want[i] {
					t.Fatalf("第 %d 项 = %v, 期望 %v（完整 %v）", i, got[i], c.want[i], got)
				}
			}
		})
	}
}

// DedupeScope 格式与参考实现 to_dedupe_scope 一致：platform:account:scope，空值填 *。
func TestDedupeScope(t *testing.T) {
	cases := map[RouteKey]string{
		{Platform: "qq", AccountID: "a", Scope: "s"}: "qq:a:s",
		{Platform: "qq", AccountID: "a"}:             "qq:a:*",
		{Platform: "qq"}:                             "qq:*:*",
	}
	for k, want := range cases {
		if got := k.DedupeScope(); got != want {
			t.Fatalf("%v.DedupeScope() = %q, 期望 %q", k, got, want)
		}
	}
}

// 驱动描述校验：缺 DriverID / 缺 Platform / 缺 Kind / 未知 Kind 都要报错。
func TestDescriptorValidation(t *testing.T) {
	cases := []struct {
		name string
		desc DriverDescriptor
	}{
		{"缺 DriverID", DriverDescriptor{Kind: KindNative, Platform: "qq"}},
		{"缺 Platform", DriverDescriptor{DriverID: "d", Kind: KindNative}},
		{"缺 Kind", DriverDescriptor{DriverID: "d", Platform: "qq"}},
		{"未知 Kind", DriverDescriptor{DriverID: "d", Kind: "bogus", Platform: "qq"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := NewRegistry()
			d := newFakeDriver("x", "qq", "", "")
			d.desc = c.desc
			if err := r.Register(d, 0); !errors.Is(err, ErrInvalidDriver) {
				t.Fatalf("返回 %v, 期望 ErrInvalidDriver", err)
			}
		})
	}
}

func TestRegisterAndGet(t *testing.T) {
	r := NewRegistry()
	d := newFakeDriver("qq1", "qq", "a1", "")
	if err := r.Register(d, 0); err != nil {
		t.Fatalf("注册失败: %v", err)
	}
	if r.Len() != 1 {
		t.Fatalf("Len = %d, 期望 1", r.Len())
	}

	got, ok := r.Get("qq1")
	if !ok {
		t.Fatal("Get 没取到刚注册的驱动")
	}
	if got != d {
		t.Fatal("取到的驱动不是同一个实例")
	}

	// platform 应被规范化为小写。
	reg, _ := r.Registration("qq1")
	if reg.Descriptor.Platform != "qq" {
		t.Fatalf("Platform = %q, 期望 qq", reg.Descriptor.Platform)
	}
}

// 重复 driver_id 必须报错，不能静默覆盖。
// 静默覆盖会让消息发到不该发的账号上，且没有任何日志。
func TestRegisterRejectsDuplicate(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(newFakeDriver("dup", "qq", "", ""), 0)

	err := r.Register(newFakeDriver("dup", "telegram", "", ""), 0)
	if !errors.Is(err, ErrDuplicateDriver) {
		t.Fatalf("返回 %v, 期望 ErrDuplicateDriver", err)
	}
	if r.Len() != 1 {
		t.Fatalf("重复注册后 Len = %d, 期望 1", r.Len())
	}
}

func TestRegisterRejectsNil(t *testing.T) {
	r := NewRegistry()
	if err := r.Register(nil, 0); !errors.Is(err, ErrInvalidDriver) {
		t.Fatalf("返回 %v, 期望 ErrInvalidDriver", err)
	}
}

// List 支持按类型与平台过滤，对应参考实现 registry.py:list。
func TestListFilters(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(newFakeDriver("qq1", "qq", "", ""), 0)
	r.MustRegister(newFakeDriver("qq2", "qq", "", ""), 0)
	local := newFakeDriver("web", "webui", "", "")
	local.desc.Kind = KindLocal
	r.MustRegister(local, 0)

	if got := r.List("", ""); len(got) != 3 {
		t.Fatalf("全部驱动 %d 个, 期望 3", len(got))
	}
	if got := r.List("", "qq"); len(got) != 2 {
		t.Fatalf("qq 平台驱动 %d 个, 期望 2", len(got))
	}
	if got := r.List(KindLocal, ""); len(got) != 1 || got[0].DriverID != "web" {
		t.Fatalf("本地驱动 = %+v", got)
	}
	if got := r.List(KindNative, "webui"); len(got) != 0 {
		t.Fatalf("native + webui 应该有 0 个，实际 %d", len(got))
	}
}

// 路由解析：精确匹配优先，逐级回退。
func TestResolveFallback(t *testing.T) {
	r := NewRegistry()

	// 一个只绑定 qq 全局的驱动。
	generic := newFakeDriver("generic", "qq", "", "")
	r.MustRegister(generic, 0)

	// 查询「qq + 账号 a1」，精确层没有绑定，应回退到全局。
	got, err := r.Resolve(RouteKey{Platform: "qq", AccountID: "a1"})
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(got) != 1 || got[0].Descriptor.DriverID != "generic" {
		t.Fatalf("解析结果 = %+v, 期望 [generic]", got)
	}

	// 加上精确绑定后，精确的应该在前面。
	specific := newFakeDriver("specific", "qq", "a1", "")
	r.MustRegister(specific, 0)

	got, err = r.Resolve(RouteKey{Platform: "qq", AccountID: "a1"})
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("解析结果 %d 个, 期望 2（具体 + 兜底）", len(got))
	}
	if got[0].Descriptor.DriverID != "specific" {
		t.Fatalf("第一个应为 specific，实际 %q", got[0].Descriptor.DriverID)
	}
	if got[1].Descriptor.DriverID != "generic" {
		t.Fatalf("第二个应为 generic，实际 %q", got[1].Descriptor.DriverID)
	}
}

// 同一驱动在回退链上只能出现一次（去重）。
func TestResolveDeduplicates(t *testing.T) {
	r := NewRegistry()
	d := newFakeDriver("d", "qq", "", "")
	r.MustRegister(d, 0)

	// 这个驱动的绑定键是 qq:*:*，回退链的最后一级也是它，
	// 但中间几级没有绑定，所以只应出现一次。
	got, err := r.Resolve(RouteKey{Platform: "qq", AccountID: "a", Scope: "s"})
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("解析结果 %d 个, 期望 1（不应重复）", len(got))
	}
}

// 多个驱动绑在同一路由键时，按优先级降序。
func TestResolvePriorityOrder(t *testing.T) {
	r := NewRegistry()
	low := newFakeDriver("low", "qq", "", "")
	high := newFakeDriver("high", "qq", "", "")
	r.MustRegister(low, 1)
	r.MustRegister(high, 10)

	got, err := r.Resolve(RouteKey{Platform: "qq"})
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("解析结果 %d 个, 期望 2", len(got))
	}
	if got[0].Descriptor.DriverID != "high" {
		t.Fatalf("第一个应为 high（优先级 10），实际 %q", got[0].Descriptor.DriverID)
	}
}

// 找不到驱动时返回 ErrNoDriver 且带路由键。
func TestResolveNoDriver(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(newFakeDriver("qq1", "qq", "", ""), 0)

	_, err := r.Resolve(RouteKey{Platform: "telegram"})
	if !errors.Is(err, ErrNoDriver) {
		t.Fatalf("返回 %v, 期望 ErrNoDriver", err)
	}
	if !strings.Contains(err.Error(), "telegram") {
		t.Fatalf("错误信息 %q 没带路由键", err.Error())
	}
}

// 注销驱动时要一并清掉它的路由绑定，否则 Resolve 会返回不存在的驱动。
func TestUnregisterClearsBindings(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(newFakeDriver("d", "qq", "", ""), 0)

	if _, ok := r.Unregister("d"); !ok {
		t.Fatal("注销已注册的驱动应该成功")
	}
	if r.Len() != 0 {
		t.Fatalf("注销后 Len = %d, 期望 0", r.Len())
	}
	if _, err := r.Resolve(RouteKey{Platform: "qq"}); !errors.Is(err, ErrNoDriver) {
		t.Fatalf("注销后解析应返回 ErrNoDriver，实际 %v", err)
	}
	if _, ok := r.Unregister("d"); ok {
		t.Fatal("重复注销应该返回 false")
	}
}

// Bind 给已注册驱动追加路由；驱动不存在时报错。
func TestBind(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(newFakeDriver("d", "qq", "a1", ""), 0)

	// 给它再绑一条 scope 路由。
	if err := r.Bind(RouteKey{Platform: "qq", Scope: "s1"}, "d", 0); err != nil {
		t.Fatalf("绑定失败: %v", err)
	}
	got, err := r.Resolve(RouteKey{Platform: "qq", Scope: "s1"})
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(got) != 1 || got[0].Descriptor.DriverID != "d" {
		t.Fatalf("解析结果 = %+v", got)
	}

	// 绑到不存在的驱动必须报错，否则就是一条死绑定。
	if err := r.Bind(RouteKey{Platform: "qq"}, "nonexistent", 0); !errors.Is(err, ErrNoDriver) {
		t.Fatalf("绑到不存在的驱动返回 %v, 期望 ErrNoDriver", err)
	}

	// 重复绑同一对应该幂等，不产生重复项。
	if err := r.Bind(RouteKey{Platform: "qq", Scope: "s1"}, "d", 5); err != nil {
		t.Fatalf("重复绑定失败: %v", err)
	}
	got, _ = r.Resolve(RouteKey{Platform: "qq", Scope: "s1"})
	if len(got) != 1 {
		t.Fatalf("重复绑定后解析出 %d 个, 期望 1", len(got))
	}
}

// Send 成功时返回成功回执。
func TestSendSuccess(t *testing.T) {
	r := NewRegistry()
	d := newFakeDriver("qq1", "qq", "", "")
	r.MustRegister(d, 0)

	receipt, err := r.Send(context.Background(), OutboundMessage{
		InternalMessageID: "m1",
		Scene:             "group",
		TargetID:          "g1",
	}, RouteKey{Platform: "qq"})
	if err != nil {
		t.Fatalf("发送失败: %v", err)
	}
	if !receipt.OK() {
		t.Fatalf("回执状态 = %q, 期望 sent", receipt.Status)
	}
	if receipt.ExternalMessageID != "ext-m1" {
		t.Fatalf("ExternalMessageID = %q", receipt.ExternalMessageID)
	}
	if receipt.DriverID != "qq1" {
		t.Fatalf("DriverID = %q, 期望 qq1", receipt.DriverID)
	}
	if len(d.sent) != 1 {
		t.Fatalf("驱动收到 %d 条消息, 期望 1", len(d.sent))
	}
}

// 第一个驱动失败时应该尝试下一个（这也是回退链的用途之一）。
func TestSendFallsThroughOnFailure(t *testing.T) {
	r := NewRegistry()

	// 高优先级的失败，低优先级的成功。
	bad := newFakeDriver("bad", "qq", "", "")
	bad.sendErr = errors.New("故意失败")
	good := newFakeDriver("good", "qq", "", "")
	r.MustRegister(bad, 10)
	r.MustRegister(good, 1)

	receipt, err := r.Send(context.Background(), OutboundMessage{InternalMessageID: "m1"},
		RouteKey{Platform: "qq"})
	if err != nil {
		t.Fatalf("有可用驱动时不该报错: %v", err)
	}
	if receipt.DriverID != "good" {
		t.Fatalf("回执来自 %q, 期望 good", receipt.DriverID)
	}
	if len(good.sent) != 1 {
		t.Fatalf("good 收到 %d 条, 期望 1", len(good.sent))
	}
}

// 全部驱动失败时返回最后一个回执，它带着最有价值的具体原因。
func TestSendAllFailedReturnsLastReason(t *testing.T) {
	r := NewRegistry()

	d1 := newFakeDriver("d1", "qq", "", "")
	d1.sendErr = errors.New("第一个原因")
	d2 := newFakeDriver("d2", "qq", "", "")
	d2.sendErr = errors.New("最后的原因")
	r.MustRegister(d1, 10)
	r.MustRegister(d2, 1)

	receipt, err := r.Send(context.Background(), OutboundMessage{InternalMessageID: "m1"},
		RouteKey{Platform: "qq"})
	if err == nil {
		t.Fatal("全部失败时应该返回错误")
	}
	if receipt.Status != DeliveryFailed {
		t.Fatalf("回执状态 = %q, 期望 failed", receipt.Status)
	}
	if !strings.Contains(receipt.Error, "最后的原因") {
		t.Fatalf("回执错误 = %q, 期望包含「最后的原因」", receipt.Error)
	}
}

// 没有驱动能处理该路由时，Send 也返回 ErrNoDriver。
func TestSendNoDriver(t *testing.T) {
	r := NewRegistry()
	receipt, err := r.Send(context.Background(), OutboundMessage{InternalMessageID: "m1"},
		RouteKey{Platform: "telegram"})
	if !errors.Is(err, ErrNoDriver) {
		t.Fatalf("返回 %v, 期望 ErrNoDriver", err)
	}
	if receipt.Status != DeliveryFailed {
		t.Fatalf("回执状态 = %q, 期望 failed", receipt.Status)
	}
}

// SetInboundHandler 给全部驱动注入同一个回调。
func TestSetInboundHandler(t *testing.T) {
	r := NewRegistry()
	d1 := newFakeDriver("d1", "qq", "", "")
	d2 := newFakeDriver("d2", "webui", "", "")
	r.MustRegister(d1, 0)
	r.MustRegister(d2, 0)

	var got []string
	r.SetInboundHandler(func(_ context.Context, msg InboundMessage) error {
		got = append(got, msg.ExternalMessageID)
		return nil
	})

	if d1.handler == nil || d2.handler == nil {
		t.Fatal("入站回调没有注入到全部驱动")
	}

	// 手动触发一下，确认回调真的能用。
	delivered := InboundMessage{ExternalMessageID: "e1", RouteKey: RouteKey{Platform: "qq"}}
	if err := d1.handler(context.Background(), delivered); err != nil {
		t.Fatalf("回调返回错误: %v", err)
	}
	if len(got) != 1 || got[0] != "e1" {
		t.Fatalf("回调收到 = %v, 期望 [e1]", got)
	}
}

// StopAll 按注册逆序停止；单个失败不阻止其余停止。
func TestStopAllReverseOrder(t *testing.T) {
	r := NewRegistry()
	d1 := newFakeDriver("d1", "qq", "", "")
	d2 := newFakeDriver("d2", "telegram", "", "")
	r.MustRegister(d1, 0)
	r.MustRegister(d2, 0)

	report := r.StopAll()
	if !report.OK() {
		t.Fatalf("停止失败: %v", report.Failed)
	}
	if len(report.Stopped) != 2 {
		t.Fatalf("停止了 %d 个, 期望 2", len(report.Stopped))
	}
	// 逆序：先 d2 后 d1。
	if report.Stopped[0] != "d2" || report.Stopped[1] != "d1" {
		t.Fatalf("停止顺序 = %v, 期望 [d2 d1]（逆注册序）", report.Stopped)
	}
}

// StartAll 每个驱动一个 goroutine，退出时通过 channel 通知。
func TestStartAllNotifiesExit(t *testing.T) {
	r := NewRegistry()
	good := newFakeDriver("good", "qq", "", "")
	bad := newFakeDriver("bad", "telegram", "", "")
	bad.startErr = errors.New("起不来")
	r.MustRegister(good, 0)
	r.MustRegister(bad, 0)

	ctx, cancel := context.WithCancel(context.Background())
	exits := r.StartAll(ctx)

	// 先收 bad 的退出（它立即返回错误）。
	exit1 := <-exits
	if exit1.DriverID != "bad" {
		t.Fatalf("第一个退出的是 %q, 期望 bad", exit1.DriverID)
	}
	if exit1.Err == nil {
		t.Fatal("bad 应该带错误退出")
	}

	// 取消 ctx，good 应正常退出。
	cancel()
	exit2 := <-exits
	if exit2.DriverID != "good" {
		t.Fatalf("第二个退出的是 %q, 期望 good", exit2.DriverID)
	}
}

// InboundMessage.DedupeID 的优先级：显式 DedupeKey > ExternalMessageID。
//
// 这里的空值语义很重要：两者都空表示「无法去重」，由上层按不可去重处理，
// 绝不根据消息内容去猜 —— 猜错的后果是丢掉真实消息。
func TestInboundMessageDedupeID(t *testing.T) {
	cases := []struct {
		name string
		msg  InboundMessage
		want string
	}{
		{"显式键优先", InboundMessage{DedupeKey: "k", ExternalMessageID: "e"}, "k"},
		{"回退到外部 ID", InboundMessage{ExternalMessageID: "e"}, "e"},
		{"都没有则为空", InboundMessage{}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.msg.DedupeID(); got != c.want {
				t.Fatalf("DedupeID() = %q, 期望 %q", got, c.want)
			}
		})
	}
}
