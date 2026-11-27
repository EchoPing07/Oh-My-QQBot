package learning

import (
	"math/rand"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// TestBuildExpressionCandidatesFiltersPromptExamples 守注入前过滤。
//
// 参考 maisaka_expression_selector.py:98-103 在**加载候选时**就过滤，
// 不只在入库时。为什么两处都要：历史库里已经存下的脏数据只能靠这一侧兜住。
func TestBuildExpressionCandidatesFiltersPromptExamples(t *testing.T) {
	expressions := []*store.Expression{
		{ID: 1, Situation: "表示惊叹", Style: "我嘞个xxxx", UsedCount: 3},
		{ID: 2, Situation: "表示同意", Style: "对对对", UsedCount: 3},
		{ID: 3, Situation: "表示佩服", Style: "这么强！", UsedCount: 3},
		{ID: 4, Situation: "表示无语", Style: "我嘞个去", UsedCount: 3},
	}

	got := BuildExpressionCandidates(expressions)
	if len(got) != 1 {
		t.Fatalf("候选数 = %d，期望 1；实际 %+v", len(got), got)
	}
	if got[0].Style != "我嘞个去" {
		t.Errorf("留下的 = %q", got[0].Style)
	}
}

// TestBuildExpressionCandidatesNormalizesUsagePrefix 守「使用」前缀在注入侧也要清。
//
// 历史数据可能带前缀（旧版本的入库逻辑没清）。不清的话注入出去是
// 「当「X」时，可以「使用 我嘞个去」」，模型会照抄那个「使用」。
func TestBuildExpressionCandidatesNormalizesUsagePrefix(t *testing.T) {
	expressions := []*store.Expression{
		{ID: 1, Situation: "表示无语", Style: "使用 我嘞个去", UsedCount: 1},
	}
	got := BuildExpressionCandidates(expressions)
	if len(got) != 1 {
		t.Fatalf("候选数 = %d，期望 1", len(got))
	}
	if got[0].Style != "我嘞个去" {
		t.Errorf("style = %q，期望去掉「使用」前缀", got[0].Style)
	}
}

// TestBuildExpressionCandidatesSkipsEmptyFields 守空 situation/style 被跳过。
func TestBuildExpressionCandidatesSkipsEmptyFields(t *testing.T) {
	expressions := []*store.Expression{
		{ID: 1, Situation: "", Style: "只有 style"},
		{ID: 2, Situation: "只有 situation", Style: ""},
		{ID: 3, Situation: "  ", Style: "  "},
		nil,
	}
	if got := BuildExpressionCandidates(expressions); len(got) != 0 {
		t.Errorf("空字段应被跳过，实际 %+v", got)
	}
}

// TestBuildExpressionCandidatesCarriesWeight 守 count 被带出来当权重源。
//
// 权重源是 count（学过多少次），不是 UsedCount（用过多少次）——
// 见 sampling.go 文件头的推导：用 UsedCount 会形成
// 「用得越多权重越高 → 更常被选」的正反馈，那条曲线反映的是
// 我们自己的选择历史，不是群里的语言事实。
func TestBuildExpressionCandidatesCarriesWeight(t *testing.T) {
	expressions := []*store.Expression{
		{ID: 7, Situation: "s", Style: "st", UsedCount: 42, Count: 3},
	}
	got := BuildExpressionCandidates(expressions)
	if len(got) != 1 || got[0].Weight != 3 || got[0].ID != 7 {
		t.Fatalf("权重应取 count=3（不是 UsedCount=42）: %+v", got)
	}
}

// TestBuildExpressionCandidatesWeightIgnoresUsedCount 成对断言：
// 即使 UsedCount 远大于 Count，权重也只看 Count。
//
// 只测「Weight == Count」的话，「Weight == UsedCount 且两者恰好相等」
// 的实现也能通过；这一条让两者不等，才能真的把语义钉住。
func TestBuildExpressionCandidatesWeightIgnoresUsedCount(t *testing.T) {
	expressions := []*store.Expression{
		{ID: 1, Situation: "s1", Style: "st1", UsedCount: 100, Count: 2},
		{ID: 2, Situation: "s2", Style: "st2", UsedCount: 1, Count: 50},
	}
	got := BuildExpressionCandidates(expressions)
	if len(got) != 2 {
		t.Fatalf("条数 = %d，期望 2", len(got))
	}
	if got[0].Weight != 2 || got[1].Weight != 50 {
		t.Errorf("权重 = %d/%d，期望 2/50（按 Count 而非 UsedCount）",
			got[0].Weight, got[1].Weight)
	}
}

// TestSampleExpressionCandidatesSkipsBelowThreshold 守端到端的 10 条门槛。
func TestSampleExpressionCandidatesSkipsBelowThreshold(t *testing.T) {
	rng := rand.New(rand.NewSource(1))

	nine := make([]*store.Expression, 9)
	for i := range nine {
		nine[i] = &store.Expression{
			ID: int64(i + 1), Situation: "情景" + string(rune('A'+i)),
			Style: "说法" + string(rune('A'+i)), UsedCount: i,
		}
	}
	if got := SampleExpressionCandidates(nine, rng); got != nil {
		t.Errorf("9 条候选应返回 nil（不注入），实际 %d 条", len(got))
	}

	ten := make([]*store.Expression, 10)
	for i := range ten {
		ten[i] = &store.Expression{
			ID: int64(i + 1), Situation: "情景" + string(rune('A'+i)),
			Style: "说法" + string(rune('A'+i)), UsedCount: i,
		}
	}
	got := SampleExpressionCandidates(ten, rng)
	if len(got) == 0 {
		t.Error("10 条候选应开始抽样，实际返回空")
	}
	// 抽样结果必须是候选的子集，且带 Situation/Style。
	for _, c := range got {
		if c.Situation == "" || c.Style == "" {
			t.Errorf("抽样结果缺字段: %+v", c)
		}
	}
}

// TestSampleExpressionCandidatesSkipsWhenAllFiltered 守「过滤后不足 10 条也不注入」。
//
// 这条很重要：如果候选里有一半是提示词示例，过滤后实际可用不足 10 条，
// 门槛应按**过滤后**的数量算（参考也是在过滤后的 all_candidates 上判 566 行）。
func TestSampleExpressionCandidatesSkipsWhenAllFiltered(t *testing.T) {
	rng := rand.New(rand.NewSource(1))

	// 10 条里 9 条是黑名单 → 过滤后 1 条 → 不注入。
	expressions := make([]*store.Expression, 10)
	for i := range expressions {
		style := "正常说法" + string(rune('A'+i))
		if i < 9 {
			style = "我嘞个xxxx"
		}
		expressions[i] = &store.Expression{
			ID: int64(i + 1), Situation: "情景", Style: style, UsedCount: 1,
		}
	}

	if got := SampleExpressionCandidates(expressions, rng); got != nil {
		t.Errorf("过滤后不足 10 条时应不注入，实际 %d 条", len(got))
	}
}

// TestMaxExpressionCandidatePool 守候选池上限被导出且合理。
func TestMaxExpressionCandidatePool(t *testing.T) {
	got := MaxExpressionCandidatePool()
	if got != maxExpressionCandidatePool {
		t.Errorf("MaxExpressionCandidatePool() = %d，期望 %d", got, maxExpressionCandidatePool)
	}
	if got < MinExpressionCandidates {
		t.Errorf("候选池 %d 小于门槛 %d —— 那样永远抽不到东西", got, MinExpressionCandidates)
	}
}

// TestFilterRenderedExpressions 守注入侧最终过滤的别名入口。
func TestFilterRenderedExpressions(t *testing.T) {
	lines := []string{
		"当「表示惊叹」时，可以「我嘞个xxxx」",
		"当「表示无语」时，可以「我嘞个去」",
	}
	got := FilterRenderedExpressions(lines)
	if len(got) != 1 {
		t.Fatalf("过滤后 %d 行，期望 1", len(got))
	}
	if got[0] != lines[1] {
		t.Errorf("留下的 = %q", got[0])
	}
}
