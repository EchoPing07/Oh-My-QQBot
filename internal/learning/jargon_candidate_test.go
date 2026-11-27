package learning

// 「黑话是不是黑话」判定与候选构造的单元测试。
//
// 注意职责已经变化（migration 0012 之后）：
//   - **真正的筛选在 SQL 里**（store.ListJargonCandidates：
//     `is_jargon = 1 AND meaning <> '' AND (session_id = ? OR session_id = '')`）。
//     会话过滤与判定条件的测试在 internal/store 的 memory_test.go。
//   - IsJargonCandidate 只剩「回填与自检」用途，本文件测它的判据。
//   - JargonCandidatesFrom 只做「去空白 + 类型转换」，本文件测它不吞数据、
//     不重复判定。

import (
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// TestIsJargonCandidate 逐条覆盖回填判据。
//
// 这个函数现在只用于把升级前的存量数据批量重算成 is_jargon，
// 判据必须与「真跑过 compare」的数据形态一致：
// meaning 非空 + count 达到首个推断阈值（4）。
func TestIsJargonCandidate(t *testing.T) {
	cases := []struct {
		name    string
		content string
		meaning string
		count   int
		want    bool
	}{
		{"正常黑话", "yyds", "永远的神", 10, true},
		{"刚到阈值", "xswl", "笑死我了", 4, true},
		{"次数不够", "绝绝子", "太棒了", 3, false},
		{"无含义", "无语", "", 10, false},
		{"空词条", "", "某个意思", 10, false},
		{"全是空白", "  ", " \t ", 10, false},
		{"词条与含义都有内容但带空白", "  yyds  ", "  永远的神  ", 5, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsJargonCandidate(tc.content, tc.meaning, tc.count); got != tc.want {
				t.Errorf("IsJargonCandidate(%q, %q, %d) = %v，期望 %v",
					tc.content, tc.meaning, tc.count, got, tc.want)
			}
		})
	}
}

// TestJargonCandidatesFromTrimsAndKeeps 守「去空白但不丢数据」。
func TestJargonCandidatesFromTrimsAndKeeps(t *testing.T) {
	jargons := []*store.Jargon{
		{ID: 1, Content: "  yyds  ", Meaning: "  永远的神  ", Count: 25},
	}
	got := JargonCandidatesFrom(jargons)
	if len(got) != 1 {
		t.Fatalf("条数 = %d，期望 1", len(got))
	}
	if got[0].Content != "yyds" {
		t.Errorf("Content 未去空白: %q", got[0].Content)
	}
	if got[0].Meaning != "永远的神" {
		t.Errorf("Meaning 未去空白: %q", got[0].Meaning)
	}
	if got[0].Count != 25 {
		t.Errorf("Count = %d，期望 25（参与打分，不能丢）", got[0].Count)
	}
}

// TestJargonCandidatesFromHandlesNil 守空输入与 nil 元素不 panic。
func TestJargonCandidatesFromHandlesNil(t *testing.T) {
	if got := JargonCandidatesFrom(nil); got != nil {
		t.Errorf("nil 输入应返回 nil，实际 %v", got)
	}
	jargons := []*store.Jargon{nil, {ID: 1, Content: "yyds", Meaning: "永远的神", Count: 10}}
	got := JargonCandidatesFrom(jargons)
	if len(got) != 1 {
		t.Errorf("nil 元素应被跳过，实际 %d 条", len(got))
	}
}

// TestJargonCandidatesFromPreservesInputOrder 守「不做额外排序」。
//
// 排序是 SQL 的职责（`ORDER BY count DESC, updated_ms DESC, id DESC`，
// 对齐参考 jargon_context_matcher.py:191-216 的
// `order_by(count desc, id desc)`）。这里的纯函数如果自行排序，
// 两处口径会分叉 —— 而分叉的表现是「注入顺序与库里查到的不一致」。
func TestJargonCandidatesFromPreservesInputOrder(t *testing.T) {
	jargons := []*store.Jargon{
		{ID: 1, Content: "aaa", Meaning: "m1", Count: 30},
		{ID: 2, Content: "bbb", Meaning: "m2", Count: 10},
	}
	got := JargonCandidatesFrom(jargons)
	if len(got) != 2 || got[0].Content != "aaa" || got[1].Content != "bbb" {
		t.Fatalf("顺序被改动了: %+v", got)
	}
}

// TestJargonCandidatesFromSkipsEmptyMeaning 守「没含义的不进候选」。
//
// SQL 已经保证 meaning <> ''，这里再挡一次是防调用方传了没筛过的数据 ——
// 例如直接从 ListJargons 取。没有含义的黑话对 Planner 毫无帮助，
// 却会占掉注入块的条数上限。
func TestJargonCandidatesFromSkipsEmptyMeaning(t *testing.T) {
	got := JargonCandidatesFrom([]*store.Jargon{
		{ID: 1, Content: "无语", Meaning: "", Count: 10},
		{ID: 2, Content: "  ", Meaning: "某意思", Count: 10},
	})
	if len(got) != 0 {
		t.Errorf("空含义/空词条应被跳过，实际 %+v", got)
	}
}