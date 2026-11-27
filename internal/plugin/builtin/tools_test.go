package builtin

import (
	"context"
	"strings"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/plugin"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/tool"
)

// stubTool 是测试用的工具实现。
type stubTool struct {
	name string
	desc string
}

func (s stubTool) Name() string           { return s.name }
func (s stubTool) Description() string    { return s.desc }
func (s stubTool) Schema() map[string]any { return map[string]any{"type": "object"} }
func (s stubTool) Execute(context.Context, tool.Invocation, tool.Runtime) (tool.Result, error) {
	return tool.Result{}, nil
}

// newCtx 构造一个用于测试的插件上下文。
func newCtx(t *testing.T, id string) *plugin.Context {
	t.Helper()
	return plugin.NewContext(plugin.ContextOptions{
		ID: id,
		Paths: plugin.Paths{
			DataDir:    t.TempDir(),
			RuntimeDir: t.TempDir(),
			ConfigDir:  t.TempDir(),
		},
	})
}

// 元信息要满足 plugin.Plugin 的约定：ID / Name / Version 都不能空。
func TestToolsetMetadata(t *testing.T) {
	p := NewToolset(ToolsetOptions{Registry: tool.NewRegistry()})

	if p.ID() != "builtin.tools" {
		t.Fatalf("ID = %q, 期望 builtin.tools", p.ID())
	}
	if p.Name() == "" {
		t.Fatal("Name 不能为空")
	}
	if p.Version() == "" {
		t.Fatal("Version 不能为空")
	}
}

// Load 要把工具真的注册进 tool.Registry，并声明成组件。
//
// 这条断言的是「插件真的执行了」——只注册插件不 Load 的坑，
// 表现就是工具表是空的、机器人完全不回话。
func TestToolsetLoadRegistersTools(t *testing.T) {
	registry := tool.NewRegistry()
	p := NewToolset(ToolsetOptions{
		Registry: registry,
		Tools: []tool.Tool{
			stubTool{name: "reply", desc: "回复"},
			stubTool{name: "wait", desc: "等待"},
		},
	})

	pctx := newCtx(t, p.ID())
	if err := p.Load(context.Background(), pctx); err != nil {
		t.Fatalf("加载失败: %v", err)
	}

	// 工具真的进了注册表。
	names := registry.Names()
	if len(names) != 2 {
		t.Fatalf("注册表里有 %d 个工具, 期望 2（%v）", len(names), names)
	}
	for _, want := range []string{"reply", "wait"} {
		if _, ok := registry.Get(want); !ok {
			t.Fatalf("注册表里没有工具 %q", want)
		}
	}

	// 组件声明也提交了。
	decls := pctx.Declarations()
	if len(decls) != 2 {
		t.Fatalf("组件声明 %d 条, 期望 2", len(decls))
	}
	for _, d := range decls {
		if d.Type != plugin.ComponentTool {
			t.Fatalf("组件 %q 类型 = %q, 期望 TOOL", d.Name, d.Type)
		}
		// chat_scope 取 all，与参考实现的内置工具一致。
		if d.ChatScope != plugin.ScopeAll {
			t.Fatalf("组件 %q chat_scope = %q, 期望 all", d.Name, d.ChatScope)
		}
		if d.Description == "" {
			t.Fatalf("组件 %q 没带描述", d.Name)
		}
	}
}

// 重复注册同一个工具要报错并让加载失败，不能静默跳过。
//
// 静默跳过的后果是「插件加载成功，但某个工具实际指向旧实现」。
func TestToolsetLoadFailsOnDuplicate(t *testing.T) {
	registry := tool.NewRegistry()
	// 预先占掉 reply 这个名字。
	if err := registry.Register(stubTool{name: "reply"}); err != nil {
		t.Fatalf("预注册失败: %v", err)
	}

	p := NewToolset(ToolsetOptions{
		Registry: registry,
		Tools:    []tool.Tool{stubTool{name: "reply"}},
	})
	pctx := newCtx(t, p.ID())

	err := p.Load(context.Background(), pctx)
	if err == nil {
		t.Fatal("重复注册应该让加载失败")
	}
	if !strings.Contains(err.Error(), "reply") {
		t.Fatalf("错误信息 %q 没提到具体工具", err.Error())
	}
}

// 宿主没给工具注册表时必须报错，不能空转成功。
func TestToolsetLoadRejectsNilRegistry(t *testing.T) {
	p := NewToolset(ToolsetOptions{})
	pctx := newCtx(t, p.ID())

	err := p.Load(context.Background(), pctx)
	if err == nil {
		t.Fatal("没有注册表时应该报错")
	}
}

// 工具列表里有 nil 要报错。
func TestToolsetLoadRejectsNilTool(t *testing.T) {
	p := NewToolset(ToolsetOptions{
		Registry: tool.NewRegistry(),
		Tools:    []tool.Tool{nil},
	})
	pctx := newCtx(t, p.ID())

	err := p.Load(context.Background(), pctx)
	if err == nil {
		t.Fatal("工具列表含 nil 时应该报错")
	}
}

// Declared 返回实际注册的工具名，空时返回空切片而不是 nil。
func TestToolsetDeclared(t *testing.T) {
	p := NewToolset(ToolsetOptions{Registry: tool.NewRegistry()})
	if got := p.Declared(); got == nil {
		t.Fatal("Declared 应该返回空切片而不是 nil")
	}

	p.tools = []tool.Tool{stubTool{name: "t1"}}
	if err := p.Load(context.Background(), newCtx(t, p.ID())); err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	got := p.Declared()
	if len(got) != 1 || got[0] != "t1" {
		t.Fatalf("Declared = %v, 期望 [t1]", got)
	}
}

// Unload 清空记录，且可重复调用。
func TestToolsetUnload(t *testing.T) {
	p := NewToolset(ToolsetOptions{
		Registry: tool.NewRegistry(),
		Tools:    []tool.Tool{stubTool{name: "t1"}},
	})
	if err := p.Load(context.Background(), newCtx(t, p.ID())); err != nil {
		t.Fatalf("加载失败: %v", err)
	}

	if err := p.Unload(); err != nil {
		t.Fatalf("卸载失败: %v", err)
	}
	if len(p.Declared()) != 0 {
		t.Fatalf("卸载后 Declared = %v, 期望空", p.Declared())
	}
	if err := p.Unload(); err != nil {
		t.Fatalf("二次卸载失败: %v", err)
	}
}

// 集成验证：插件装进 Registry 后，LoadAll 能跑通并收集到组件。
//
// 这条覆盖的正是 app.go 走的路径，防止「插件包自己测过、
// 但真实注册流程走不通」。
func TestToolsetThroughPluginRegistry(t *testing.T) {
	toolReg := tool.NewRegistry()
	p := NewToolset(ToolsetOptions{
		Registry: toolReg,
		Tools: []tool.Tool{
			stubTool{name: "reply", desc: "回复"},
			stubTool{name: "stop", desc: "结束"},
		},
	})

	reg := plugin.NewRegistry()
	reg.MustRegister(p)

	report, err := reg.LoadAll(context.Background(), func(pl plugin.Plugin) *plugin.Context {
		return newCtx(t, pl.ID())
	})
	if err != nil {
		t.Fatalf("LoadAll 失败: %v", err)
	}
	if !report.OK() {
		t.Fatalf("插件加载失败: %v", report.Failed)
	}

	comps := reg.ComponentsOfType(plugin.ComponentTool)
	if len(comps) != 2 {
		t.Fatalf("组件注册表里有 %d 个工具, 期望 2", len(comps))
	}
	for _, c := range comps {
		if c.PluginID != "builtin.tools" {
			t.Fatalf("组件归属 = %q, 期望 builtin.tools", c.PluginID)
		}
	}

	// 状态应为 ready。
	if state, _ := reg.State("builtin.tools"); state != plugin.StateReady {
		t.Fatalf("状态 = %q, 期望 ready", state)
	}

	// 卸载也要走通。
	if unload := reg.UnloadAll(); !unload.OK() {
		t.Fatalf("卸载失败: %v", unload.Failed)
	}
}
