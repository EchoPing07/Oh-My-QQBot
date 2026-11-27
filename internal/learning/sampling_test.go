package learning

import (
	"math"
	"math/rand"
	"testing"
)

// TestComputeWeightsMatchesReference 逐条对照参考 _compute_weights
// （refs/MaiBot/src/learners/weighted_sampling.py:6-35）。
//
// 参考公式：
//
//	if max_count == min_count:  weights = [1.0] * len
//	else: weights[i] = 1.0 + (counts[i]-min)/(max-min) * 4.0   # 映射到 [1,5]
func TestComputeWeightsMatchesReference(t *testing.T) {
	cases := []struct {
		name       string
		population []WeightedItem
		want       []float64
	}{
		{
			name:       "空",
			population: nil,
			want:       nil,
		},
		{
			name:       "全部相同 → 全 1",
			population: []WeightedItem{{ID: 1, Count: 3}, {ID: 2, Count: 3}, {ID: 3, Count: 3}},
			want:       []float64{1, 1, 1},
		},
		{
			// min=1, max=5 → 1,2,3,4,5
			name: "线性映射到 1..5",
			population: []WeightedItem{
				{ID: 1, Count: 1}, {ID: 2, Count: 2}, {ID: 3, Count: 3},
				{ID: 4, Count: 4}, {ID: 5, Count: 5},
			},
			want: []float64{1, 2, 3, 4, 5},
		},
		{
			// min=2, max=10：2→1, 6→3, 10→5
			name: "区间不从 1 开始",
			population: []WeightedItem{
				{ID: 1, Count: 2}, {ID: 2, Count: 6}, {ID: 3, Count: 10},
			},
			want: []float64{1, 3, 5},
		},
		{
			// 参考 `item.get("count", 1)`：缺失按 1。我们的 int 零值分不清，
			// 选择保留 0（与「键存在且为 0」一致）；全 0 时 min==max → 全 1。
			name:       "全 0 → 全 1",
			population: []WeightedItem{{ID: 1}, {ID: 2}},
			want:       []float64{1, 1},
		},
		{
			// 参考 `max(count_value, 0.0)`：负值钳到 0。
			name:       "负值钳到 0",
			population: []WeightedItem{{ID: 1, Count: -5}, {ID: 2, Count: 0}, {ID: 3, Count: 10}},
			want:       []float64{1, 1, 5},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeWeights(tc.population)
			if len(got) != len(tc.want) {
				t.Fatalf("权重条数 = %d，期望 %d（%v）", len(got), len(tc.want), got)
			}
			for i := range tc.want {
				if math.Abs(got[i]-tc.want[i]) > 1e-9 {
					t.Errorf("第 %d 个权重 = %v，期望 %v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestWeightedSampleReturnsAllWhenPopulationSmall 守参考的
// `if len(population) <= k: return population.copy()`。
func TestWeightedSampleReturnsAllWhenPopulationSmall(t *testing.T) {
	pop := []WeightedItem{{ID: 1, Count: 1}, {ID: 2, Count: 9}}
	got := WeightedSample(pop, 5, rand.New(rand.NewSource(1)))
	if len(got) != 2 {
		t.Fatalf("期望返回全量 2 条，实际 %d", len(got))
	}
	// 顺序不变（参考是 population.copy()）。
	if got[0].ID != 1 || got[1].ID != 2 {
		t.Errorf("顺序被改动了: %v", got)
	}
}

// TestWeightedSampleNoDuplicates 守「抽 k 个不重复」。
func TestWeightedSampleNoDuplicates(t *testing.T) {
	pop := make([]WeightedItem, 20)
	for i := range pop {
		pop[i] = WeightedItem{ID: int64(i + 1), Count: i + 1}
	}

	got := WeightedSample(pop, 5, rand.New(rand.NewSource(42)))
	if len(got) != 5 {
		t.Fatalf("抽到 %d 条，期望 5", len(got))
	}
	seen := map[int64]struct{}{}
	for _, it := range got {
		if _, dup := seen[it.ID]; dup {
			t.Errorf("抽到了重复的 ID %d", it.ID)
		}
		seen[it.ID] = struct{}{}
	}
}

// TestWeightedSampleFavorsHighCount 守「count 越高越容易被抽到」。
//
// 用统计断言而不是单次断言：参考是概率抽样，单次结果没有意义。
// 样本量取 2000 次，高权重条目（count=100）的命中率应显著高于
// 低权重条目（count=1）。按公式权重是 5:1，所以期望约 5 倍。
func TestWeightedSampleFavorsHighCount(t *testing.T) {
	// 池子要大于 k，否则会走「返回全量」分支。
	pop := []WeightedItem{
		{ID: 1, Count: 1},
		{ID: 2, Count: 100},
		{ID: 3, Count: 50},
		{ID: 4, Count: 1},
	}
	rng := rand.New(rand.NewSource(7))

	const rounds = 2000
	hits := map[int64]int{}
	for i := 0; i < rounds; i++ {
		got := WeightedSample(pop, 1, rng)
		if len(got) != 1 {
			t.Fatalf("第 %d 轮抽到 %d 条", i, len(got))
		}
		hits[got[0].ID]++
	}

	// ID=2（count=100，权重 5）应远多于 ID=1（count=1，权重 1）。
	if hits[2] <= hits[1] {
		t.Errorf("高 count 条目被抽到的次数 = %d，低 count = %d，期望高 count 更多", hits[2], hits[1])
	}
	// 权重比理论是 5:1，允许较宽的容差（抽样噪声 + 每轮重算权重）。
	ratio := float64(hits[2]) / float64(hits[1]+1)
	if ratio < 2.0 {
		t.Errorf("命中比 = %.2f，期望 >= 2（权重理论比约 5:1）", ratio)
	}
}

// TestWeightedSampleIsDeterministicWithSeed 守「注入的 rng 决定结果」。
//
// 抽样必须可复现，否则「同一批候选两次选出不同结果」这类问题
// 无法在测试里断言。函数里刻意不调全局 rand。
func TestWeightedSampleIsDeterministicWithSeed(t *testing.T) {
	pop := make([]WeightedItem, 15)
	for i := range pop {
		pop[i] = WeightedItem{ID: int64(i), Count: i + 1}
	}

	a := WeightedSample(pop, 5, rand.New(rand.NewSource(99)))
	b := WeightedSample(pop, 5, rand.New(rand.NewSource(99)))
	if len(a) != len(b) {
		t.Fatalf("两次条数不同: %d vs %d", len(a), len(b))
	}
	for i := range a {
		if a[i].ID != b[i].ID {
			t.Errorf("第 %d 条不同: %d vs %d（同种子应该一致）", i, a[i].ID, b[i].ID)
		}
	}
}

// TestWeightedSampleEdgeCases 覆盖空输入、k<=0。
func TestWeightedSampleEdgeCases(t *testing.T) {
	if got := WeightedSample(nil, 5, rand.New(rand.NewSource(1))); got != nil {
		t.Errorf("空池应返回 nil，实际 %v", got)
	}
	pop := []WeightedItem{{ID: 1}}
	if got := WeightedSample(pop, 0, rand.New(rand.NewSource(1))); got != nil {
		t.Errorf("k=0 应返回 nil，实际 %v", got)
	}
	if got := WeightedSample(pop, -1, rand.New(rand.NewSource(1))); got != nil {
		t.Errorf("k<0 应返回 nil，实际 %v", got)
	}
	// rng 为 nil 时不能 panic（内部建一个固定种子的）。
	if got := WeightedSample(make([]WeightedItem, 10), 3, nil); len(got) != 3 {
		t.Errorf("rng=nil 时应正常工作，实际 %d 条", len(got))
	}
}

// TestMinExpressionCandidatesMatchesReference 守门槛 = 10。
//
// 抄自 maisaka_expression_selector.py:566 `if len(all_candidates) < 10: return ...`
func TestMinExpressionCandidatesMatchesReference(t *testing.T) {
	if MinExpressionCandidates != 10 {
		t.Errorf("MinExpressionCandidates = %d，期望 10（照抄参考）", MinExpressionCandidates)
	}
}

// TestSampleExpressionsSkipsBelowThreshold 守「候选不足 10 条一条都不注入」。
//
// 这是参考的明确行为，也是我们原来缺的：库小的时候把仅有的 1~2 条
// 当「说话习惯」注入，反而会把机器人的语气往一个奇怪的方向拽。
func TestSampleExpressionsSkipsBelowThreshold(t *testing.T) {
	rng := rand.New(rand.NewSource(1))

	// 9 条：应返回空。
	nine := make([]WeightedItem, 9)
	for i := range nine {
		nine[i] = WeightedItem{ID: int64(i + 1), Count: i + 1}
	}
	if got := SampleExpressions(nine, rng); got != nil {
		t.Errorf("9 条候选应返回 nil，实际 %d 条", len(got))
	}

	// 0 条、空：也应返回空。
	if got := SampleExpressions(nil, rng); got != nil {
		t.Errorf("空候选应返回 nil，实际 %v", got)
	}

	// 刚好 10 条：应该开始抽。
	ten := make([]WeightedItem, 10)
	for i := range ten {
		ten[i] = WeightedItem{ID: int64(i + 1), Count: i + 1}
	}
	if got := SampleExpressions(ten, rng); len(got) == 0 {
		t.Error("10 条候选应该开始抽样，实际返回空")
	}
}

// TestSampleExpressionsMergesTwoRounds 守两轮抽样合并去重
// （maisaka_expression_selector.py:119-136）。
//
// 两轮：先 count>1 抽 5 条（且要够 10 条），再全量抽 5 条，合并去重。
// 所以结果条数应在 5..10 之间。
func TestSampleExpressionsMergesTwoRounds(t *testing.T) {
	rng := rand.New(rand.NewSource(3))

	// 20 条候选，其中 12 条 count>1（够 10 条门槛，两轮都会跑）。
	all := make([]WeightedItem, 20)
	for i := range all {
		count := 1
		if i < 12 {
			count = i + 2 // 2..13
		}
		all[i] = WeightedItem{ID: int64(i + 1), Count: count}
	}

	got := SampleExpressions(all, rng)
	if len(got) < 5 || len(got) > 10 {
		t.Fatalf("结果条数 = %d，期望在 5..10 之间（两轮各 5 条，去重后合并）", len(got))
	}

	// 不能有重复 ID。
	seen := map[int64]struct{}{}
	for _, it := range got {
		if _, dup := seen[it.ID]; dup {
			t.Errorf("结果里有重复 ID %d", it.ID)
		}
		seen[it.ID] = struct{}{}
	}
}

// TestSampleExpressionsHighCountRoundNeedsTen 守参考那个容易看漏的条件：
// **高频候选自己也要够 10 条**才跑第一轮（:120-124 的 `len(high_count) >= 10`）。
//
// 候选 10 条但只有 3 条 count>1 时：第一轮跳过，只剩第二轮 5 条。
func TestSampleExpressionsHighCountRoundNeedsTen(t *testing.T) {
	rng := rand.New(rand.NewSource(5))

	all := make([]WeightedItem, 10)
	for i := range all {
		count := 1
		if i < 3 {
			count = 9 // 只有 3 条高频
		}
		all[i] = WeightedItem{ID: int64(i + 1), Count: count}
	}

	got := SampleExpressions(all, rng)
	// 第二轮抽 5 条（min(len(all),5)），第一轮跳过。
	if len(got) != 5 {
		t.Fatalf("结果条数 = %d，期望 5（第一轮因高频候选不足 10 条被跳过）", len(got))
	}
}
