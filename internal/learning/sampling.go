package learning

// 本文件是表达方式的加权抽样，逐字移植参考实现。
//
// 参考：
//   - refs/MaiBot/src/learners/weighted_sampling.py:6-35 `_compute_weights`
//     （count 线性映射到 [1,5] 权重）
//   - 同文件 `weighted_sample`（有放回地逐个抽：每抽一个就重算一次权重）
//   - refs/MaiBot/src/chat/replyer/maisaka_expression_selector.py:115-136
//     `_sample_legacy_expression_candidates`（两轮抽样合并去重）
//   - 同文件 :565-568（候选 < 10 直接跳过，不注入）
//
// 为什么要加权抽样而不是「按 used_count 升序取前 N」：
// 参考的语义是「越常被学到（count 越高）越常用」，也就是**常用优先**；
// 我们原来的 `ORDER BY used_count ASC` 恰好相反（少用优先轮转）。
// 两者的可见差别：表达库稳定后，参考会反复用那几条「口头禅」，
// 我们会一直轮换 —— 后者听起来更僵，也不像真人。
//
// 权重源：`expressions.count`（同一 situation+style 被**学到**多少次），
// 由 migration 0012 加列、`SaveExpression` 的冲突分支 `count = count + 1` 维护。
//
// 曾经用 used_count（被**用过**多少次）当权重源，那是刻意的折中（当时没有 count 列）。
// 两者方向看起来一致，但机制不同：used_count 会被注入侧的回写反向影响，
// 形成「用得越多权重越高 → 更常被选 → 涨得更快」的正反馈 ——
// 那条增长曲线反映的是**我们自己的选择历史**，不是群里的语言事实。
// count 才是「这个说法在群里反复出现」的直接证据。

import (
	"math/rand"
	"strings"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// MinExpressionCandidates 是注入表达的最小候选门槛。
//
// 抄自 maisaka_expression_selector.py:566 `if len(all_candidates) < 10: return ...`
// —— 候选不足 10 条时参考直接跳过，一条都不注入。
//
// 为什么不擅自把 10 调小：参考的理由是「样本太少时抽出来的不是习惯，
// 只是巧合」。我们库里初期通常存不到 10 条，那样就一条都不注入 ——
// 这是**正确**的行为，不是缺陷：3 条表达被当成「你的说话习惯」
// 反复注入，反而会把机器人的语气往一个奇怪的方向拽。
const MinExpressionCandidates = 10

// maxWeightedSamplePerRound 是每一轮抽样的条数。
//
// 抄自 maisaka_expression_selector.py:121-122 的 `min(len(...), 5)`：
// 轮次抽 5 条，两轮合计最多 10 条候选池，最终由 MAX_SELECTED_EXPRESSIONS 再截。
const maxWeightedSamplePerRound = 5

// WeightedItem 是加权抽样的输入项。
//
// Count 是权重源（见文件头的偏离说明）。参考的 item 是 dict，
// 这里用一个最小结构体，避免把 map 传来传去丢类型。
type WeightedItem struct {
	// ID 用于两轮抽样后去重（参考用 expression.id）。
	ID int64
	// Count 是权重源，<=0 时按 1 处理（对齐参考 `item.get("count", 1)`）。
	Count int
}

// ComputeWeights 按参考 `_compute_weights` 计算权重。
//
// 逐行对应：
//
//	counts = [max(float(item.get("count", 1)), 0.0) for item in population]
//	min_count, max_count = min(counts), max(counts)
//	if max_count == min_count:  weights = [1.0] * len
//	else: weights = [1.0 + (c - min) / (max - min) * 4.0 for c in counts]
//
// 即线性映射到 [1,5]：最多的那条权重是 5，最少的那条是 1，
// 而不是「按绝对次数放大」—— 全库都是 1 次时所有条目权重相同。
func ComputeWeights(population []WeightedItem) []float64 {
	if len(population) == 0 {
		return nil
	}

	counts := make([]float64, len(population))
	for i, it := range population {
		c := float64(it.Count)
		if c < 0 {
			// 参考 `max(count_value, 0.0)`：负值钳到 0。
			c = 0
		}
		// 注意：参考的 `item.get("count", 1)` 是「键缺失才取 1」，
		// 键存在且为 0 时它保留 0。Go 的 int 零值分不清这两种，
		// 这里选择保留 0（与「键存在」的路径一致），
		// 因为我们的权重源是库里的 used_count，它恒存在。
		// 全库都是 0 时 min==max，权重统一为 1，结论与取 1 相同。
		counts[i] = c
	}

	minCount, maxCount := counts[0], counts[0]
	for _, c := range counts[1:] {
		if c < minCount {
			minCount = c
		}
		if c > maxCount {
			maxCount = c
		}
	}

	weights := make([]float64, len(counts))
	if maxCount == minCount {
		for i := range weights {
			weights[i] = 1.0
		}
		return weights
	}
	for i, c := range counts {
		normalized := (c - minCount) / (maxCount - minCount)
		weights[i] = 1.0 + normalized*4.0
	}
	return weights
}

// WeightedSample 从 population 里有放回地抽 k 个不重复条目。
//
// 逐行对应参考 `weighted_sample`：
//   - population 为空或 k<=0 → 空
//   - len(population) <= k → 直接返回全量（顺序不变）
//   - 否则逐个抽：**每抽一个就重算一次权重**（剩余集合的 min/max 会变），
//     用累计权重 + 均匀阈值定位，抽到即从副本里移除
//   - total_weight <= 0 时回退均匀随机（参考的容错分支）
//
// rng 由调用方注入（agent 侧用包级随机源，测试用固定种子）：
// 函数里不调 rand.Float64() 全局函数，否则测试无法确定性断言。
func WeightedSample(population []WeightedItem, k int, rng *rand.Rand) []WeightedItem {
	if len(population) == 0 || k <= 0 {
		return nil
	}
	if rng == nil {
		rng = rand.New(rand.NewSource(1))
	}
	if len(population) <= k {
		out := make([]WeightedItem, len(population))
		copy(out, population)
		return out
	}

	populationCopy := make([]WeightedItem, len(population))
	copy(populationCopy, population)

	selected := make([]WeightedItem, 0, k)
	for i := 0; i < k && len(populationCopy) > 0; i++ {
		weights := ComputeWeights(populationCopy)
		total := 0.0
		for _, w := range weights {
			total += w
		}
		if total <= 0 {
			// 参考的容错分支：回退到均匀随机。
			idx := rng.Intn(len(populationCopy))
			selected = append(selected, populationCopy[idx])
			populationCopy = append(populationCopy[:idx], populationCopy[idx+1:]...)
			continue
		}

		threshold := rng.Float64() * total
		cumulative := 0.0
		picked := -1
		for idx, w := range weights {
			cumulative += w
			if threshold <= cumulative {
				picked = idx
				break
			}
		}
		if picked < 0 {
			// 浮点累计可能差最后一点点，兜到最后一条（参考靠 <= 保证必中，
			// 这里只是防御，避免 picked=-1 时静默少抽一条）。
			picked = len(populationCopy) - 1
		}
		selected = append(selected, populationCopy[picked])
		populationCopy = append(populationCopy[:picked], populationCopy[picked+1:]...)
	}
	return selected
}

// SampleExpressions 是两轮抽样的入口，逐字对应
// maisaka_expression_selector.py:115-136 `_sample_legacy_expression_candidates`：
//
//	if len(all_candidates) < 10: return []
//	high_count = [item for item in all if item.count > 1]
//	selected_high = weighted_sample(high_count, min(len(high_count), 5)) if len(high_count) >= 10 else []
//	selected_random = weighted_sample(all, min(len(all), 5))
//	合并 selected_high + selected_random，按 id 去重
//
// 注意那个 `len(high_count) >= 10` 的门槛：**高频候选自己也要够 10 条才抽**。
// 这不是笔误 —— 参考对两轮分别设了同一个门槛，都是 10。
//
// 返回空切片表示「候选不足，不要注入」。
func SampleExpressions(all []WeightedItem, rng *rand.Rand) []WeightedItem {
	if len(all) < MinExpressionCandidates {
		return nil
	}

	highCount := make([]WeightedItem, 0, len(all))
	for _, it := range all {
		if it.Count > 1 {
			highCount = append(highCount, it)
		}
	}

	var selectedHigh []WeightedItem
	if len(highCount) >= MinExpressionCandidates {
		selectedHigh = WeightedSample(highCount, minInt2(len(highCount), maxWeightedSamplePerRound), rng)
	}
	selectedRandom := WeightedSample(all, minInt2(len(all), maxWeightedSamplePerRound), rng)

	out := make([]WeightedItem, 0, len(selectedHigh)+len(selectedRandom))
	seen := make(map[int64]struct{}, len(selectedHigh)+len(selectedRandom))
	for _, it := range append(append([]WeightedItem{}, selectedHigh...), selectedRandom...) {
		if _, dup := seen[it.ID]; dup {
			continue
		}
		seen[it.ID] = struct{}{}
		out = append(out, it)
	}
	return out
}

func minInt2(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// maxExpressionCandidatePool 是取候选时的读取上限。
//
// 参考 `_load_all_expression_candidates` 一次把该会话（含全局档）的
// **全部**表达读出来再抽样，没有上限。我们必须有：store 的
// ListExpressions 带 LIMIT，而我们又不能改它。
//
// 200 的依据：MAX_SELECTED_EXPRESSIONS=5、两轮各抽 5 条，
// 池子到 200 时加权分布已经很稳定；再多对结果几乎没有影响，
// 而每次 Planner 请求都读一遍 200 行并不便宜（这是热路径）。
// TODO(config): 待接线 learning.expression_candidate_pool（默认 200）。
const maxExpressionCandidatePool = 200

// ExpressionCandidate 是一条可用于注入的表达（含原始文本）。
type ExpressionCandidate struct {
	ID        int64
	Situation string
	Style     string
	// Weight 是加权抽样的权重源（= used_count，见文件头的偏离说明）。
	Weight int
}

// BuildExpressionCandidates 把库里的表达转成候选，并做注入前的过滤。
//
// 顺序照抄参考 `_load_all_expression_candidates`（maisaka_expression_selector.py:74-113）：
//
//	normalized_style = normalize_expression_style_for_learning(str(style or ""))
//	if not situation or not normalized_style or is_prompt_example_expression_style(normalized_style):
//	    continue
//
// 也就是说：**加载候选时就把提示词示例泄漏的那几条剔掉**。
// 我们对应地在这里做注入前过滤（入库前的过滤在 Learner.filterExpressions）——
// 参考同样两处都做，因为老数据只靠注入侧兜得住。
//
// 同时把「使用」前缀规范化掉：即便入库时漏了（历史数据），注入时也不能
// 把「使用 我嘞个去」读成正文。
func BuildExpressionCandidates(expressions []*store.Expression) []ExpressionCandidate {
	if len(expressions) == 0 {
		return nil
	}
	out := make([]ExpressionCandidate, 0, len(expressions))
	for _, e := range expressions {
		if e == nil {
			continue
		}
		situation := strings.TrimSpace(e.Situation)
		style := normalizeStyle(e.Style)
		if situation == "" || style == "" {
			continue
		}
		if IsPromptExampleStyle(style) {
			continue
		}
		out = append(out, ExpressionCandidate{
			ID:        e.ID,
			Situation: situation,
			Style:     style,
			// 权重源是 count（学过多少次），不是 used_count（用过多少次）。
			//
			// 参考 weighted_sampling.py:6-35 的语义是「在群里反复出现的说法
			// 更可能是习惯用语」，所以按学到次数加权。
			// 用 used_count 会形成正反馈：用得越多权重越高 → 更常被选 → 涨得更快，
			// 而那只是「我们自己的选择历史」，不是群里的语言事实。
			Weight:    e.Count,
		})
	}
	return out
}

// SampleExpressionCandidates 是「取候选 → 加权抽样」的一步式入口。
//
// 行为逐条对应参考 select_for_reply 的快速档（maisaka_expression_selector.py:565-580）：
//
//	all_candidates = 该会话（含全局）的全部表达
//	if len(all_candidates) < 10:  直接跳过，一条都不注入
//	candidates = _sample_legacy_expression_candidates(all_candidates)
//	if not candidates: 跳过
//
// 返回空切片表示「不要注入」。
//
// 接线点（internal/agent 已有文件不可改，见最终回复）：
// `runtime.go` 的 buildExpressionHabits（约 1454 行）应改为：
//
//	raw, _ := r.store.Memory().ListExpressions(ctx, r.sessionID, learning.MaxExpressionCandidatePool())
//	cands := learning.SampleExpressionCandidates(learning.BuildExpressionCandidates(raw), rng)
//	// 然后用 cands 里的 Situation/Style 走 formatExpression
//
// 注意 §3.12 的权重源问题：store.ListExpressions 的 SQL 是
// `ORDER BY used_count ASC, RANDOM() LIMIT ?` —— 取的是**最少用**的那批。
// 加权抽样要的是「全池」，所以接线时还必须把那个 LIMIT 放大
// （建议加一个 store 侧方法 ListExpressionPool(ctx, sessionID, limit)，
// 不带 ORDER BY），否则抽样的样本本身就是偏的。
func SampleExpressionCandidates(expressions []*store.Expression, rng *rand.Rand) []ExpressionCandidate {
	candidates := BuildExpressionCandidates(expressions)
	if len(candidates) < MinExpressionCandidates {
		// 参考 :566 的 `if len(all_candidates) < 10: return 空`
		return nil
	}

	items := make([]WeightedItem, len(candidates))
	for i, c := range candidates {
		items[i] = WeightedItem{ID: c.ID, Count: c.Weight}
	}

	sampled := SampleExpressions(items, rng)
	if len(sampled) == 0 {
		return nil
	}

	byID := make(map[int64]ExpressionCandidate, len(candidates))
	for _, c := range candidates {
		byID[c.ID] = c
	}
	out := make([]ExpressionCandidate, 0, len(sampled))
	for _, it := range sampled {
		if c, ok := byID[it.ID]; ok {
			out = append(out, c)
		}
	}
	return out
}

// MaxExpressionCandidatePool 暴露候选池上限给调用方（拼 ListExpressions 的 limit）。
func MaxExpressionCandidatePool() int { return maxExpressionCandidatePool }

// FilterRenderedExpressions 是注入侧的最终一道：
// 从「已经渲染好、即将拼进提示词」的表达行里剔掉提示词示例泄漏。
//
// 与 FilterPromptExampleStyles 是同一个逻辑的两个入口：
// 后者接 []string（渲染后的行），这个函数名更贴近调用点的语义。
// 保留两个名字而不是一个，是因为 agent 侧的调用位置在
// buildExpressionHabits（拼文本）之后 —— 那里只有 []string。
func FilterRenderedExpressions(lines []string) []string {
	return FilterPromptExampleStyles(lines)
}
