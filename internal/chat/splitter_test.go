package chat

// CleanReplyText 的清理回归。
//
// 分割相关的用例已迁到 splitter_rule_test.go —— 那份文件按参考实现
// （refs/MaiBot/src/chat/utils/utils.py:172-509）重写了期望值，
// 这里的旧分割用例（按「。！？!?…」分隔符与「max_sentence_num = 单条句数」）
// 断言的是已废弃的语义，全部删除。

import (
	"testing"
)

// TestCleanReplyText 验证清理模型输出的噪声。
func TestCleanReplyText(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`"你好"`, "你好"},
		{"“你好”", "你好"},
		{"「你好」", "你好"},
		{"回复：你好", "你好"},
		{"回复: 你好", "你好"},
		{"  你好  ", "你好"},
		{"你好", "你好"},
	}

	for _, c := range cases {
		if got := CleanReplyText(c.in); got != c.want {
			t.Errorf("CleanReplyText(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestCleanReplyTextStripsInstructionEcho 是「不调用工具，直接回。」的兜底回归。
//
// 历史事故：Replyer 请求末尾误用了 Planner 的提醒，模型把它当指令照抄，
// 产出「不调用工具，直接回就行。\n\n<正文>」并直接发进了群里（12.7% 的回复）。
// 代码侧已改用正确尾注，这里是最后一道防线：已有脏数据、或别的模型偶然模仿，
// 也不能让这行指令发出去。
func TestCleanReplyTextStripsInstructionEcho(t *testing.T) {
	cases := []struct{ in, want string }{
		// 典型形态：第一行是回声，空行后是正文。
		{"不调用工具，直接回就行。\n\n行，那这锅巴我就踏实收着了", "行，那这锅巴我就踏实收着了"},
		{"不调用工具，直接回。\n\n一粒顶三行", "一粒顶三行"},
		{"不用调用工具\n\n直接聊", "直接聊"},
		{"用reply回复：\n\n好的", "好的"},
		{"不需要工具，直接说\n正文在后", "正文在后"},
		{"不用搜，先回\n行", "行"},
		// 回声后面还有多层空行，也要能清。
		{"不调用工具\n\n\n正文", "正文"},
	}

	for _, c := range cases {
		in := c.in
		if c.want == "" {
			// 未填 want 的行只是用来验证「不会 panic、结果非空且不含回声」。
			got := CleanReplyText(in)
			if got == "" {
				t.Errorf("CleanReplyText(%q) 返回空串", in)
			}
			continue
		}
		if got := CleanReplyText(in); got != c.want {
			t.Errorf("CleanReplyText(%q) = %q，期望 %q", in, got, c.want)
		}
	}
}

// TestCleanReplyTextKeepsEchoWithoutBody 锁住「没有正文就不动手」。
//
// 模型可能只说了这一句（或者群友真的在聊「不调用工具」这件事）。
// 删掉之后什么都不剩，那就不是回声，而是一条完整发言 —— 原样保留。
func TestCleanReplyTextKeepsEchoWithoutBody(t *testing.T) {
	for _, in := range []string{
		"不调用工具，直接回就行。",
		"不调用工具",
		"不调用工具，直接回就行。\n\n",
		"不调用工具，直接回就行。\n   ",
	} {
		if got := CleanReplyText(in); got == "" {
			t.Errorf("CleanReplyText(%q) 不该清成空串", in)
		}
	}

	// 正文里提到这个词（不是开头）绝不能动。
	for _, in := range []string{
		"你说不调用工具？那是后台的事",
		"行\n不调用工具也挺好",
	} {
		if got := CleanReplyText(in); got != in {
			t.Errorf("CleanReplyText(%q) = %q，正文不该被改", in, got)
		}
	}
}

func utf8Len(s string) int {
	n := 0
	for range s {
		n++
	}
	return n
}
