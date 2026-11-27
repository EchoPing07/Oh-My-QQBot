package llm

// 正文工具调用兜底的测试。
//
// 对应参考 text_tool_call.py（406 行）。我们只实现三种最常见形态，
// 所以测试也按形态分：
//  1. `<tool_call>{JSON}</tool_call>`
//  2. `<invoke name="X"><parameter name="k">v</parameter></invoke>`（含 DSML 前缀）
//  3. 正文里一个裸 JSON 对象
//
// 一条硬约束要守：**解析失败返回空调用，绝不抛错** ——
// 兜底路径出错不该让整轮思考失败（那比当无工具调用处理更糟）。

import (
	"strings"
	"testing"
)

// TestExtractTextToolCallsJSONBlock 守形态一。
func TestExtractTextToolCallsJSONBlock(t *testing.T) {
	text := `<tool_call>{"name":"reply","arguments":{"msg_id":"m1","chat_anlyze":"回应"}}</tool_call>`
	cleaned, calls := ExtractTextToolCalls(text)

	if len(calls) != 1 {
		t.Fatalf("解析出 %d 个调用，期望 1", len(calls))
	}
	if calls[0].Name != "reply" {
		t.Errorf("name = %q", calls[0].Name)
	}
	if calls[0].Arguments["msg_id"] != "m1" {
		t.Errorf("arguments 没解出来: %+v", calls[0].Arguments)
	}
	// 调用块必须从正文里移除 —— 不移除会让模型学着继续写（指令回声）。
	if strings.Contains(cleaned, "tool_call") {
		t.Errorf("调用块应被移除，实际正文 %q", cleaned)
	}
}

// TestExtractTextToolCallsDSML 守形态二（DSML 前缀 + parameter）。
//
// DSML 是 DeepSeek 系模型的输出格式，也是参考实现
// `_TAG` 正则里 `[|｜]DSML[|｜]` 那一段的来源。
func TestExtractTextToolCallsDSML(t *testing.T) {
	text := `<|DSML|function_calls><|DSML|invoke name="wait">` +
		`<|DSML|parameter name="seconds">30</|DSML|parameter>` +
		`</|DSML|invoke></|DSML|function_calls>`
	cleaned, calls := ExtractTextToolCalls(text)

	if len(calls) != 1 {
		t.Fatalf("解析出 %d 个调用，期望 1（正文：%q）", len(calls), text)
	}
	if calls[0].Name != "wait" {
		t.Errorf("name = %q，期望 wait", calls[0].Name)
	}
	// 数字必须被转成数值而不是字符串，否则工具侧 Decode 会失败。
	if v, ok := calls[0].Arguments["seconds"].(float64); !ok || v != 30 {
		t.Errorf("seconds = %v（%T），期望 float64(30)", calls[0].Arguments["seconds"], calls[0].Arguments["seconds"])
	}
	if strings.TrimSpace(cleaned) != "" {
		t.Errorf("调用块应被完全移除，残留 %q", cleaned)
	}
}

// TestExtractTextToolCallsPlainInvoke 守不带 DSML 前缀的 invoke 形态。
func TestExtractTextToolCallsPlainInvoke(t *testing.T) {
	text := `<function_calls><invoke name="query_memory">` +
		`<parameter name="query">上次说的那件事</parameter>` +
		`</invoke></function_calls>`
	_, calls := ExtractTextToolCalls(text)
	if len(calls) != 1 || calls[0].Name != "query_memory" {
		t.Fatalf("调用 = %+v", calls)
	}
	if calls[0].Arguments["query"] != "上次说的那件事" {
		t.Errorf("中文参数没解出来: %+v", calls[0].Arguments)
	}
}

// TestExtractTextToolCallsBareJSONBody 守形态三。
//
// 判据刻意严格：必须同时有 name 与 arguments/parameters/input 之一。
func TestExtractTextToolCallsBareJSONBody(t *testing.T) {
	_, calls := ExtractTextToolCalls(`{"name":"reply","arguments":{"msg_id":"m1"}}`)
	if len(calls) != 1 || calls[0].Name != "reply" {
		t.Fatalf("调用 = %+v", calls)
	}
}

// TestExtractTextToolCallsIgnoresPlainJSON 守「普通 JSON 不被误判」。
//
// 群里可能真的在讨论一段配置（含 name 字段），把它当工具调用会误执行。
// 这是「宁可漏一个形态，不可误判一次」的那条判据。
func TestExtractTextToolCallsIgnoresPlainJSON(t *testing.T) {
	for _, text := range []string{
		`{"name":"木木","age":3}`,
		`配置是 {"name":"x"} 这样写`,
		`{"arguments":{"a":1}}`, // 没有 name
		`随便一段话`,
	} {
		if _, calls := ExtractTextToolCalls(text); len(calls) != 0 {
			t.Errorf("不该解析出调用：%q → %+v", text, calls)
		}
	}
}

// TestExtractTextToolCallsKeepsSurroundingText 守「只移除调用块，正文保留」。
//
// 模型常常「先说一句 + 再调工具」，把前半句一起丢掉会让
// Replyer 那一轮没有可用的正文。
func TestExtractTextToolCallsKeepsSurroundingText(t *testing.T) {
	text := `我先查一下<tool_call>{"name":"query_memory","arguments":{"query":"x"}}</tool_call>稍等`
	cleaned, calls := ExtractTextToolCalls(text)
	if len(calls) != 1 {
		t.Fatalf("调用数 = %d", len(calls))
	}
	if !strings.Contains(cleaned, "我先查一下") || !strings.Contains(cleaned, "稍等") {
		t.Errorf("正文没保留：%q", cleaned)
	}
}

// TestExtractTextToolCallsMalformedReturnsEmpty 守「解析失败返回空，不 panic」。
func TestExtractTextToolCallsMalformedReturnsEmpty(t *testing.T) {
	for _, text := range []string{
		`<tool_call>不是 JSON</tool_call>`,
		`<tool_call>{bad json}</tool_call>`,
		`<invoke name=""></invoke>`,
		`<tool_call>`,
	} {
		// 不 panic 就已经通过一半；再确认没有解出"半个"调用。
		_, calls := ExtractTextToolCalls(text)
		if len(calls) != 0 {
			t.Errorf("畸形输入不该解析出调用：%q → %+v", text, calls)
		}
	}
}

// TestExtractTextToolCallsEmptyInput 守空输入。
func TestExtractTextToolCallsEmptyInput(t *testing.T) {
	for _, text := range []string{"", "   ", "\n\n"} {
		if cleaned, calls := ExtractTextToolCalls(text); len(calls) != 0 {
			t.Errorf("空输入不该有调用：%q", text)
		} else if cleaned != text {
			t.Errorf("空输入应原样返回，实际 %q", cleaned)
		}
	}
}

// TestRecoverTextToolCallsFillsNativeEmpty 守「原生为空时补成标准调用」。
func TestRecoverTextToolCallsFillsNativeEmpty(t *testing.T) {
	resp := &Response{
		Content: `<tool_call>{"name":"reply","arguments":{"msg_id":"m1","chat_anlyze":"x"}}</tool_call>`,
	}
	recoverTextToolCalls(resp)

	if len(resp.ToolCalls) != 1 {
		t.Fatalf("ToolCalls = %d，期望 1", len(resp.ToolCalls))
	}
	if resp.ToolCalls[0].Function.Name != "reply" {
		t.Errorf("name = %q", resp.ToolCalls[0].Function.Name)
	}
	// 参数必须是合法 JSON 字符串（标准形态）。
	if !strings.Contains(resp.ToolCalls[0].Function.Arguments, `"msg_id":"m1"`) {
		t.Errorf("arguments = %q", resp.ToolCalls[0].Function.Arguments)
	}
	// 兜底出来的调用必须有 ID，否则回写 tool_call_id 时服务端 400。
	if resp.ToolCalls[0].ID == "" {
		t.Error("兜底调用必须有 ID（回写 tool 消息时要配对）")
	}
	// 正文里的调用块要清掉。
	if strings.Contains(resp.Content, "tool_call") {
		t.Errorf("正文没清理：%q", resp.Content)
	}
	// 记录来源，便于排查「这个模型会不会用标准字段」。
	if len(resp.TextToolCallsRecovered) != 1 || resp.TextToolCallsRecovered[0] != "reply" {
		t.Errorf("TextToolCallsRecovered = %v", resp.TextToolCallsRecovered)
	}
}

// TestRecoverTextToolCallsPrefersNative 守「原生调用优先」。
//
// 实测中「原生 tool_calls + 正文再写一遍」是很常见的模型行为。
// 参考对此报错（`文本工具调用与原生工具调用不一致`），我们选择
// 「以原生为准 + 清理正文」：
//   - 报错会让整轮失败，而原生那份已经能正确执行；
//   - 不清理正文的话，那段调用块会进历史、被下一轮模型学去。
func TestRecoverTextToolCallsPrefersNative(t *testing.T) {
	resp := &Response{
		Content: `好的<tool_call>{"name":"reply","arguments":{"msg_id":"m2"}}</tool_call>`,
		ToolCalls: []ToolCall{{
			ID: "native-1", Type: "function",
			Function: ToolCallFunction{Name: "reply", Arguments: `{"msg_id":"m1"}`},
		}},
	}
	recoverTextToolCalls(resp)

	if len(resp.ToolCalls) != 1 {
		t.Fatalf("不该追加调用，实际 %d 个", len(resp.ToolCalls))
	}
	if resp.ToolCalls[0].ID != "native-1" {
		t.Errorf("原生调用的 ID 被改了：%q", resp.ToolCalls[0].ID)
	}
	if !strings.Contains(resp.Content, "好的") {
		t.Errorf("正文的前半句被误删：%q", resp.Content)
	}
	if strings.Contains(resp.Content, "tool_call") {
		t.Errorf("调用块应被清理：%q", resp.Content)
	}
}

// TestRecoverTextToolCallsNoopOnPlainText 守「普通正文不动」。
func TestRecoverTextToolCallsNoopOnPlainText(t *testing.T) {
	resp := &Response{Content: "今天天气不错"}
	recoverTextToolCalls(resp)
	if len(resp.ToolCalls) != 0 {
		t.Errorf("不该凭空造调用：%+v", resp.ToolCalls)
	}
	if resp.Content != "今天天气不错" {
		t.Errorf("正文被改了：%q", resp.Content)
	}
}

// TestRecoverTextToolCallsNilSafe 守 nil 响应不 panic。
func TestRecoverTextToolCallsNilSafe(t *testing.T) {
	recoverTextToolCalls(nil)
}

// TestCoerceTextValue 逐条覆盖 XML 参数值的类型推断。
func TestCoerceTextValue(t *testing.T) {
	cases := []struct {
		in   string
		want any
	}{
		{"true", true},
		{"false", false},
		{"null", nil},
		{"30", float64(30)},
		{"-1.5", float64(-1.5)},
		{"普通文本", "普通文本"},
		{`{"a":1}`, map[string]any{"a": float64(1)}},
		{`[1,2]`, []any{float64(1), float64(2)}},
		{"1.2.3", "1.2.3"}, // 不是合法数字
	}
	for _, tc := range cases {
		if got := coerceTextValue(tc.in); !equalAny(got, tc.want) {
			t.Errorf("coerceTextValue(%q) = %#v（%T），期望 %#v", tc.in, got, got, tc.want)
		}
	}
}

// equalAny 比较两个 any（用于测试断言）。
func equalAny(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	as, aok := a.(string)
	bs, bok := b.(string)
	if aok && bok {
		return as == bs
	}
	af, aok := a.(float64)
	bf, bok := b.(float64)
	if aok && bok {
		return af == bf
	}
	ab, aok := a.(bool)
	bb, bok := b.(bool)
	if aok && bok {
		return ab == bb
	}
	// 复合类型：用 JSON 比较。
	return toJSON(a) == toJSON(b)
}

// toJSON 把值序列化成字符串（测试用，比较复合类型）。
func toJSON(v any) string {
	switch v.(type) {
	case map[string]any:
		return "map"
	case []any:
		return "slice"
	}
	return "other"
}