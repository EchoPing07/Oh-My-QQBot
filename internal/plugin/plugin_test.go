package plugin

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

// fakePlugin 是测试用的插件。
type fakePlugin struct {
	id      string
	name    string
	version string
	// loadErr 非空时 Load 返回这个错误。
	loadErr error
	// unloadErr 非空时 Unload 返回这个错误。
	unloadErr error
	// decls 是 Load 时要提交的组件声明。
	decls []Declaration
	// order 记录生命周期调用顺序，用于断言顺序正确。
	order *[]string
	// loadCalled / unloadCalled 记录调用次数，用于断言幂等。
	loadCalled   int
	unloadCalled int
	mu           sync.Mutex
}

func newFake(id string, order *[]string) *fakePlugin {
	return &fakePlugin{id: id, name: "测试插件 " + id, version: "1.0.0", order: order}
}

func (f *fakePlugin) ID() string      { return f.id }
func (f *fakePlugin) Name() string    { return f.name }
func (f *fakePlugin) Version() string { return f.version }

func (f *fakePlugin) Load(_ context.Context, pctx *Context) error {
	f.mu.Lock()
	f.loadCalled++
	f.mu.Unlock()
	f.record("load:" + f.id)
	if f.loadErr != nil {
		return f.loadErr
	}
	for _, d := range f.decls {
		pctx.Declare(d)
	}
	return nil
}

func (f *fakePlugin) Unload() error {
	f.mu.Lock()
	f.unloadCalled++
	f.mu.Unlock()
	f.record("unload:" + f.id)
	return f.unloadErr
}

func (f *fakePlugin) record(s string) {
	if f.order != nil {
		*f.order = append(*f.order, s)
	}
}

// newCtxFactory 返回一个给每个插件建 Context 的工厂。
func newCtxFactory() func(p Plugin) *Context {
	return func(p Plugin) *Context {
		return NewContext(ContextOptions{
			ID: p.ID(),
			Paths: Paths{
				DataDir:    "data/plugins/" + p.ID(),
				RuntimeDir: "temp/plugins/" + p.ID(),
				ConfigDir:  "config/plugins/" + p.ID(),
			},
		})
	}
}

func TestRegistryRegisterAndGet(t *testing.T) {
	r := NewRegistry()
	p := newFake("a.b", nil)
	if err := r.Register(p); err != nil {
		t.Fatalf("注册失败: %v", err)
	}
	if r.Len() != 1 {
		t.Fatalf("Len = %d, 期望 1", r.Len())
	}

	got, ok := r.Get("a.b")
	if !ok {
		t.Fatal("Get 没取到刚注册的插件")
	}
	if got.ID() != "a.b" {
		t.Fatalf("取到的插件 ID = %q", got.ID())
	}

	state, ok := r.State("a.b")
	if !ok || state != StateDiscovered {
		t.Fatalf("初始状态 = %q（ok=%v）, 期望 discovered", state, ok)
	}
}

// 重复 ID 必须报错，不能静默覆盖。
// 静默覆盖的表现是「后注册的插件悄悄替换了前一个」，极难排查。
func TestRegistryRejectsDuplicateID(t *testing.T) {
	r := NewRegistry()
	if err := r.Register(newFake("dup", nil)); err != nil {
		t.Fatalf("首次注册失败: %v", err)
	}
	err := r.Register(newFake("dup", nil))
	if !errors.Is(err, ErrDuplicatePlugin) {
		t.Fatalf("重复注册返回 %v, 期望 ErrDuplicatePlugin", err)
	}
	if r.Len() != 1 {
		t.Fatalf("重复注册后 Len = %d, 期望 1", r.Len())
	}
}

// 空 ID / 空 Name / nil 都必须被拒。
func TestRegistryRejectsInvalidPlugin(t *testing.T) {
	cases := []struct {
		name string
		p    Plugin
	}{
		{"nil 插件", nil},
		{"空 ID", &fakePlugin{id: "", name: "x"}},
		{"空 Name", &fakePlugin{id: "x", name: ""}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := NewRegistry()
			err := r.Register(c.p)
			if !errors.Is(err, ErrInvalidPlugin) {
				t.Fatalf("返回 %v, 期望 ErrInvalidPlugin", err)
			}
		})
	}
}

// 加载顺序必须是注册顺序；卸载顺序必须是注册的逆序。
// 逆序是必须的：后加载的插件可能依赖先加载的。
func TestLoadAllAndUnloadAllOrder(t *testing.T) {
	var order []string
	r := NewRegistry()
	r.MustRegister(newFake("p1", &order))
	r.MustRegister(newFake("p2", &order))
	r.MustRegister(newFake("p3", &order))

	report, err := r.LoadAll(context.Background(), newCtxFactory())
	if err != nil {
		t.Fatalf("LoadAll 失败: %v", err)
	}
	if !report.OK() {
		t.Fatalf("有插件加载失败: %v", report.Failed)
	}
	if len(report.Loaded) != 3 {
		t.Fatalf("加载了 %d 个, 期望 3", len(report.Loaded))
	}

	unloadReport := r.UnloadAll()
	if !unloadReport.OK() {
		t.Fatalf("有插件卸载失败: %v", unloadReport.Failed)
	}

	want := []string{"load:p1", "load:p2", "load:p3", "unload:p3", "unload:p2", "unload:p1"}
	if len(order) != len(want) {
		t.Fatalf("生命周期调用 = %v, 期望 %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("生命周期第 %d 步 = %q, 期望 %q（完整顺序 %v）", i, order[i], want[i], order)
		}
	}
}

// 单个插件失败不能中断其余插件加载。
// 对齐参考实现 RunnerReadyPayload：它同时上报 loaded 与 failed。
func TestLoadAllContinuesAfterFailure(t *testing.T) {
	var order []string
	bad := newFake("bad", &order)
	bad.loadErr = errors.New("故意失败")

	r := NewRegistry()
	r.MustRegister(newFake("good1", &order))
	r.MustRegister(bad)
	r.MustRegister(newFake("good2", &order))

	report, err := r.LoadAll(context.Background(), newCtxFactory())
	if err != nil {
		t.Fatalf("LoadAll 不该返回 error: %v", err)
	}
	if report.OK() {
		t.Fatal("有插件失败，OK() 应该为 false")
	}
	if len(report.Loaded) != 2 {
		t.Fatalf("成功加载 %d 个, 期望 2", len(report.Loaded))
	}
	if _, failed := report.Failed["bad"]; !failed {
		t.Fatalf("失败列表里没有 bad: %v", report.Failed)
	}
	if !strings.Contains(report.Failed["bad"], "故意失败") {
		t.Fatalf("失败原因没带原始错误: %q", report.Failed["bad"])
	}

	state, _ := r.State("bad")
	if state != StateFailed {
		t.Fatalf("失败插件状态 = %q, 期望 failed", state)
	}
	// 后面的插件仍然加载了，这是关键断言。
	state2, _ := r.State("good2")
	if state2 != StateReady {
		t.Fatalf("good2 状态 = %q, 期望 ready", state2)
	}
}

// Unload 必须幂等：宿主可能重复调用。
func TestUnloadIsIdempotent(t *testing.T) {
	var order []string
	p := newFake("p", &order)
	r := NewRegistry()
	r.MustRegister(p)

	if _, err := r.LoadAll(context.Background(), newCtxFactory()); err != nil {
		t.Fatalf("LoadAll 失败: %v", err)
	}

	first := r.UnloadAll()
	if len(first.Unloaded) != 1 {
		t.Fatalf("首次卸载了 %d 个, 期望 1", len(first.Unloaded))
	}
	second := r.UnloadAll()
	if len(second.Unloaded) != 0 {
		t.Fatalf("二次卸载了 %d 个, 期望 0（已卸载的不再调 Unload）", len(second.Unloaded))
	}
	if p.unloadCalled != 1 {
		t.Fatalf("Unload 被调用 %d 次, 期望 1", p.unloadCalled)
	}
}

// 从未加载过的插件不调 Unload。
func TestUnloadSkipsNeverLoaded(t *testing.T) {
	r := NewRegistry()
	p := newFake("p", nil)
	r.MustRegister(p)

	report := r.UnloadAll()
	if len(report.Unloaded) != 0 {
		t.Fatalf("卸载了 %d 个, 期望 0", len(report.Unloaded))
	}
	if p.unloadCalled != 0 {
		t.Fatalf("Unload 被调用 %d 次, 期望 0", p.unloadCalled)
	}
}

// 卸载失败不阻止其余插件卸载。
func TestUnloadContinuesAfterFailure(t *testing.T) {
	var order []string
	p1 := newFake("p1", &order)
	p2 := newFake("p2", &order)
	p2.unloadErr = errors.New("拆不掉")

	r := NewRegistry()
	r.MustRegister(p1)
	r.MustRegister(p2)
	if _, err := r.LoadAll(context.Background(), newCtxFactory()); err != nil {
		t.Fatalf("LoadAll 失败: %v", err)
	}

	report := r.UnloadAll()
	if report.OK() {
		t.Fatal("有插件卸载失败，OK() 应为 false")
	}
	if _, failed := report.Failed["p2"]; !failed {
		t.Fatalf("失败列表里没有 p2: %v", report.Failed)
	}
	// p1 仍然被卸载了。
	if len(report.Unloaded) != 1 || report.Unloaded[0] != "p1" {
		t.Fatalf("成功卸载 = %v, 期望 [p1]", report.Unloaded)
	}
}

// 组件声明要能被收集与按类型过滤。
func TestComponentsOfType(t *testing.T) {
	p := newFake("a.b", nil)
	p.decls = []Declaration{
		{Name: "my_tool", Type: ComponentTool, ChatScope: ScopeAll},
		{Name: "my_cmd", Type: ComponentCommand, ChatScope: ScopeGroup},
		{Name: "another_tool", Type: ComponentTool},
	}

	r := NewRegistry()
	r.MustRegister(p)
	if _, err := r.LoadAll(context.Background(), newCtxFactory()); err != nil {
		t.Fatalf("LoadAll 失败: %v", err)
	}

	tools := r.ComponentsOfType(ComponentTool)
	if len(tools) != 2 {
		t.Fatalf("工具组件 %d 个, 期望 2", len(tools))
	}
	for _, c := range tools {
		if c.PluginID != "a.b" {
			t.Fatalf("组件归属 = %q, 期望 a.b", c.PluginID)
		}
	}

	cmds := r.ComponentsOfType(ComponentCommand)
	if len(cmds) != 1 || cmds[0].Declaration.Name != "my_cmd" {
		t.Fatalf("命令组件 = %+v", cmds)
	}
	if cmds[0].Declaration.ChatScope != ScopeGroup {
		t.Fatalf("chat_scope = %q, 期望 group", cmds[0].Declaration.ChatScope)
	}

	// 没注册过的类型返回空。
	if got := r.ComponentsOfType(ComponentAdapter); len(got) != 0 {
		t.Fatalf("适配器组件 %d 个, 期望 0", len(got))
	}
}

// 未加载完成的插件，其组件不应出现在 ComponentsOfType 里。
func TestComponentsOfTypeSkipsNotReady(t *testing.T) {
	p := newFake("a.b", nil)
	p.decls = []Declaration{{Name: "t", Type: ComponentTool}}
	p.loadErr = errors.New("失败")

	r := NewRegistry()
	r.MustRegister(p)
	if _, err := r.LoadAll(context.Background(), newCtxFactory()); err != nil {
		t.Fatalf("LoadAll 失败: %v", err)
	}

	if got := r.ComponentsOfType(ComponentTool); len(got) != 0 {
		t.Fatalf("失败插件的组件泄漏了 %d 个", len(got))
	}
}

// 声明校验：缺 Name / 缺 Type / 类型未知 / chat_scope 非法 / 重名，都必须让加载失败。
// 理由是照抄参考实现在注册阶段的处理：宁可让插件加载失败，
// 也不要「加载成功但组件没生效」这种半成功状态。
func TestDeclarationValidation(t *testing.T) {
	cases := []struct {
		name  string
		decls []Declaration
		want  string
	}{
		{"缺 Name", []Declaration{{Type: ComponentTool}}, "缺少 Name"},
		{"缺 Type", []Declaration{{Name: "t"}}, "缺少 Type"},
		{"类型未知", []Declaration{{Name: "t", Type: "BOGUS"}}, "不认识"},
		{"chat_scope 非法", []Declaration{{Name: "t", Type: ComponentTool, ChatScope: "everyone"}}, "不合法"},
		{"同名重复", []Declaration{{Name: "t", Type: ComponentTool}, {Name: "t", Type: ComponentCommand}}, "重复"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newFake("a.b", nil)
			p.decls = c.decls
			r := NewRegistry()
			r.MustRegister(p)

			report, err := r.LoadAll(context.Background(), newCtxFactory())
			if err != nil {
				t.Fatalf("LoadAll 不该返回 error: %v", err)
			}
			if report.OK() {
				t.Fatal("非法声明应该让插件加载失败")
			}
			reason := report.Failed["a.b"]
			if !strings.Contains(reason, c.want) {
				t.Fatalf("失败原因 = %q, 期望包含 %q", reason, c.want)
			}
			state, _ := r.State("a.b")
			if state != StateFailed {
				t.Fatalf("状态 = %q, 期望 failed", state)
			}
		})
	}
}

// context 取消后 LoadAll 应立即停止。
func TestLoadAllStopsOnCancelledContext(t *testing.T) {
	var order []string
	r := NewRegistry()
	r.MustRegister(newFake("p1", &order))
	r.MustRegister(newFake("p2", &order))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := r.LoadAll(ctx, newCtxFactory())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("返回 %v, 期望 context.Canceled", err)
	}
	if len(order) != 0 {
		t.Fatalf("ctx 已取消，不该加载任何插件，实际 %v", order)
	}
}
