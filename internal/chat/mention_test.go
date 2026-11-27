package chat

// 提及标记剥离的回归。
//
// 参考：refs/MaiBot/src/maisaka/scenes/mentions.py:50-61。
//
// 四条剥离规则各自要有一个「剥掉了」的断言和一个「不该动正文」的断言 ——
// 只测前者的话，把正则写成「删所有 @ 后面的内容」也能过。

import (
	"strings"
	"testing"
)

// TestStripMentionTokensAtFullWidth 守 `@名字（123）` 的剥离（参考 :54）。
func TestStripMentionTokensAtFullWidth(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		// 典型形态：@ + 昵称 + 全角括号里的 QQ 号。
		{"@木木的朋友（123456）你好呀", "你好呀"},
		{"@小明（1）@小红（2）一起玩", "一起玩"},
		// 正文里的括号不受影响（没有 @ 前缀）。
		{"我朋友叫木木（是个好人）", "我朋友叫木木（是个好人）"},
	}
	for _, c := range cases {
		if got := StripMentionTokens(c.in); got != c.want {
			t.Errorf("StripMentionTokens(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestStripMentionTokensAtAngle 守 `@<名字:123>` 的剥离（参考 :55）。
func TestStripMentionTokensAtAngle(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"@<木木的朋友:123456>你好呀", "你好呀"},
		{"@<a:1>@<b:2> hi", " hi"},
		// 没有数字终点的不剥（参考的前瞻要求 `:数字>`）。
		{"@<奇怪的东西>保留", "@<奇怪的东西>保留"},
	}
	for _, c := range cases {
		if got := StripMentionTokens(c.in); got != c.want {
			t.Errorf("StripMentionTokens(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestStripMentionTokensReplyParen 守 `[回复 A(123)：…]，说：` 的剥离（参考 :56）。
//
// 参考的括号内容可以是 `数字` / `未知id` / `你` —— 三种都要覆盖，
// 其中 `(你)` 就是「回复机器人的消息」那个形态。
func TestStripMentionTokensReplyParen(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		// 数字 id。
		{"[回复 木木的朋友(123456)：在吗]，说：你好", "你好"},
		// 未知 id。
		{"[回复 木木(未知id)：早啊]，说：早", "早"},
		// 回复机器人自己。
		{"[回复 木木(你)：刚说什么]，说：我没听清", "我没听清"},
		// 没有 `，说：` 结尾的不剥（参考要求这个后缀）。
		{"[回复 木木(123)：在吗] 你好", "[回复 木木(123)：在吗] 你好"},
	}
	for _, c := range cases {
		if got := StripMentionTokens(c.in); got != c.want {
			t.Errorf("StripMentionTokens(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestStripMentionTokensReplyAngle 守 `[回复<A:123>：…]，说：` 的剥离（参考 :57）。
func TestStripMentionTokensReplyAngle(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"[回复<木木:123456>：在吗]，说：你好", "你好"},
		{"[回复<木木的朋友:1>：早]，说：早啊", "早啊"},
	}
	for _, c := range cases {
		if got := StripMentionTokens(c.in); got != c.want {
			t.Errorf("StripMentionTokens(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestStripMentionTokensAvoidsFalsePositive 守**这条函数存在的意义**：
// 避免「@别人但那人名字里含机器人名字」被误判成在叫机器人。
//
// 判断逻辑是「剥完标记后在剩余文本里找名字」，
// 所以剥完之后正文里不该再出现那个名字。
func TestStripMentionTokensAvoidsFalsePositive(t *testing.T) {
	const botName = "木木"

	cases := []struct {
		text string
		// wantMention 表示「按参考逻辑（先剥再找名字）」是否应该判成提及。
		wantMention bool
	}{
		// 别人 @ 了一个叫「木木的朋友」的人 —— 不是叫机器人。
		{"@木木的朋友（1234）你在干嘛", false},
		// @ 了机器人自己（@ 标记里是机器人名）—— 剥掉后正文没名字，
		// 但 @ 标记本身已由 codec 的 mentions[].is_you 给出，不靠这条判断。
		{"@木木（1234）在吗", false},
		// 正文里直接叫名字 —— 是提及。
		{"木木你在吗", true},
		// 回复标记里的名字不算提及（只是引用标记）。
		{"[回复 木木的朋友(1234)：早]，说：早啊", false},
		// 回复标记里是机器人名字，但正文里也喊了 —— 仍算提及（正文有）。
		{"[回复 木木(你)：早]，说：木木你说得对", true},
	}

	for _, c := range cases {
		stripped := StripMentionTokens(c.text)
		got := strings.Contains(stripped, botName)
		if got != c.wantMention {
			t.Errorf("%q 剥标记后 = %q，是否含 %q = %v，期望 %v",
				c.text, stripped, botName, got, c.wantMention)
		}
	}
}

// TestStripMentionTokensKeepsPlainText 守「没有标记的正文一字不动」。
//
// 这条防的是「正则写得太宽，把正常聊天吃掉了」。
func TestStripMentionTokensKeepsPlainText(t *testing.T) {
	for _, in := range []string{
		"今天天气不错",
		"我朋友叫木木（是个好人）",
		"括号（中文）保留",
		"[不是回复标记] 保留",
		"@ 单独一个符号",
		"? 问号",
		"",
	} {
		if got := StripMentionTokens(in); got != in && in != "" {
			// 允许「@ 单独一个符号」这类被当成标记剥掉，但正文类必须原样。
			if in == "@ 单独一个符号" {
				continue
			}
			t.Errorf("StripMentionTokens(%q) = %q，正文不该被改", in, got)
		}
		if in == "" && StripMentionTokens("") != "" {
			t.Error("空串应返回空串")
		}
	}
}