package qq

// truncate 的回归测试。
//
// 为什么这几条测试存在：truncate 的返回值会进 APIError.Raw，随后被写进
// JSON 日志。历史实现是 s[:n]（按 byte 切），遇到中文就把一个汉字劈成两半，
// 产生非法 UTF-8；坏字节会让整条日志行解析失败，排查线上问题时
// 恰恰丢掉最关键的那段响应正文（AGENTS.md 第 21 条的教训）。
// 现在改成按 rune 切，这里守的就是「别再改回按 byte 切」。

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestTruncateKeepsValidUTF8 守「截断后必须是合法 UTF-8 且 rune 数正好是 n」。
//
// 这是本文件最重要的一条：按 byte 切 "中文中文" 取前 2 字节会得到
// 半个「中」字，utf8.ValidString 直接为 false。
func TestTruncateKeepsValidUTF8(t *testing.T) {
	t.Run("中文按 rune 截断", func(t *testing.T) {
		got := truncate("中文中文", 2)
		if got != "中文" {
			t.Errorf("truncate(%q, 2) = %q，期望 %q", "中文中文", got, "中文")
		}
		// 只比对字符串还不够：坏字节在 %q 里看起来像 "\xe4\xb8"，
		// 所以必须显式断言 UTF-8 合法性，否则改回 byte 切也可能蒙对期望值。
		if !utf8.ValidString(got) {
			t.Errorf("截断结果不是合法 UTF-8：%q", got)
		}
		if n := utf8.RuneCountInString(got); n != 2 {
			t.Errorf("截断结果 rune 数 = %d，期望 2", n)
		}
	})
}

// TestTruncateShortOrExactReturnsInput 守「不够长就原样返回」。
//
// 如果实现里少了 len(r) <= n 这个短路，n 大于长度时会越界 panic，
// 而 APIError 的构造发生在错误路径上 —— 报错时再 panic 会把
// 原始错误彻底吞掉。
func TestTruncateShortOrExactReturnsInput(t *testing.T) {
	cases := []struct {
		name string
		in   string
		n    int
	}{
		{"纯 ASCII 且短于 n", "abc", 10},
		{"纯 ASCII 且正好等于 n", "abc", 3},
		{"中英混排且短于 n", "abc中文", 10},
		{"中英混排且正好等于 n", "abc中文", 5},
		{"空串", "", 5},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := truncate(c.in, c.n); got != c.in {
				t.Errorf("truncate(%q, %d) = %q，应原样返回", c.in, c.n, got)
			}
		})
	}
}

// TestTruncateLongChineseStaysValid 守「长文本也只切在 rune 边界上」。
//
// 短样例（"中文中文"）只能覆盖「第一个汉字被劈开」这一种切点；
// 用 200 个汉字 + 奇数 n 才能覆盖切点落在多字节字符中间的各种情况，
// 这正是不定长编码按 byte 切会踩的坑。
func TestTruncateLongChineseStaysValid(t *testing.T) {
	s := strings.Repeat("错误", 100) // 200 个 rune，600 字节
	const n = 7

	got := truncate(s, n)
	if !utf8.ValidString(got) {
		t.Fatalf("长中文截断后不是合法 UTF-8：%q", got)
	}
	if cnt := utf8.RuneCountInString(got); cnt != n {
		t.Errorf("截断结果 rune 数 = %d，期望 %d", cnt, n)
	}
	if want := strings.Repeat("错误", 3) + "错"; got != want {
		t.Errorf("截断结果 = %q，期望 %q", got, want)
	}
}
