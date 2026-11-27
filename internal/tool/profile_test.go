package tool

// query_memory 结果裁剪与 query_person_profile 工具的测试。

import (
	"context"
	"strings"
	"testing"
)

// TestMemoryResultPreviewTruncates 守「query_memory 首次返回不超过 2800 字」。
//
// 逐字对齐参考实现 builtin_tool/memory_result_preview.py:6 的
// MEMORY_RESULT_MAX_CHARS = 2800。
// 不裁剪的后果：命中 20 条长摘要会整段进上下文，几万 token 白烧在记忆上。
func TestMemoryResultPreviewTruncates(t *testing.T) {
	long := strings.Repeat("很长的记忆内容", 200) // 1400 字
	result := MemoryResult{
		Mode: "vector",
		Hits: []MemoryHit{
			{Summary: long, TimeRange: "2026-10-01"},
			{Summary: long, TimeRange: "2026-10-02"},
			{Summary: long, TimeRange: "2026-10-03"},
		},
	}
	full := FormatMemoryHits(result)
	if len([]rune(full)) <= MemoryResultMaxChars {
		t.Fatalf("测试数据不够长，full = %d 字", len([]rune(full)))
	}

	got := BuildMemoryResultPreview(result, full)
	if n := len([]rune(got)); n > MemoryResultMaxChars {
		t.Errorf("裁剪后 %d 字，超过上限 %d", n, MemoryResultMaxChars)
	}
	// 必须明确告诉模型「这里不全」，否则它会以为这就是全部。
	for _, want := range []string{"共 3 条", "已截断"} {
		if !strings.Contains(got, want) {
			t.Errorf("预览里应说明 %q：%q", want, clipRunes(got, 120))
		}
	}
	// 每条命中都要露个面 —— 只保留第一条会让其余记忆彻底消失。
	for _, marker := range []string{"2026-10-01", "2026-10-02", "2026-10-03"} {
		if !strings.Contains(got, marker) {
			t.Errorf("预览里缺少 %q（每条命中都要分配预算）", marker)
		}
	}
}

// TestMemoryResultPreviewKeepsShortContent 守「没超限时原样返回」。
//
// 画蛇添足地加「已截断」提示会让模型以为记忆不完整，从而反复重查。
func TestMemoryResultPreviewKeepsShortContent(t *testing.T) {
	result := MemoryResult{Mode: "vector", Hits: []MemoryHit{{Summary: "很短的一条"}}}
	full := FormatMemoryHits(result)
	if got := BuildMemoryResultPreview(result, full); got != full {
		t.Errorf("未超限时应原样返回，实际 %q", got)
	}
}

// TestMemoryResultPreviewRunes 守「按 rune 截断，不劈开汉字」。
func TestMemoryResultPreviewRunes(t *testing.T) {
	long := strings.Repeat("木", 5000)
	result := MemoryResult{Hits: []MemoryHit{{Summary: long}}}
	got := BuildMemoryResultPreview(result, long)
	for _, r := range got {
		if r == '\uFFFD' {
			t.Fatalf("出现了替换字符，说明按 byte 切坏了汉字")
		}
	}
	if n := len([]rune(got)); n > MemoryResultMaxChars {
		t.Errorf("裁剪后 %d 字，超过上限", n)
	}
}

// TestQueryPersonProfileRequiresOneArg 守「两个参数都空直接失败」。
//
// 逐字对齐参考实现 query_person_profile.py:99-103。
func TestQueryPersonProfileRequiresOneArg(t *testing.T) {
	rt := newFakeRuntime()
	res, err := NewQueryPersonProfileTool().Execute(
		context.Background(), invJSON("query_person_profile", `{}`), rt)
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if !res.IsError {
		t.Fatalf("两个参数都空应失败，实际 %+v", res)
	}
	if !strings.Contains(res.Content, "person_id") || !strings.Contains(res.Content, "person_name") {
		t.Errorf("错误文案应点名两个参数，实际 %q", res.Content)
	}
	if len(rt.profileCalls) != 0 {
		t.Error("校验失败时不该查库")
	}
}

// TestQueryPersonProfilePassesLimit 守 limit 的归一。
//
// 逐字对齐参考实现 query_person_profile.py:45-50 的 max(1, min(limit, 20))。
// 缺省是 8（:13 的 DEFAULT_PROFILE_LIMIT）。
func TestQueryPersonProfilePassesLimit(t *testing.T) {
	cases := []struct {
		name string
		args string
		want int
	}{
		{"缺省 8", `{"person_name":"小明"}`, PersonProfileLimitDefault},
		{"显式 5", `{"person_name":"小明","limit":5}`, 5},
		{"超上限钳到 20", `{"person_name":"小明","limit":999}`, PersonProfileLimitMax},
		{"负数归默认", `{"person_name":"小明","limit":-3}`, PersonProfileLimitDefault},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rt := newFakeRuntime()
			rt.profileFn = func(_, _ string, limit int) (PersonProfileRef, bool) {
				return PersonProfileRef{DisplayName: "小明", ProfileText: "喜欢摄影"}, true
			}
			if _, err := NewQueryPersonProfileTool().Execute(
				context.Background(), invJSON("query_person_profile", c.args), rt); err != nil {
				t.Fatalf("不应返回 error: %v", err)
			}
			if len(rt.profileCalls) != 1 {
				t.Fatalf("应查一次，实际 %d 次", len(rt.profileCalls))
			}
			if got := rt.profileCalls[0].limit; got != c.want {
				t.Errorf("limit = %d，期望 %d", got, c.want)
			}
		})
	}
}

// TestQueryPersonProfileReturnsText 守「命中时返回画像正文」。
func TestQueryPersonProfileReturnsText(t *testing.T) {
	rt := newFakeRuntime()
	rt.profileFn = func(_, _ string, _ int) (PersonProfileRef, bool) {
		return PersonProfileRef{DisplayName: "小明", ProfileText: "## 身份设定\n喜欢摄影"}, true
	}
	res, err := NewQueryPersonProfileTool().Execute(
		context.Background(), invJSON("query_person_profile", `{"person_name":"小明"}`), rt)
	if err != nil || res.IsError {
		t.Fatalf("不应失败: %v / %+v", err, res)
	}
	if !strings.Contains(res.Content, "喜欢摄影") {
		t.Errorf("应返回画像正文，实际 %q", res.Content)
	}
}

// TestQueryPersonProfileNotFound 守「查不到时明确说没找到」。
//
// 参考实现 query_person_profile.py:137-143 也走失败分支 ——
// 返回空正文会让模型以为「这个人没有值得说的」，而真相是查错了人。
func TestQueryPersonProfileNotFound(t *testing.T) {
	rt := newFakeRuntime() // profileFn 为 nil → 返回 ok=false
	res, err := NewQueryPersonProfileTool().Execute(
		context.Background(), invJSON("query_person_profile", `{"person_name":"查无此人"}`), rt)
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Content, "未找到人物画像") {
		t.Errorf("结果 = %+v，期望明确说未找到", res)
	}
}

// TestQueryPersonProfileEmptyText 守「画像正文为空时的兜底文案」。
//
// 逐字对齐参考实现 :145-152 的「未找到可用的人物画像。」。
func TestQueryPersonProfileEmptyText(t *testing.T) {
	rt := newFakeRuntime()
	rt.profileFn = func(_, _ string, _ int) (PersonProfileRef, bool) {
		return PersonProfileRef{DisplayName: "小明", ProfileText: "   "}, true
	}
	res, err := NewQueryPersonProfileTool().Execute(
		context.Background(), invJSON("query_person_profile", `{"person_name":"小明"}`), rt)
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if res.IsError {
		t.Errorf("空正文不该算执行失败，实际 %+v", res)
	}
	if res.Content != "未找到可用的人物画像。" {
		t.Errorf("结果 = %q，期望兜底文案", res.Content)
	}
}

// TestQueryPersonProfileSchema 守 schema 的三参数与描述。
func TestQueryPersonProfileSchema(t *testing.T) {
	tl := NewQueryPersonProfileTool()
	if tl.Name() != "query_person_profile" {
		t.Errorf("工具名 = %q", tl.Name())
	}
	props, ok := tl.Schema()["properties"].(map[string]any)
	if !ok {
		t.Fatal("schema 缺少 properties")
	}
	for _, key := range []string{"person_id", "person_name", "limit"} {
		if _, ok := props[key]; !ok {
			t.Errorf("schema 缺少 %s", key)
		}
	}
	// 参考实现的 required 是空的：两个参数「至少填一个」由执行层校验，
	// schema 里规定死任何一个都会让另一条路走不通。
	required, _ := tl.Schema()["required"].([]string)
	if len(required) != 0 {
		t.Errorf("required = %v，期望为空", required)
	}
	limit, _ := props["limit"].(map[string]any)
	if limit["default"] != PersonProfileLimitDefault {
		t.Errorf("limit 默认值 = %v，期望 %d", limit["default"], PersonProfileLimitDefault)
	}
}

// TestExtractProfileTraits 守「取前 8 行、去掉前导 -」。
//
// 对应参考实现 query_person_profile.py:53-64。
func TestExtractProfileTraits(t *testing.T) {
	text := "- 喜欢摄影\n- 住在杭州\n\n  第三行  \n4\n5\n6\n7\n8\n9\n不该出现"
	got := ExtractProfileTraits(text)
	if len(got) != 8 {
		t.Fatalf("条数 = %d，期望 8", len(got))
	}
	if got[0] != "喜欢摄影" {
		t.Errorf("第一条 = %q，期望去掉前导 -", got[0])
	}
	if got[2] != "第三行" {
		t.Errorf("空白应被 strip，实际 %q", got[2])
	}
	for _, g := range got {
		if g == "不该出现" {
			t.Error("超过 8 行之后的应被丢弃")
		}
	}
}
