package capability

import (
	"errors"
	"sort"
	"strings"
	"testing"
)

// 权威清单必须恰好 104 项。
//
// 这个数字是从 refs/MaiBot v1.4.8 抓出来的：
//
//	registry.py 的 81 项字面量 _register
//	  + 3 项直接 register_capability（webui.claim_upload / internal_chat.*）
//	  + 20 项 for 循环批量注册（personality 3 / desktop_pet 12 / files 5）
//
// 参考实现升级后这个数字会变，改的时候要同步改这里 —— 断言就是提醒器。
//
// 第一次统计时只数字面量得出 84，漏掉 4 个循环。这条测试就是为了
// 防止那种漏法再发生。
func TestAuthoritativeCount(t *testing.T) {
	if got := Count(); got != 104 {
		t.Fatalf("权威清单 %d 项, 期望 104（对齐 refs/MaiBot v1.4.8）", got)
	}
}

// 循环批量注册的 20 项必须逐项在清单里。
//
// 单独一条测试是因为这 20 项最容易被漏掉：它们不出现在任何
// `_register("...")` 字面量里，只 grep 字面量永远看不到。
func TestLoopRegisteredCapabilities(t *testing.T) {
	groups := map[string][]Name{
		// for action in ("list", "get_current", "switch")
		"personality": {"personality.list", "personality.get_current", "personality.switch"},
		// for action in ("status","show","hide","say","set_thinking","refresh_buttons")
		"desktop_pet.control": {
			"desktop_pet.status", "desktop_pet.show", "desktop_pet.hide",
			"desktop_pet.say", "desktop_pet.set_thinking", "desktop_pet.refresh_buttons",
		},
		// for action in desktop_pet.ANIMATION_ACTIONS
		"desktop_pet.animation": {
			"desktop_pet.get_skin", "desktop_pet.list_animations",
			"desktop_pet.play_animation", "desktop_pet.play_event",
			"desktop_pet.stop_animation", "desktop_pet.animation_status",
		},
		// for name in ("files.list","files.read_text","files.download","files.upload","files.send")
		"files": {"files.list", "files.read_text", "files.download", "files.upload", "files.send"},
	}

	total := 0
	for group, names := range groups {
		for _, n := range names {
			if !Known(n) {
				t.Fatalf("循环注册的能力 %q（%s 组）不在清单里", n, group)
			}
		}
		total += len(names)
	}
	if total != 20 {
		t.Fatalf("循环注册合计 %d 项, 期望 20", total)
	}
}

// 清单里不能有重名。
func TestNoDuplicateNames(t *testing.T) {
	seen := make(map[Name]bool, len(all))
	for _, n := range all {
		if n == "" {
			t.Fatal("清单里有空能力名")
		}
		if seen[n] {
			t.Fatalf("能力名 %q 重复", n)
		}
		seen[n] = true
	}
}

// 逐组核对数量。分组数量错了说明漏抄或抄错。
func TestGroupCounts(t *testing.T) {
	want := map[string]int{
		"send":          7,
		"llm":           5,
		"config":        3,
		"database":      5,
		"chat":          7,
		"message":       6,
		"maisaka":       4,
		"person":        3,
		"emoji":         8,
		"frequency":     3,
		"tool":          1,
		"api":           4,
		"component":     10,
		"knowledge":     1,
		"market":        3,
		"statistics":    7,
		"render":        1,
		"runtime":       1,
		"web":           2,
		"internal_chat": 2,
		"personality":   3,
		"desktop_pet":   12,
		"files":         5,
		"webui":         1,
	}

	got := make(map[string]int)
	for _, n := range all {
		got[n.Group()]++
	}

	if len(got) != len(want) {
		t.Fatalf("分组数 %d, 期望 %d（实际分组 %v）", len(got), len(want), sortedKeys(got))
	}
	for g, w := range want {
		if got[g] != w {
			t.Fatalf("分组 %q 有 %d 项, 期望 %d", g, got[g], w)
		}
	}

	// 总数校验：各分组之和必须等于总数，防止 want 表本身写错。
	sum := 0
	for _, v := range want {
		sum += v
	}
	if sum != Count() {
		t.Fatalf("分组数量之和 %d, 与总数 %d 不符（want 表自己写错了）", sum, Count())
	}
}

// 1.4.8 相对 1.3.12 的增删必须体现在清单里。
//
// 这四条是升级 refs 时专门同步的，用测试守住，
// 防止后来人按 1.3.12 的记忆又把它删掉/漏掉。
func TestVersion148Changes(t *testing.T) {
	added := []Name{MaisakaReplyGenerate, RuntimeSetStatusBadges, WebSearch, WebFetch}
	for _, n := range added {
		if !Known(n) {
			t.Fatalf("1.4.8 新增的能力 %q 不在清单里", n)
		}
	}

	// component.update_plugin_config 在 1.4.8 被删除，不该出现在清单里。
	if Known("component.update_plugin_config") {
		t.Fatal("component.update_plugin_config 在 1.4.8 已删除，不该在清单里")
	}
}

// 清单里的每一项都能被 Known 认出来。
func TestKnownCoversAll(t *testing.T) {
	for _, n := range all {
		if !Known(n) {
			t.Fatalf("%q 在清单里但 Known 说不知道", n)
		}
	}
	if Known("bogus.capability") {
		t.Fatal("Known 对不存在的能力应该返回 false")
	}
	if Known("") {
		t.Fatal("Known 对空能力名应该返回 false")
	}
}

// All 返回副本，改它不影响内部状态。
func TestAllReturnsCopy(t *testing.T) {
	a := All()
	if len(a) != Count() {
		t.Fatalf("All() 返回 %d 项, 期望 %d", len(a), Count())
	}
	a[0] = "被改了"
	if All()[0] == "被改了" {
		t.Fatal("All() 返回的不是副本")
	}
}

// 注册表：注册后能查到，未注册返回 ErrNotWired 且带能力名。
//
// 「不伪造成功」这条约定的核心断言。
func TestRegistryLookupNotWired(t *testing.T) {
	r := NewRegistry()

	impl, err := r.Lookup(SendText)
	if impl != nil {
		t.Fatalf("未接线时不该有实现，实际 %v", impl)
	}
	if !errors.Is(err, ErrNotWired) {
		t.Fatalf("返回 %v, 期望 ErrNotWired", err)
	}
	if !strings.Contains(err.Error(), string(SendText)) {
		t.Fatalf("错误信息 %q 没带能力名", err.Error())
	}
	if r.Wired(SendText) {
		t.Fatal("未注册时 Wired 应为 false")
	}
}

func TestRegistryRegisterAndLookup(t *testing.T) {
	r := NewRegistry()
	sentinel := struct{ Mark string }{Mark: "真实现"}

	if err := r.Register(SendText, sentinel); err != nil {
		t.Fatalf("注册失败: %v", err)
	}
	if !r.Wired(SendText) {
		t.Fatal("注册后 Wired 应为 true")
	}

	impl, err := r.Lookup(SendText)
	if err != nil {
		t.Fatalf("查找失败: %v", err)
	}
	got, ok := impl.(struct{ Mark string })
	if !ok || got.Mark != "真实现" {
		t.Fatalf("取回的实现 = %v", impl)
	}
}

// 能力名必须在权威清单里：随便起名字的能力没人会调用，等于死配置。
func TestRegistryRejectsUnknownCapability(t *testing.T) {
	r := NewRegistry()
	err := r.Register(Name("bogus.capability"), 1)
	if err == nil {
		t.Fatal("注册未在清单里的能力应该报错")
	}
	if !strings.Contains(err.Error(), "权威清单") {
		t.Fatalf("错误信息 = %q, 期望提示不在权威清单里", err.Error())
	}
}

func TestRegistryRejectsBadInput(t *testing.T) {
	r := NewRegistry()

	if err := r.Register("", 1); err == nil {
		t.Fatal("空能力名应该报错")
	}
	if err := r.Register(SendText, nil); err == nil {
		t.Fatal("nil 实现应该报错")
	}

	r.MustRegister(SendText, 1)
	if err := r.Register(SendText, 2); err == nil {
		t.Fatal("重复注册应该报错")
	}
}

// WiredNames 按字典序，便于自检输出稳定。
func TestRegistryWiredNamesSorted(t *testing.T) {
	r := NewRegistry()
	r.MustRegister(SendText, 1)
	r.MustRegister(ConfigGet, 2)
	r.MustRegister(LLMGenerate, 3)

	got := r.WiredNames()
	if len(got) != 3 {
		t.Fatalf("WiredNames = %v", got)
	}
	if !sort.SliceIsSorted(got, func(i, j int) bool { return got[i] < got[j] }) {
		t.Fatalf("WiredNames 没按字典序: %v", got)
	}
}

// SelfCheck 列出未接线的能力，按清单顺序。
//
// 返回非空不是错误：我们的构建本来就只实现一部分能力。
func TestSelfCheck(t *testing.T) {
	r := NewRegistry()

	unwired := r.SelfCheck()
	if len(unwired) != Count() {
		t.Fatalf("空注册表 SelfCheck 返回 %d 项, 期望 %d", len(unwired), Count())
	}

	r.MustRegister(SendText, 1)
	r.MustRegister(SendImage, 2)

	unwired = r.SelfCheck()
	if len(unwired) != Count()-2 {
		t.Fatalf("接线两项后 SelfCheck 返回 %d 项, 期望 %d", len(unwired), Count()-2)
	}
	for _, n := range unwired {
		if n == SendText || n == SendImage {
			t.Fatalf("已接线的 %q 出现在未接线列表里", n)
		}
	}

	wired, total := r.Coverage()
	if wired != 2 || total != Count() {
		t.Fatalf("Coverage = (%d, %d), 期望 (2, %d)", wired, total, Count())
	}
}

// 全部接线后 SelfCheck 应为空。
func TestSelfCheckAllWired(t *testing.T) {
	r := NewRegistry()
	for _, n := range all {
		r.MustRegister(n, 1)
	}
	if got := r.SelfCheck(); len(got) != 0 {
		t.Fatalf("全部接线后 SelfCheck 应为空，实际 %d 项未接线: %v", len(got), got)
	}
}

// Group 取点号前那段。
func TestNameGroup(t *testing.T) {
	cases := map[Name]string{
		SendText:              "send",
		StatisticsLocalModels: "statistics",
		RenderHTML2PNG:        "render",
		InternalChatIdentity:  "internal_chat",
		WebUIClaimUpload:      "webui",
		"":                    "",
		Name("noseparator"):   "noseparator",
	}
	for n, want := range cases {
		if got := n.Group(); got != want {
			t.Fatalf("%q.Group() = %q, 期望 %q", n, got, want)
		}
	}
}

// UnwiredError 带能力名。
func TestUnwiredError(t *testing.T) {
	err := UnwiredError(WebSearch)
	if !errors.Is(err, ErrNotWired) {
		t.Fatalf("返回 %v, 期望 ErrNotWired", err)
	}
	if !strings.Contains(err.Error(), "web.search") {
		t.Fatalf("错误信息 %q 没带能力名", err.Error())
	}
}

func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
