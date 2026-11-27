package tool

// 工具场景过滤（Availability / ChatScope）的测试。
//
// 对应参考 `core/tooling.py:186` 的 ToolAvailabilityContext 与
// `builtin_tool/__init__.py:161-172` 的 `_is_builtin_tool_available`。
//
// 为什么这层值得专门测：过滤写错时**不会有任何报错** ——
// 要么私聊里多出三个群管理工具（模型会去试，白烧一轮），
// 要么群聊里少了禁言/踢人（用户说「踢了他」而模型说「我没有这个能力」）。

import (
	"context"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/llm"
)

// scopedTool 是可声明场景的假工具。
type scopedTool struct {
	name  string
	scope ChatScope
}

func (t *scopedTool) Name() string                  { return t.name }
func (t *scopedTool) Description() string           { return "测试工具" }
func (t *scopedTool) Schema() map[string]any        { return objectSchema(nil, nil) }
func (t *scopedTool) Execute(_ context.Context, _ Invocation, _ Runtime) (Result, error) {
	return TextResult("ok"), nil
}
func (t *scopedTool) ChatScope() ChatScope { return t.scope }

// plainTool 是不实现 Scoped 的工具，应视为 ScopeAll。
type plainTool struct{ name string }

func (t *plainTool) Name() string                  { return t.name }
func (t *plainTool) Description() string           { return "普通工具" }
func (t *plainTool) Schema() map[string]any        { return objectSchema(nil, nil) }
func (t *plainTool) Execute(_ context.Context, _ Invocation, _ Runtime) (Result, error) {
	return TextResult("ok"), nil
}

// TestAvailabilityAllows 逐档验证 Allows。
func TestAvailabilityAllows(t *testing.T) {
	group := Availability{IsGroup: true}
	private := Availability{IsGroup: false}

	cases := []struct {
		name  string
		av    Availability
		scope ChatScope
		want  bool
	}{
		{"群聊看 ScopeAll", group, ScopeAll, true},
		{"群聊看 ScopeGroup", group, ScopeGroup, true},
		{"群聊看 ScopePrivate", group, ScopePrivate, false},
		{"私聊看 ScopeAll", private, ScopeAll, true},
		{"私聊看 ScopeGroup", private, ScopeGroup, false},
		{"私聊看 ScopePrivate", private, ScopePrivate, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.av.Allows(tc.scope); got != tc.want {
				t.Errorf("Allows(%q) = %v，期望 %v", tc.scope, got, tc.want)
			}
		})
	}
}

// TestScopeOfDefaultsToAll 守「没实现 Scoped 的工具按 ScopeAll」。
//
// 这是绝大多数工具的形态 —— 让它们都实现一个返回常量的方法纯属噪声。
func TestScopeOfDefaultsToAll(t *testing.T) {
	if got := ScopeOf(&plainTool{name: "x"}); got != ScopeAll {
		t.Errorf("未声明场景的工具 = %q，期望 all", got)
	}
	// 显式声明空串也按 all 处理。
	if got := ScopeOf(&scopedTool{name: "y", scope: ""}); got != ScopeAll {
		t.Errorf("空场景 = %q，期望 all", got)
	}
}

// TestDefinitionsForFiltersByScope 守「按场景过滤定义」。
func TestDefinitionsForFiltersByScope(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(&plainTool{name: "reply"})
	r.MustRegister(&scopedTool{name: "set_mute", scope: ScopeGroup})
	r.MustRegister(&scopedTool{name: "private_only", scope: ScopePrivate})

	// 群聊：reply + set_mute。
	group := namesOf(r.DefinitionsFor(Availability{IsGroup: true}))
	if len(group) != 2 || !contains(group, "reply") || !contains(group, "set_mute") {
		t.Errorf("群聊工具 = %v，期望 [reply set_mute]", group)
	}

	// 私聊：reply + private_only（没有 set_mute）。
	private := namesOf(r.DefinitionsFor(Availability{IsGroup: false}))
	if len(private) != 2 || !contains(private, "reply") || !contains(private, "private_only") {
		t.Errorf("私聊工具 = %v，期望 [reply private_only]", private)
	}
	if contains(private, "set_mute") {
		t.Error("私聊里不该出现 set_mute（模型会去试，白烧一轮）")
	}
}

// TestDefinitionsForKeepsOrder 守「过滤不改变注册顺序」。
//
// 顺序影响模型的选择倾向（先看到的更容易被选），
// 过滤时重排会让「同一批工具在不同场景下的偏好不一致」。
func TestDefinitionsForKeepsOrder(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(&plainTool{name: "a"})
	r.MustRegister(&scopedTool{name: "b", scope: ScopePrivate})
	r.MustRegister(&plainTool{name: "c"})

	got := namesOf(r.DefinitionsFor(Availability{IsGroup: false}))
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Errorf("顺序 = %v，期望 [a b c]", got)
	}
}

// TestAdminToolsAreGroupScoped 守「群管理三工具都声明了 ScopeGroup」。
//
// 这条防的是「新增群管理工具忘了声明场景」—— 忘了的话它会
// 出现在私聊请求里，而模型被问「你能踢人吗」时会真的去调。
func TestAdminToolsAreGroupScoped(t *testing.T) {
	for _, tool := range []Tool{
		NewSetMuteTool(AdminOptions{}),
		NewKickMemberTool(AdminOptions{}),
		NewRecallMessageTool(AdminOptions{}),
	} {
		if got := ScopeOf(tool); got != ScopeGroup {
			t.Errorf("%s 的场景 = %q，期望 group", tool.Name(), got)
		}
	}
}

// TestDefinitionsStillReturnsAll 守「旧接口 Definitions 不过滤」。
//
// 它仍有用途：WebUI 集成页要展示「注册了哪些工具」，
// 那里要的是全量而不是某一轮请求的视图。
func TestDefinitionsStillReturnsAll(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(&plainTool{name: "a"})
	r.MustRegister(&scopedTool{name: "b", scope: ScopeGroup})

	if got := len(r.Definitions()); got != 2 {
		t.Errorf("Definitions 返回 %d 个，期望 2（不按场景过滤）", got)
	}
}

// ============ 辅助 ============

// namesOf 提取定义里的工具名。
func namesOf(defs []llm.ToolDefinition) []string {
	out := make([]string, 0, len(defs))
	for _, d := range defs {
		out = append(out, d.Function.Name)
	}
	return out
}

// contains 判断切片里有没有某个值。
func contains(items []string, want string) bool {
	for _, it := range items {
		if it == want {
			return true
		}
	}
	return false
}