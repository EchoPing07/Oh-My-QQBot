package llm

import "testing"

// TestRepairArgumentsValid 验证合法 JSON 原样通过。
func TestRepairArgumentsValid(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`{"a":1}`, `{"a":1}`},
		{`{"a": "b"}`, `{"a":"b"}`},
		{`{"nested":{"x":[1,2,3]}}`, `{"nested":{"x":[1,2,3]}}`},
		{`[1,2,3]`, `[1,2,3]`},
	}

	for _, c := range cases {
		if got := RepairArguments(c.in); got != c.want {
			t.Errorf("RepairArguments(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestRepairArgumentsEmpty 验证空输入返回空对象。
func TestRepairArgumentsEmpty(t *testing.T) {
	for _, in := range []string{"", "  ", "\n"} {
		if got := RepairArguments(in); got != "{}" {
			t.Errorf("RepairArguments(%q) = %q，期望 {}", in, got)
		}
	}
}

// TestRepairArgumentsCodeFence 验证剥离 markdown 代码围栏。
func TestRepairArgumentsCodeFence(t *testing.T) {
	cases := []string{
		"```json\n{\"a\":1}\n```",
		"```\n{\"a\":1}\n```",
		"```JSON\n{\"a\":1}\n```",
	}

	for _, c := range cases {
		if got := RepairArguments(c); got != `{"a":1}` {
			t.Errorf("RepairArguments(%q) = %q，期望 {\"a\":1}", c, got)
		}
	}
}

// TestRepairArgumentsTrailingComma 验证去尾逗号。
func TestRepairArgumentsTrailingComma(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`{"a":1,}`, `{"a":1}`},
		{`{"a":[1,2,]}`, `{"a":[1,2]}`},
	}

	for _, c := range cases {
		if got := RepairArguments(c.in); got != c.want {
			t.Errorf("RepairArguments(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestRepairArgumentsUnquotedKey 验证给裸键名补引号。
func TestRepairArgumentsUnquotedKey(t *testing.T) {
	got := RepairArguments(`{a:1,b:2}`)
	if got != `{"a":1,"b":2}` {
		t.Errorf("RepairArguments = %q，期望 {\"a\":1,\"b\":2}", got)
	}
}

// TestRepairArgumentsSurroundingText 验证去掉前后解释文字。
func TestRepairArgumentsSurroundingText(t *testing.T) {
	got := RepairArguments(`好的，参数是 {"a":1} 就这样`)
	if got != `{"a":1}` {
		t.Errorf("RepairArguments = %q，期望 {\"a\":1}", got)
	}
}

// TestRepairArgumentsDoubleEncoded 验证双层编码。
//
// 有些模型会把参数整体包成字符串：`"{\"a\":1}"`。
func TestRepairArgumentsDoubleEncoded(t *testing.T) {
	got := RepairArguments(`"{\"a\":1}"`)
	if got != `{"a":1}` {
		t.Errorf("RepairArguments = %q，期望 {\"a\":1}", got)
	}
}

// TestRepairArgumentsHopeless 验证完全无法修复时返回空对象。
//
// 注意：返回值只是「给工具一个可用的空参数」，已经不是成功信号了 ——
// 是否修好要看 RepairArgumentsDetailed 的 ok。
func TestRepairArgumentsHopeless(t *testing.T) {
	cases := []string{
		"这不是 JSON",
		"null",
		"123",
		"true",
	}
	for _, c := range cases {
		got := RepairArguments(c)
		if got != "{}" {
			t.Errorf("RepairArguments(%q) = %q，期望 {}", c, got)
		}
		// 同一批输入在 Detailed 版本里必须 ok=false：
		// 调用方靠它决定「记下原始串 + 失败原因」（报告 §2.4c）。
		if _, ok := RepairArgumentsDetailed(c); ok {
			t.Errorf("RepairArgumentsDetailed(%q) 不应报成功", c)
		}
	}
}

// TestRepairArgumentsDetailedReportsSuccess 守 Detailed 版本的 ok 语义。
func TestRepairArgumentsDetailedReportsSuccess(t *testing.T) {
	cases := []struct {
		in string
		ok bool
	}{
		{`{"a":1}`, true},
		{`{"a":1,}`, true},
		{"```json\n{\"a\":1}\n```", true},
		{`好的，参数是 {"a":1} 就这样`, true},
		{`"{\"a\":1}"`, true},
		// 空串是「无参工具」的合法形态，不算修复失败。
		{"", true},
		{"  ", true},
		{"这不是 JSON", false},
	}
	for _, c := range cases {
		_, ok := RepairArgumentsDetailed(c.in)
		if ok != c.ok {
			t.Errorf("RepairArgumentsDetailed(%q) ok = %v，期望 %v", c.in, ok, c.ok)
		}
	}
}

// TestCostCalculator 验证花费计算。
func TestCostCalculator(t *testing.T) {
	// 100 万 prompt token，单价 1 元/M；100 万 completion，单价 2 元/M。
	cost := CostCalculator(1_000_000, 1_000_000, 0, 1.0, 2.0, 0)
	if cost != 3.0 {
		t.Errorf("花费 = %v，期望 3.0", cost)
	}

	// 缓存命中部分按缓存价。
	cost = CostCalculator(1_000_000, 0, 500_000, 1.0, 2.0, 0.1)
	// 50 万未命中 * 1 + 50 万命中 * 0.1 = 0.5 + 0.05 = 0.55
	if cost < 0.54 || cost > 0.56 {
		t.Errorf("缓存花费 = %v，期望约 0.55", cost)
	}
}
