package app

import (
	"context"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/plugin"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/plugin/capability"
)

// 这个文件测的是「装配顺序」。
//
// # 为什么需要这种测试
//
// 曾经真的踩过一次：能力端口里持有 Sender（来自 qqDriver），
// 而我把能力接线写在了驱动创建之前，于是 a.qqDriver 是 nil，
// 启动时直接 panic。所有单元测试全绿 —— 因为它们不走 app.init。
// 只有真实跑一次 oh-my-qqbot.exe 才暴露。
//
// AGENTS.md 第 34 条记的正是这一类：harness 与真实启动路径不一致，
// 测出来的结论就不可信。所以这里直接调 init，不再绕开装配层。

// newInitTestApp 按真实启动的方式构造 App，但不启动网络与 WebUI。
func newInitTestApp(t *testing.T) *App {
	t.Helper()

	if err := logx.Init(logx.Options{Level: logx.LevelDebug, Console: false}); err != nil {
		t.Fatalf("初始化日志失败: %v", err)
	}

	// 用一个临时目录做工作目录：init 会建数据库、读 prompts。
	t.Chdir(t.TempDir())

	// 用默认配置而不是 LoadOrCreate：后者会落盘，
	// 而这里只关心装配顺序，不需要真的写一份 config.toml。
	cfg := config.Default()
	// 关掉 WebUI：它要占端口，测试里不该起服务。
	cfg.Web.Enabled = false

	a, err := New(config.Wrap(cfg))
	if err != nil {
		t.Fatalf("构造 App 失败: %v", err)
	}
	return a
}

// 真实走一遍 init：不能 panic，且关键组件都装配好了。
//
// 这条是那个 nil pointer crash 的回归测试。
func TestInitAssemblesWithoutPanic(t *testing.T) {
	a := newInitTestApp(t)
	defer stopApp(a)

	if err := a.init(); err != nil {
		t.Fatalf("init 失败: %v", err)
	}

	// 驱动注册表非空，且 QQ 驱动在里面。
	if a.drivers == nil {
		t.Fatal("适配器注册表没有建起来")
	}
	if _, ok := a.drivers.Get("qq.official"); !ok {
		t.Fatalf("注册表里没有 QQ 驱动，实际 %v", a.drivers.IDs())
	}

	// qqDriver 必须非 nil —— 这是那次 panic 的直接原因。
	if a.qqDriver == nil {
		t.Fatal("qqDriver 为 nil")
	}
	if a.qqDriver.Adapter() == nil {
		t.Fatal("qqDriver.Adapter() 返回 nil：说明能力端口在驱动创建之前就接线了")
	}

	// 能力表已经接了三项。
	wired, total := a.capabilities.Coverage()
	if wired == 0 {
		t.Fatal("能力表一项都没接线")
	}
	if total != capability.Count() {
		t.Fatalf("能力表总数 = %d, 期望 %d", total, capability.Count())
	}

	// 插件已加载并处于 ready。
	if a.plugins == nil {
		t.Fatal("插件注册表没建起来")
	}
	state, ok := a.plugins.State("builtin.tools")
	if !ok {
		t.Fatal("内置工具插件没有注册")
	}
	if state != plugin.StateReady {
		t.Fatalf("插件状态 = %q, 期望 ready（只 Register 不 Load 会停在 discovered）", state)
	}
}

// 插件真的把工具注册进了 tool.Registry。
//
// 这条守的是「插件加载了但没干事」这个坑：
// 只 Register 不 Load 时插件状态是 discovered，工具表是空的，
// 表现是机器人完全不回话，而日志里一切正常。
func TestInitRegistersToolsThroughPlugin(t *testing.T) {
	a := newInitTestApp(t)
	defer stopApp(a)

	if err := a.init(); err != nil {
		t.Fatalf("init 失败: %v", err)
	}

	tools := a.plugins.ComponentsOfType(plugin.ComponentTool)
	if len(tools) == 0 {
		t.Fatal("插件没有声明任何工具组件")
	}

	// 声明的工具名必须真的存在。这里逐个核对一遍，
	// 而不是只看数量 —— 数量对但名字错同样是坏的。
	names := make(map[string]bool, len(tools))
	for _, c := range tools {
		if c.PluginID != "builtin.tools" {
			t.Fatalf("工具组件 %q 归属 = %q", c.Declaration.Name, c.PluginID)
		}
		if c.Declaration.ChatScope != plugin.ScopeAll {
			t.Fatalf("工具 %q 的 chat_scope = %q, 期望 all",
				c.Declaration.Name, c.Declaration.ChatScope)
		}
		names[c.Declaration.Name] = true
	}

	// reply / wait 两个是必有的：它们不受任何配置开关控制。
	for _, want := range []string{"reply", "wait"} {
		if !names[want] {
			t.Fatalf("缺少必备工具 %q，实际声明了 %v", want, names)
		}
	}

	// stop 必须**不存在**。stop 的语义已并入 wait（不填 seconds = 结束本轮），
	// 参考实现 1.4.4 起 src/maisaka/builtin_tool/ 下没有 stop.py，
	// tool.NewStopTool 也已删除。这条正向断言是为了防止有人「顺手」把
	// stop 加回来 —— 一旦加回来，模型会在 wait 与 stop 之间反复犹豫，
	// 而两者语义重合，选择哪一个都只是浪费一轮思考。
	if names["stop"] {
		t.Fatalf("不该再有 stop 工具：其语义已并入 wait（不填 seconds 即结束本轮），实际声明了 %v", names)
	}
}

// 能力端口必须真的能用，而不是「接线了但调用就 nil panic」。
//
// 这条测的是端口的实际行为：拿到的实现类型正确，且参数非法时报错
// 而不是静默返回零值。
func TestCapabilityPortsAreUsable(t *testing.T) {
	a := newInitTestApp(t)
	defer stopApp(a)

	if err := a.init(); err != nil {
		t.Fatalf("init 失败: %v", err)
	}

	// send.text 端口应该是 sendTextPort 且 sender 非 nil。
	impl, err := a.capabilities.Lookup(capability.SendText)
	if err != nil {
		t.Fatalf("查 send.text 失败: %v", err)
	}
	port, ok := impl.(sendTextPort)
	if !ok {
		t.Fatalf("send.text 的实现类型 = %T, 期望 sendTextPort", impl)
	}
	if port.sender == nil {
		t.Fatal("send.text 的 sender 为 nil")
	}

	// 参数缺失时必须报错，不能静默成功。
	// 静默成功的后果是插件以为自己发出去了、群里什么都没有。
	if _, err := port.SendText(t.Context(), "group", "", "hi"); err == nil {
		t.Fatal("target 为空时应该报错")
	}
	if _, err := port.SendText(t.Context(), "group", "g1", ""); err == nil {
		t.Fatal("text 为空时应该报错")
	}
}

// 未接线的能力必须返回 ErrNotWired，而不是 nil。
//
// 这是整个能力面设计的核心约定，用真实装配后的注册表验证一遍。
func TestUnwiredCapabilityReturnsError(t *testing.T) {
	a := newInitTestApp(t)
	defer stopApp(a)

	if err := a.init(); err != nil {
		t.Fatalf("init 失败: %v", err)
	}

	// web.search 是 1.4.8 新增的能力，我们明确不做联网搜索，必然未接线。
	if a.capabilities.Wired(capability.WebSearch) {
		t.Fatal("web.search 不该被接线（本项目不做联网搜索）")
	}
	impl, err := a.capabilities.Lookup(capability.WebSearch)
	if err == nil {
		t.Fatal("查未接线的能力应该返回错误")
	}
	if impl != nil {
		t.Fatalf("未接线时不该有实现，实际 %v", impl)
	}

	// 自检列表里应该有它。
	found := false
	for _, name := range a.capabilities.SelfCheck() {
		if name == capability.WebSearch {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("web.search 应该出现在未接线自检列表里")
	}
}

// 插件上下文按插件逐份构造，不是共享一份。
//
// 共享一份会导致「一个插件能读另一个插件的端口表」，
// 与参考实现的按插件授权模型相反。
func TestPluginContextIsPerPlugin(t *testing.T) {
	a := newInitTestApp(t)
	defer stopApp(a)

	if err := a.init(); err != nil {
		t.Fatalf("init 失败: %v", err)
	}

	ctx1 := a.newPluginContext(&fakePlugin{id: "p1"})
	ctx2 := a.newPluginContext(&fakePlugin{id: "p2"})

	if ctx1 == ctx2 {
		t.Fatal("两个插件拿到了同一个 Context")
	}
	if ctx1.ID() != "p1" || ctx2.ID() != "p2" {
		t.Fatalf("Context ID = %q / %q", ctx1.ID(), ctx2.ID())
	}
	// 端口都注入了。
	if len(ctx1.WiredPorts()) == 0 {
		t.Fatal("插件上下文没有注入任何能力端口")
	}
}

// stopApp 按真实退出流程关闭 App。
//
// 必须先 cancel 再 shutdown：shutdown 里的 wg.Wait() 等的是后台协程，
// 而它们只认 a.ctx.Done()。不 cancel 就会一直挂着 ——
// 这个坑很隐蔽（测试表现为超时而不是报错），
// 与正式运行时 Run() 的顺序一致就不会踩到。
func stopApp(a *App) {
	a.cancel()
	a.shutdown()
}

// fakePlugin 是只用于拿 ID 的假插件。
type fakePlugin struct{ id string }

func (f *fakePlugin) ID() string      { return f.id }
func (f *fakePlugin) Name() string    { return f.id }
func (f *fakePlugin) Version() string { return "1.0.0" }
func (f *fakePlugin) Load(_ context.Context, _ *plugin.Context) error {
	return nil
}
func (f *fakePlugin) Unload() error { return nil }
