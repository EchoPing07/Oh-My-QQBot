package tool

// 工具结果暂存与回查的测试。
//
// 对应参考 `src/maisaka/tool_result_store.py` + `builtin_tool/read_tool_result.py`。
//
// 重点守四件「错了不报错」的事：
//  1. 编号按会话独立递增 —— 全局编号会让模型看到别的会话的编号却读不到；
//  2. 每会话 20 条上限 + LRU —— 不设上限就是内存泄漏；
//  3. 超长原文按 rune 截断 —— 按 byte 切会把中文劈成乱码（第 21 条）；
//  4. 两种读法（offset / keyword）的表头与尾注逐字对齐参考 ——
//     这两句话是模型判断「还有没有下一段」的唯一依据。

import (
	"context"
	"strings"
	"testing"
)

// TestToolResultStoreSaveAndGet 守最基本的存取。
func TestToolResultStoreSaveAndGet(t *testing.T) {
	s := NewToolResultStore()
	id := s.Save("sess-1", "query_memory", "原始内容")
	if id != "r1" {
		t.Errorf("首个编号 = %q，期望 r1", id)
	}

	got, ok := s.Get("sess-1", id)
	if !ok {
		t.Fatal("取不到刚存的结果")
	}
	if got.Content != "原始内容" || got.ToolName != "query_memory" {
		t.Errorf("内容或工具名不对: %+v", got)
	}

	// 第二个编号递增。
	if id2 := s.Save("sess-1", "query_memory", "第二条"); id2 != "r2" {
		t.Errorf("第二个编号 = %q，期望 r2", id2)
	}
}

// TestToolResultStorePerSession 守「编号按会话独立」。
//
// 参考 tool_result_store.py:47-58 的 `_next_index_by_session`。
// 全局编号的问题：模型在 A 会话看到 r5，到 B 会话也看到 r5，
// 但两边内容不同 —— 它会以为自己读的是同一份。
func TestToolResultStorePerSession(t *testing.T) {
	s := NewToolResultStore()
	if id := s.Save("sess-A", "t", "A的内容"); id != "r1" {
		t.Errorf("A 的首个编号 = %q，期望 r1", id)
	}
	if id := s.Save("sess-B", "t", "B的内容"); id != "r1" {
		t.Errorf("B 的首个编号 = %q（应各自从 r1 开始）", id)
	}

	// 跨会话读不到：这是隔离的核心。
	if _, ok := s.Get("sess-B", "r1"); !ok {
		t.Fatal("B 自己的 r1 应该能读到")
	}
	got, _ := s.Get("sess-B", "r1")
	if got.Content != "B的内容" {
		t.Errorf("B 读到的是 A 的内容：%q（会话隔离失效）", got.Content)
	}
}

// TestToolResultStoreLRU 守「超出 20 条丢最早的」。
func TestToolResultStoreLRU(t *testing.T) {
	s := NewToolResultStore()
	for i := 0; i < maxStoredResultsPerSession+5; i++ {
		s.Save("s", "t", "内容")
	}
	if n := s.Count("s"); n != maxStoredResultsPerSession {
		t.Errorf("暂存条数 = %d，期望 %d（上限）", n, maxStoredResultsPerSession)
	}
	// 最早那几条必须已被淘汰。
	if _, ok := s.Get("s", "r1"); ok {
		t.Error("r1 应已被 LRU 淘汰")
	}
	// 最新的那条还在。
	last := "r" + itoa(maxStoredResultsPerSession+5)
	if _, ok := s.Get("s", last); !ok {
		t.Errorf("%s 应该在（刚存的）", last)
	}
}

// TestToolResultStoreClipsByRune 守「超长原文按 rune 截断」。
//
// 按 byte 切会把汉字劈成非法 UTF-8，回执里显示成乱码，
// 而且这段内容要发给模型（第 21 条）。
func TestToolResultStoreClipsByRune(t *testing.T) {
	s := NewToolResultStore()
	huge := strings.Repeat("字", maxStoredContentChars+100)
	s.Save("s", "t", huge)
	got, _ := s.Get("s", "r1")
	n := len([]rune(got.Content))
	if n != maxStoredContentChars {
		t.Errorf("截断后 rune 数 = %d，期望 %d", n, maxStoredContentChars)
	}
	// 不能有替换字符（说明切在 UTF-8 中间）。
	if strings.ContainsRune(got.Content, '\uFFFD') {
		t.Error("截断产生了非法 UTF-8")
	}
}

// TestToolResultStoreEmptyInputs 守空输入不写进一个共享的 "" 桶。
func TestToolResultStoreEmptyInputs(t *testing.T) {
	s := NewToolResultStore()
	if id := s.Save("", "t", "内容"); id != "" {
		t.Errorf("空会话 ID 应返回空编号，实际 %q", id)
	}
	if id := s.Save("s", "t", ""); id != "" {
		t.Errorf("空内容应返回空编号，实际 %q", id)
	}
	if _, ok := s.Get("", "r1"); ok {
		t.Error("空会话 ID 不该取到任何东西")
	}
}

// TestReadToolResultByOffset 守 offset 读法与表头/尾注文案。
//
// 表头与尾注逐字对齐参考 `_read_by_offset`：
// 它们是模型判断「还有没有下一段」的唯一依据。
func TestReadToolResultByOffset(t *testing.T) {
	s := NewToolResultStore()
	content := strings.Repeat("a", 5000)
	id := s.Save("s", "query_memory", content)

	tool := NewReadToolResultTool(s)
	rt := &fakeRuntime{sessionID: "s"}
	// fakeRuntime 的 SessionID 需要返回 "s" —— 见下面的 fakeScheduleRuntime 模式；
	// 这里直接用带会话 ID 的版本。

	out := execRead(t, tool, rt, `{"result_id":"`+id+`"}`)
	if !strings.Contains(out, "共 5000 字") {
		t.Errorf("表头应报总字数：%q", headOf(out, 120))
	}
	if !strings.Contains(out, "本段 0–2000") {
		t.Errorf("表头应报本段范围：%q", headOf(out, 120))
	}
	if !strings.Contains(out, "后面还有 3000 字") {
		t.Errorf("尾注应报剩余字数：%q", tailOf(out, 120))
	}
	if !strings.Contains(out, "offset=2000") {
		t.Errorf("尾注应给出下一段 offset：%q", tailOf(out, 120))
	}

	// 读到最后一段时尾注变成「已到原文末尾」。
	out = execRead(t, tool, rt, `{"result_id":"`+id+`","offset":4000}`)
	if !strings.Contains(out, "已到原文末尾") {
		t.Errorf("末尾应提示已读完：%q", tailOf(out, 120))
	}
}

// TestReadToolResultOffsetBeyondEnd 守「offset 超出末尾」的提示。
func TestReadToolResultOffsetBeyondEnd(t *testing.T) {
	s := NewToolResultStore()
	id := s.Save("s", "t", "短内容")
	out := execRead(t, NewReadToolResultTool(s), &fakeRuntime{sessionID: "s"}, `{"result_id":"`+id+`","offset":9999}`)
	if !strings.Contains(out, "offset 已超出原文末尾") {
		t.Errorf("应提示已超出末尾：%q", out)
	}
}

// TestReadToolResultByKeyword 守 keyword 读法。
func TestReadToolResultByKeyword(t *testing.T) {
	s := NewToolResultStore()
	content := strings.Repeat("前", 300) + "关键词在这里" + strings.Repeat("后", 300)
	id := s.Save("s", "query_memory", content)

	out := execRead(t, NewReadToolResultTool(s), &fakeRuntime{sessionID: "s"}, `{"result_id":"`+id+`","keyword":"关键词"}`)
	if !strings.Contains(out, "命中 1 处") {
		t.Errorf("应报命中数：%q", headOf(out, 120))
	}
	if !strings.Contains(out, "--- 位置") {
		t.Errorf("应给出片段位置：%q", out)
	}
	if !strings.Contains(out, "关键词在这里") {
		t.Errorf("片段应包含命中内容")
	}
}

// TestReadToolResultKeywordMiss 守「关键词不存在」的提示。
//
// 提示里必须给出下一步（换词 / 用 offset）—— 只说「没找到」
// 会让模型反复试同一个词或干脆放弃。
func TestReadToolResultKeywordMiss(t *testing.T) {
	s := NewToolResultStore()
	id := s.Save("s", "t", "内容里没有那个词")
	out := execRead(t, NewReadToolResultTool(s), &fakeRuntime{sessionID: "s"}, `{"result_id":"`+id+`","keyword":"不存在的词"}`)
	if !strings.Contains(out, "原文中没有这个关键词") {
		t.Errorf("应提示没找到：%q", out)
	}
	if !strings.Contains(out, "offset") {
		t.Errorf("应给出下一步（用 offset 顺序读）：%q", out)
	}
}

// TestReadToolResultKeywordCaseInsensitive 守「关键词匹配不区分大小写」。
func TestReadToolResultKeywordCaseInsensitive(t *testing.T) {
	s := NewToolResultStore()
	id := s.Save("s", "t", "There is a Needle here")
	out := execRead(t, NewReadToolResultTool(s), &fakeRuntime{sessionID: "s"}, `{"result_id":"`+id+`","keyword":"needle"}`)
	if !strings.Contains(out, "命中 1 处") {
		t.Errorf("大小写不敏感匹配失败：%q", headOf(out, 120))
	}
}

// TestReadToolResultMissingID 守「result_id 必填」。
func TestReadToolResultMissingID(t *testing.T) {
	out := execRead(t, NewReadToolResultTool(NewToolResultStore()), &fakeRuntime{sessionID: "s"}, `{}`)
	if !strings.Contains(out, "需要提供 result_id") {
		t.Errorf("缺 result_id 应明确提示：%q", out)
	}
}

// TestReadToolResultExpired 守「编号过期」的提示。
//
// 提示里必须让模型「重新调用原来的工具」—— 不说这句，
// 它会反复换编号试，或者干脆编一个答案。
func TestReadToolResultExpired(t *testing.T) {
	out := execRead(t, NewReadToolResultTool(NewToolResultStore()), &fakeRuntime{sessionID: "s"}, `{"result_id":"r99"}`)
	if !strings.Contains(out, "可能已经过期") {
		t.Errorf("应提示已过期：%q", out)
	}
	if !strings.Contains(out, "重新调用原来的工具") {
		t.Errorf("应给出下一步（重新调原工具）：%q", out)
	}
}

// TestReadToolResultNilStore 守「暂存未装配」时的降级。
func TestReadToolResultNilStore(t *testing.T) {
	out := execRead(t, NewReadToolResultTool(nil), &fakeRuntime{sessionID: "s"}, `{"result_id":"r1"}`)
	if !strings.Contains(out, "暂存不可用") {
		t.Errorf("nil store 应给明确提示：%q", out)
	}
}

// TestReadToolResultClampsMaxChars 守 max_chars 的夹取。
//
// 模型填 99999 时按上限读，比让它失败一次再改参数省一轮。
func TestReadToolResultClampsMaxChars(t *testing.T) {
	s := NewToolResultStore()
	id := s.Save("s", "t", strings.Repeat("a", 10000))
	out := execRead(t, NewReadToolResultTool(s), &fakeRuntime{sessionID: "s"}, `{"result_id":"`+id+`","max_chars":99999}`)
	if !strings.Contains(out, "本段 0–2800") {
		t.Errorf("max_chars 应夹到上限 2800：%q", headOf(out, 120))
	}
}

// TestReadToolResultSchema 守 schema 逐字对齐参考。
func TestReadToolResultSchema(t *testing.T) {
	schema := NewReadToolResultTool(nil).Schema()
	props, _ := schema["properties"].(map[string]any)

	req, _ := schema["required"].([]string)
	if len(req) != 1 || req[0] != "result_id" {
		t.Errorf("required = %v，期望只有 result_id", req)
	}

	mc, _ := props["max_chars"].(map[string]any)
	if mc["maximum"] != readToolResultMaxChars {
		t.Errorf("max_chars.maximum = %v，期望 %d", mc["maximum"], readToolResultMaxChars)
	}
	if mc["minimum"] != 1 {
		t.Errorf("max_chars.minimum = %v，期望 1", mc["minimum"])
	}

	off, _ := props["offset"].(map[string]any)
	if off["minimum"] != 0 {
		t.Errorf("offset.minimum = %v，期望 0", off["minimum"])
	}
}

// TestMemoryPreviewSavesToStore 守「超长记忆结果会暂存并给出编号」。
//
// 这是 read_tool_result 的输入端：没有暂存，读取入口就是空转。
func TestMemoryPreviewSavesToStore(t *testing.T) {
	s := NewToolResultStore()
	// 必须真的超过 MemoryResultMaxChars（2800 字）才会走暂存分支。
	// 7 个汉字 × 100 次 = 700 字，远不够 —— 那样测的是「不截断」路径，
	// 而这条测试要测的是截断+暂存。
	result := MemoryResult{
		Hits: []MemoryHit{{Summary: strings.Repeat("很长的记忆内容", 500)}},
	}
	content := strings.Repeat("很长的记忆内容", 500)

	out := BuildMemoryResultPreviewWithStore(s, "sess-1", result, content)
	if !strings.Contains(out, "read_tool_result") {
		t.Errorf("超长结果应告诉模型用 read_tool_result 回查：%q", headOf(out, 200))
	}
	if !strings.Contains(out, "r1") {
		t.Errorf("应给出编号 r1：%q", headOf(out, 200))
	}
	// 原文必须真的存进去了。
	got, ok := s.Get("sess-1", "r1")
	if !ok {
		t.Fatal("原文没暂存（模型照着编号会读不到）")
	}
	if len(got.Content) < len(content) {
		t.Errorf("暂存的原文被截短：%d < %d", len(got.Content), len(content))
	}
}

// TestMemoryPreviewWithoutStoreDegrades 守「没暂存时如实说被截断」。
func TestMemoryPreviewWithoutStoreDegrades(t *testing.T) {
	result := MemoryResult{Hits: []MemoryHit{{Summary: strings.Repeat("x", 5000)}}}
	out := BuildMemoryResultPreview(result, strings.Repeat("x", 5000))
	if strings.Contains(out, "read_tool_result") {
		t.Errorf("没暂存时不该提 read_tool_result（那是做不到的承诺）")
	}
	if !strings.Contains(out, "已截断") {
		t.Errorf("应明确告知被截断：%q", headOf(out, 200))
	}
}

// ============ 辅助 ============

// execRead 跑一次 read_tool_result。
func execRead(t *testing.T, tool *ReadToolResultTool, rt *fakeRuntime, argsJSON string) string {
	t.Helper()
	res, err := tool.Execute(context.Background(), Invocation{
		Name:      "read_tool_result",
		Arguments: []byte(argsJSON),
	}, rt)
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	return res.Content
}

// headOf 取前 n 个字符（失败信息用）。
func headOf(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// tailOf 取后 n 个字符（失败信息用）。
func tailOf(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return "…" + string(r[len(r)-n:])
}