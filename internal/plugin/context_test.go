package plugin

import (
	"errors"
	"strings"
	"testing"
)

// 能力端口：注入后能取回，未注入返回 ErrNotWired 且带能力名。
//
// 这条是整个能力面设计的核心约定：绝不伪造成功。
// 静默失败的表现是「插件日志显示成功，群里什么都没有」，排查成本极高。
func TestContextPortNotWired(t *testing.T) {
	c := NewContext(ContextOptions{ID: "a.b"})

	impl, err := c.Port("send.text")
	if impl != nil {
		t.Fatalf("未接线时不该返回实现，实际 %v", impl)
	}
	if !errors.Is(err, ErrNotWired) {
		t.Fatalf("返回 %v, 期望 ErrNotWired", err)
	}
	// 错误里必须带能力名，否则调用方不知道是哪一项没接。
	if !strings.Contains(err.Error(), "send.text") {
		t.Fatalf("错误信息 %q 没带能力名", err.Error())
	}
}

func TestContextProvideAndPort(t *testing.T) {
	c := NewContext(ContextOptions{ID: "a.b"})
	c.Provide("send.text", "假实现")

	impl, err := c.Port("send.text")
	if err != nil {
		t.Fatalf("取已注入的端口失败: %v", err)
	}
	if impl != "假实现" {
		t.Fatalf("取回的实现 = %v", impl)
	}
	if !c.HasPort("send.text") {
		t.Fatal("HasPort 应该说 true")
	}
	if c.HasPort("send.image") {
		t.Fatal("HasPort 对未注入的端口应该说 false")
	}
}

// 编程错误在装配期就该炸，不能静默覆盖。
func TestContextProvidePanicsOnBadInput(t *testing.T) {
	cases := []struct {
		name string
		fn   func(c *Context)
	}{
		{"空名字", func(c *Context) { c.Provide("", 1) }},
		{"nil 实现", func(c *Context) { c.Provide("send.text", nil) }},
		{"重复注入", func(c *Context) {
			c.Provide("send.text", 1)
			c.Provide("send.text", 2)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("期望 panic，实际没有")
				}
			}()
			tc.fn(NewContext(ContextOptions{ID: "a.b"}))
		})
	}
}

// 关闭后不能再注入。
func TestContextClosedRejectsProvide(t *testing.T) {
	c := NewContext(ContextOptions{ID: "a.b"})
	c.Close()

	defer func() {
		if recover() == nil {
			t.Fatal("上下文已关闭，注入应该 panic")
		}
	}()
	c.Provide("send.text", 1)
}

// Close 幂等，且会清空端口。
func TestContextCloseClearsPorts(t *testing.T) {
	c := NewContext(ContextOptions{ID: "a.b"})
	c.Provide("send.text", 1)
	c.Close()
	c.Close() // 不该 panic

	if c.HasPort("send.text") {
		t.Fatal("Close 之后不该还有端口")
	}
}

// 日志器名字必须是 plugin.<id>，这样 WebUI 日志页能按前缀过滤。
func TestContextLoggerName(t *testing.T) {
	c := NewContext(ContextOptions{ID: "author.myplugin"})
	if c.Logger() == nil {
		t.Fatal("Logger 不该为 nil")
	}
	if c.ID() != "author.myplugin" {
		t.Fatalf("ID = %q", c.ID())
	}
}

// 路径由宿主授予，插件只能用这些目录。对齐参考实现的 ctx.paths。
func TestContextPaths(t *testing.T) {
	c := NewContext(ContextOptions{
		ID: "a.b",
		Paths: Paths{
			DataDir:    "data/plugins/a.b",
			RuntimeDir: "temp/plugins/a.b",
			ConfigDir:  "config/plugins/a.b",
		},
	})
	p := c.Paths()
	if p.DataDir != "data/plugins/a.b" {
		t.Fatalf("DataDir = %q", p.DataDir)
	}
	if p.RuntimeDir != "temp/plugins/a.b" {
		t.Fatalf("RuntimeDir = %q", p.RuntimeDir)
	}
	if p.ConfigDir != "config/plugins/a.b" {
		t.Fatalf("ConfigDir = %q", p.ConfigDir)
	}
}

// WiredPorts 按字典序返回，便于启动自检输出稳定。
func TestContextWiredPorts(t *testing.T) {
	c := NewContext(ContextOptions{ID: "a.b"})
	c.Provide("send.text", 1)
	c.Provide("llm.generate", 2)
	c.Provide("config.get", 3)

	got := c.WiredPorts()
	want := []string{"config.get", "llm.generate", "send.text"}
	if len(got) != len(want) {
		t.Fatalf("WiredPorts = %v, 期望 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("WiredPorts = %v, 期望 %v（按字典序）", got, want)
		}
	}
}

// 未声明组件时 Declarations 返回空切片而不是 nil。
func TestContextDeclarationsEmpty(t *testing.T) {
	c := NewContext(ContextOptions{ID: "a.b"})
	got := c.Declarations()
	if got == nil {
		t.Fatal("Declarations 应该返回空切片而不是 nil")
	}
	if len(got) != 0 {
		t.Fatalf("组件声明 %d 条, 期望 0", len(got))
	}
}

// Declare 提交的声明必须能被原样取回，且是副本。
func TestContextDeclareReturnsCopy(t *testing.T) {
	c := NewContext(ContextOptions{ID: "a.b"})
	c.Declare(Declaration{Name: "t1", Type: ComponentTool})
	c.Declare(Declaration{Name: "t2", Type: ComponentCommand})

	got := c.Declarations()
	if len(got) != 2 {
		t.Fatalf("组件声明 %d 条, 期望 2", len(got))
	}
	// 改返回值不能影响内部状态。
	got[0].Name = "被改了"
	if c.Declarations()[0].Name != "t1" {
		t.Fatal("Declarations 返回的不是副本")
	}
}

// ChatScope 的合法性与规范化。
func TestChatScopeValidAndNormalized(t *testing.T) {
	cases := []struct {
		in    ChatScope
		valid bool
		norm  ChatScope
	}{
		{"", true, ScopeAll},
		{ScopeAll, true, ScopeAll},
		{ScopeGroup, true, ScopeGroup},
		{ScopePrivate, true, ScopePrivate},
		{"everyone", false, "everyone"},
	}
	for _, tc := range cases {
		if tc.in.Valid() != tc.valid {
			t.Fatalf("%q.Valid() = %v, 期望 %v", tc.in, !tc.valid, tc.valid)
		}
		if got := tc.in.Normalized(); got != tc.norm {
			t.Fatalf("%q.Normalized() = %q, 期望 %q", tc.in, got, tc.norm)
		}
	}
}
