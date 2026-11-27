package app

// 这个文件测的是「集成页的适配器卡片取的是活描述符还是注册快照」。
//
// # 为什么必须有这条测试
//
// 2026-11-26 把二进制部署到 192.168.8.4 之后，页面上显示
//
//	account_id = ""        （前端渲染成「不限账号」）
//	route_key  = "qq:*:*"
//
// 而同一台机器的日志里写着「QQ 账号已就绪 account=7246569821734997014」。
// 根因：internal/app/integration.go 当时用 adapter.Registry.List()，
// 它返回的是 Register 那一刻存下的 DriverDescriptor 快照；
// 而 QQ 驱动的真实账号是网关 READY 之后才由 Driver.Descriptor() 现读的
// （配置里 bot.account_id 往往是空串，只能等运行期回填）。
//
// 这条缺陷有个很坏的性质：**单元测试全绿、本地跑也看不出来**，
// 因为本地 config.toml 里填了账号，快照恰好等于真值。
// 只有「配置里不填账号 + 网关已 READY」这个真实组合才会暴露。
//
// 所以这里造一个 Descriptor() 会变的假驱动：注册时账号为空，
// 注册之后改成真实账号，然后断言 lister 拿到的是**改后的值**。
// 用 Registry.List() 的实现在这条测试上必然失败。

import (
	"context"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/adapter"
)

// mutableDriver 是一个 Descriptor() 返回值会变的驱动，
// 用来模拟「网关 READY 之后账号被回填」。
type mutableDriver struct {
	desc adapter.DriverDescriptor
}

func (d *mutableDriver) Descriptor() adapter.DriverDescriptor { return d.desc }
func (d *mutableDriver) Start(ctx context.Context) error      { <-ctx.Done(); return nil }
func (d *mutableDriver) Stop() error                          { return nil }
func (d *mutableDriver) OnInbound(adapter.InboundHandler)     {}
func (d *mutableDriver) Send(context.Context, adapter.OutboundMessage, adapter.RouteKey) (adapter.DeliveryReceipt, error) {
	return adapter.DeliveryReceipt{Status: adapter.DeliverySent}, nil
}

// TestIntegrationAdapterListerUsesLiveDescriptor 守住「取活描述符」这条。
//
// 断言三件事，缺一不可：
//  1. account_id 是 READY 之后回填的真实账号，不是注册时的空串；
//  2. route_key 跟着账号走（qq:<真实账号>:*），不是 qq:*:*；
//  3. 优先级仍然来自路由绑定 —— 这条不该被上面的修正波及。
func TestIntegrationAdapterListerUsesLiveDescriptor(t *testing.T) {
	drv := &mutableDriver{desc: adapter.DriverDescriptor{
		DriverID:  "qq.official",
		Kind:      adapter.KindNative,
		Platform:  "qq",
		AccountID: "", // 注册时不知道账号（配置里没填）
		Scope:     "",
	}}

	reg := adapter.NewRegistry()
	if err := reg.Register(drv, 7); err != nil {
		t.Fatalf("注册驱动失败: %v", err)
	}

	// 此刻快照里账号仍是空串。
	if got := reg.List("", "")[0].AccountID; got != "" {
		t.Fatalf("前提不成立：注册快照里的 account 应为空，实际 %q", got)
	}

	// 模拟网关 READY：驱动内部拿到真实账号。
	drv.desc.AccountID = "7246569821734997014"

	lister := integrationAdapterLister{reg: reg}
	items := lister.List()
	if len(items) != 1 {
		t.Fatalf("适配器数 = %d，期望 1", len(items))
	}
	it := items[0]

	if it.AccountID != "7246569821734997014" {
		t.Errorf("account_id = %q，期望 READY 回填的真实账号 "+
			"7246569821734997014（用注册快照会得到空串）", it.AccountID)
	}
	if it.RouteKey != "qq:7246569821734997014:*" {
		t.Errorf("route_key = %q，期望 qq:7246569821734997014:*", it.RouteKey)
	}
	if it.DedupeScope != "qq:7246569821734997014:*" {
		t.Errorf("dedupe_scope = %q，期望 qq:7246569821734997014:*", it.DedupeScope)
	}
	if it.Priority != 7 {
		t.Errorf("priority = %d，期望 7（来自路由绑定，不是描述符）", it.Priority)
	}
}

// TestIntegrationAdapterListerNilRegistry 守住「没有注册表等于什么都没有」。
//
// 集成页在 WebUI 单独启动、测试装配等路径下会拿到 nil 注册表，
// 那时必须返回空切片而不是 panic —— 页面显示「没有适配器」才是正确语义。
func TestIntegrationAdapterListerNilRegistry(t *testing.T) {
	lister := integrationAdapterLister{}
	items := lister.List()
	if len(items) != 0 {
		t.Fatalf("nil 注册表应返回空切片，实际 %d 条", len(items))
	}
}

// TestIntegrationAdapterListerFallsBackToSnapshot 守住驱动为 nil 时的退路。
//
// 注册表里可能有「描述符在、驱动实例没了」的记录（注销与重建之间）。
// 此时不能整条消失 —— 至少要显示 ID 与平台，让用户知道这个驱动存在过。
func TestIntegrationAdapterListerFallsBackToSnapshot(t *testing.T) {
	drv := &mutableDriver{desc: adapter.DriverDescriptor{
		DriverID:  "qq.official",
		Kind:      adapter.KindNative,
		Platform:  "qq",
		AccountID: "declared-account",
	}}
	reg := adapter.NewRegistry()
	if err := reg.Register(drv, 0); err != nil {
		t.Fatalf("注册驱动失败: %v", err)
	}

	// Unregister 会把驱动从注册表摘掉；这里改用直接清空 Driver 字段的方式
	// 模拟「有记录、无实例」的中间态。Registration 返回的是内部指针，
	// 生产代码不会这样写，但测试要覆盖这条防御分支。
	registration, ok := reg.Registration("qq.official")
	if !ok {
		t.Fatal("取不到注册记录")
	}
	registration.Driver = nil

	items := integrationAdapterLister{reg: reg}.List()
	if len(items) != 1 {
		t.Fatalf("驱动为 nil 时仍应列出 1 条（退回快照），实际 %d 条", len(items))
	}
	if items[0].DriverID != "qq.official" {
		t.Errorf("driver_id = %q，期望 qq.official", items[0].DriverID)
	}
	if items[0].AccountID != "declared-account" {
		t.Errorf("account_id = %q，期望退回快照里的 declared-account", items[0].AccountID)
	}
}
