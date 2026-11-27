package gate

import (
	"math/rand"
	"testing"
)

// TestSampleViewBoundaries 守两个端点：0 永不放行、1 永远放行。
//
// 这两个边界不是数学细节，是行为契约：
//   - freq=0 → 必须永不放行（对齐 scheduler.py:111-113 的静默分支）
//   - freq=1 → 必须永远放行（对齐 scheduling.py:43 的 min(1.0, f)）
//
// 用固定种子的 rng 而不是多次跑碰运气，这样失败可复现。
func TestSampleViewBoundaries(t *testing.T) {
	r := rand.New(rand.NewSource(1))

	for i := 0; i < 100; i++ {
		if _, ok := SampleView(0, r); ok {
			t.Fatalf("frequency=0 时不该放行（第 %d 次）", i)
		}
		if _, ok := SampleView(1, r); !ok {
			t.Fatalf("frequency=1 时必须放行（第 %d 次）", i)
		}
		// 超过 1 也要夹到 1。
		if _, ok := SampleView(2.5, r); !ok {
			t.Fatalf("frequency>1 时也必须放行（第 %d 次）", i)
		}
	}
}

// TestSampleViewProbability 验证命中率真的等于 frequency。
//
// 参考实现 scheduling.py:44 是 `random.random() < probability`。
// 如果谁把它写成 `<=` 或忘了夹取，命中率会偏；只有统计量能抓到。
func TestSampleViewProbability(t *testing.T) {
	const trials = 200000

	cases := []struct{ freq, want float64 }{
		{0.1, 0.1},
		{0.25, 0.25},
		{0.5, 0.5},
		{0.9, 0.9},
	}
	for _, c := range cases {
		r := rand.New(rand.NewSource(42))
		hits := 0
		for i := 0; i < trials; i++ {
			if _, ok := SampleView(c.freq, r); ok {
				hits++
			}
		}
		got := float64(hits) / float64(trials)
		// 200000 次下标准差约 0.0011，留 4 倍余量。
		if diff := got - c.want; diff > 0.005 || diff < -0.005 {
			t.Errorf("frequency=%.2f 命中率 = %.4f，期望 %.2f（偏差 %.4f）",
				c.freq, got, c.want, diff)
		}
	}
}

// TestRoundBudgetAllowance 验证额度公式。
//
// 对齐 scheduling.py:103：`allowance = ceil(frequency * MAX_INTERNAL_ROUNDS)`。
// 逐点对照，因为 ceil 的边界最容易写错（写成 round 或 floor 都不会报错）。
func TestRoundBudgetAllowance(t *testing.T) {
	cases := []struct {
		freq float64
		want int
	}{
		{0.07, 2}, // ceil(1.12) = 2
		{0.1, 2},  // ceil(1.6) = 2
		{0.5, 8},  // ceil(8) = 8
		{0.25, 4}, // ceil(4) = 4
		{1.0, 16}, // ceil(16) = 16
		{2.0, 16}, // 夹到 1 后 ceil(16) = 16
		{0, 0},    // ceil(0) = 0
	}
	for _, c := range cases {
		var b RoundBudget
		b.StartTurn(c.freq)
		if got := b.Allowance(); got != c.want {
			t.Errorf("frequency=%.2f 额度 = %d，期望 %d", c.freq, got, c.want)
		}
	}
}

// TestRoundBudgetDebtAccumulates 验证欠债累积。
//
// 参考实现 README 的例子：频率 0.07 → 额度 2 轮，连续完成 5 轮后欠 3 轮。
func TestRoundBudgetDebtAccumulates(t *testing.T) {
	var b RoundBudget
	b.StartTurn(0.07)
	if b.Allowance() != 2 {
		t.Fatalf("额度 = %d，期望 2", b.Allowance())
	}
	for i := 0; i < 5; i++ {
		b.RecordRun()
	}
	if b.Debt() != 3 {
		t.Errorf("连续 5 轮后欠债 = %d，期望 3", b.Debt())
	}
}

// TestRoundBudgetPayDebt 验证还债。
func TestRoundBudgetPayDebt(t *testing.T) {
	var b RoundBudget
	b.StartTurn(0.07)
	for i := 0; i < 3; i++ {
		b.RecordRun()
	}
	if b.Debt() != 1 {
		t.Fatalf("欠债 = %d，期望 1", b.Debt())
	}
	if !b.TryPayDebt() {
		t.Error("有欠债时 TryPayDebt 应返回 true")
	}
	if b.Debt() != 0 {
		t.Errorf("还债后欠债 = %d，期望 0", b.Debt())
	}
	if b.TryPayDebt() {
		t.Error("没欠债时 TryPayDebt 应返回 false")
	}
}

// TestRoundBudgetAllowsTimedWakeup 守「欠债期间不许定时唤醒」。
//
// 对齐 scheduling.py:37-39。漏了这条，欠债机制会被 wait 绕过：
// 模型想太久 → 欠债 → 但它 wait 一下就能再来一轮，欠债等于不存在。
func TestRoundBudgetAllowsTimedWakeup(t *testing.T) {
	var b RoundBudget
	b.StartTurn(0.07)
	if !b.AllowsTimedWakeup() {
		t.Error("没欠债时应允许定时唤醒")
	}
	b.RecordRun()
	b.RecordRun()
	b.RecordRun() // 第 3 轮超额，欠 1
	if b.Debt() == 0 {
		t.Fatal("构造失败：应该有欠债")
	}
	if b.AllowsTimedWakeup() {
		t.Error("有欠债时不该允许定时唤醒")
	}
}

// TestRoundBudgetMaxRounds 验证低频群的轮次上限切换。
//
// 对齐 scheduling.py:104：`frequency < 0.5` → 8，否则 16。
// 边界取 < 而不是 <=：0.5 分到 16 那一档。
func TestRoundBudgetMaxRounds(t *testing.T) {
	var b RoundBudget
	cases := []struct {
		freq float64
		want int
	}{
		{0.1, LowFrequencyRoundLimit},
		{0.49, LowFrequencyRoundLimit},
		{0.5, MaxInternalRounds},
		{1.0, MaxInternalRounds},
	}
	for _, c := range cases {
		if got := b.MaxRounds(c.freq); got != c.want {
			t.Errorf("frequency=%.2f 轮次上限 = %d，期望 %d", c.freq, got, c.want)
		}
	}
}

// TestRoundBudgetStartTurnResets 守「换回合要清零」。
func TestRoundBudgetStartTurnResets(t *testing.T) {
	var b RoundBudget
	b.StartTurn(0.07)
	for i := 0; i < 5; i++ {
		b.RecordRun()
	}
	before := b.Debt()
	if before == 0 {
		t.Fatal("构造失败")
	}
	b.StartTurn(0.07)
	if b.Completed() != 0 {
		t.Errorf("新回合完成轮数 = %d，期望 0", b.Completed())
	}
	// 欠债**不该**被新回合清零：它跨回合存在才有意义。
	if b.Debt() != before {
		t.Errorf("新回合不该清掉欠债：前=%d 后=%d", before, b.Debt())
	}
}
