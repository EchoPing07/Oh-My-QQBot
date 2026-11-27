package emoji

// 本文件证明「语义匹配 + 最近使用冷却」真的生效。
//
// 测试原则（AGENTS.md 第 2 条）：断言正向路径，不只是「没报错」。
//   - 冷却：连续选两次必须选到不同的图（并且是**指定**的那张，不是碰巧）
//   - 冷却不排除：硬排除会让「连发 20 次 0 重复」，参考实现是降权，
//     所以这里反过来断言「必须出现重复」，两条一起才能把
//     「降权」与「硬排除」分开
//   - 语义匹配：给定标签，必须选中分数最高的那张

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// seedEmoji 往库里塞一张表情包。
func seedEmoji(t *testing.T, db *store.DB, hash, description string, lastUsed time.Time) {
	t.Helper()
	var used int64
	if !lastUsed.IsZero() {
		used = lastUsed.Unix()
	}
	if _, err := db.Emojis().Save(context.Background(), &store.Emoji{
		FileHash:    hash,
		FilePath:    "data/emoji/" + hash + ".png",
		Description: description,
		LastUsedAt:  used,
		CreatedAt:   time.Now().Unix(),
	}); err != nil {
		t.Fatalf("写入表情包 %s 失败: %v", hash, err)
	}
}

// markUsed 把库里的 last_used_at 改成指定时刻。
//
// 必须落到库里而不是只改内存：冷却的时间维度读的是 DB 的 last_used_at
// （对齐参考实现 MaiEmoji.last_used_time 由 update_emoji_usage 写库）。
func markUsed(t *testing.T, db *store.DB, hash string, at time.Time) {
	t.Helper()
	e, err := db.Emojis().GetByHash(context.Background(), hash)
	if err != nil || e == nil {
		t.Fatalf("查表情包 %s 失败: %v", hash, err)
	}
	if err := db.Emojis().MarkUsed(context.Background(), e.ID, at); err != nil {
		t.Fatalf("标记使用失败: %v", err)
	}
}

// TestCooldownWeightFormula 直接对照参考实现的权重公式。
//
// 参考实现 semantic_match.py:53-58：
//
//	recovery       = 1.0 if last_used is None else clamp((now-last_used)/600, 0, 1)
//	count_recovery = min(1, sends_since_use / 2)   # 不在最近窗口内时取窗口长度 2
//	weight         = 0.2 + 0.8 * min(recovery, count_recovery)
//
// 这是整个冷却机制的公式级断言：确定性，不依赖抽样。
func TestCooldownWeightFormula(t *testing.T) {
	// 固定到整秒：now.Unix() 会截掉纳秒，若用 time.Now() 则
	// now.Add(-300s).Unix() 的实际间隔是 300.xxx 秒，recovery 会算出 0.500x，
	// 断言就变成在测截断误差而不是公式。
	now := time.Unix(1_700_000_000, 0)

	cases := []struct {
		name     string
		lastUsed int64 // 0 = 从未用过
		since    int   // 距上次发出隔了几张
		inRecent bool
		want     float64
	}{
		// 从未用过：recovery=1，count=1（不在窗口内按 2 计满）→ 1.0。
		{"从未用过", 0, 0, false, 1.0},
		// 刚发过：时间恢复 0、条数恢复 0 → 被压到下限 0.2。
		{"刚发过", now.Unix(), 0, true, 0.2},
		// 时间恢复 1.0（600 秒前），但条数恢复 0（刚发过）→ 取严格项 0.2。
		// 这一条最能说明「两个冷却取更严格的一项」：
		// 只在 10 分钟前发过一次、但那是最近一张，仍然要被压住。
		{"10分钟前发过但刚发过同一张", now.Add(-600 * time.Second).Unix(), 0, true, 0.2},
		// 条数恢复 0.5（隔了 1 张），时间恢复满 → 0.2+0.8*0.5 = 0.6。
		{"隔1张且冷却已满", now.Add(-600 * time.Second).Unix(), 1, true, 0.6},
		// 条数恢复满（不在窗口），时间恢复 0.5（300 秒）→ min=0.5 → 0.6。
		{"5分钟前用过且已滑出窗口", now.Add(-300 * time.Second).Unix(), 0, false, 0.6},
		// 时间恢复 0.5、条数恢复 0.5 → 0.6（两者相等时取谁都一样）。
		{"两个冷却都半满", now.Add(-300 * time.Second).Unix(), 1, true, 0.6},
		// 未来时间（时钟回拨）夹到 0，不能出现负权重。
		{"时钟回拨", now.Add(time.Hour).Unix(), 0, true, 0.2},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := cooldownWeight(c.lastUsed, now, c.since, c.inRecent)
			if math.Abs(got-c.want) > 1e-9 {
				t.Errorf("cooldownWeight = %.6f，期望 %.6f", got, c.want)
			}
		})
	}
}

// TestCooldownPreventsHabituation 是这个 bug 的正向证明。
//
// 真实状态：8 张同标签的表情包，库里只有 1 张是「刚发过」的，
// 其余 7 张在冷却窗外。参考实现的权重是 0.2 : 1.0×7，
// 重复率从「无冷却的 1/8 = 12.5%」降到 0.2/(0.2+7) ≈ 2.8%。
//
// 这是用户报的那个问题的本质：改造前是按 usage_count 排序命中一张就永远发它
// （重复率接近 100%）；现在重复率降了一个数量级。
//
// ⚠ 必须用可控时钟：参考实现的时间恢复是 (now-last_used)/600 秒，
// 如果 300 次循环在几毫秒内跑完，8 张图会全部变成「刚用过」，
// 权重全塌到 0.2 下限，退化成均匀随机（重复率 12.5%）——
// 那测到的是「毫秒级突发」，不是真实聊天节奏。真实节奏是分钟级。
func TestCooldownPreventsHabituation(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	const (
		n = 8
		// 每轮推进 3 分钟：模拟「每 3 分钟发一个表情」的真实节奏。
		// 8 张图轮一圈是 24 分钟，远超 600 秒冷却窗，
		// 所以每张图再次成为候选时冷却都已完全恢复。
		step = 180 * time.Second
	)

	// 时钟从 1 小时前开始，让所有图的初始 last_used 都在冷却窗外。
	clock := time.Now().Add(-time.Hour).Truncate(time.Second)
	m.sel.mu.Lock()
	m.sel.now = func() time.Time { return clock }
	m.sel.rng = rand.New(rand.NewSource(7))
	m.sel.mu.Unlock()

	hashes := make([]string, 0, n)
	for i := 0; i < n; i++ {
		hash := fmt.Sprintf("img%d", i)
		seedEmoji(t, db, hash, "无语", clock.Add(-2*time.Hour))
		hashes = append(hashes, hash)
	}
	_ = hashes

	var last string
	repeats := 0
	total := 0
	for i := 0; i < 300; i++ {
		clock = clock.Add(step)
		pick, ok := m.Pick(ctx, "无语")
		if !ok {
			t.Fatalf("第 %d 次选图失败", i+1)
		}
		if last != "" {
			total++
			if pick.Hash == last {
				repeats++
			}
		}
		last = pick.Hash

		// 模拟真实发送：只把刚选中的那张的时间戳推到「现在」。
		markUsed(t, db, pick.Hash, clock)
	}

	rate := float64(repeats) / float64(total)
	// 无冷却基线 = 1/8 = 0.125。权重比 0.2 : 7.0 给出约 0.028。
	// 阈值取 0.08：能把「冷却没接线」（≈0.125）判红，
	// 又给随机波动留足余量。
	if rate > 0.08 {
		t.Errorf("连发重复率 = %.3f（%d/%d），期望 < 0.08。"+
			"无冷却基线是 0.125 —— 冷却窗口可能没接线", rate, repeats, total)
	}
	// 同时必须真的出现过重复：证明不是硬排除。
	if repeats == 0 {
		t.Error("300 次里 0 次重复：冷却被实现成了硬排除，与参考实现的「降权到 0.2」不符")
	}
	t.Logf("连发重复率 %.3f（%d/%d），无冷却基线 0.125，参考实现理论值约 0.028",
		rate, repeats, total)
}

// TestCooldownDegeneratesForTinyLibrary 如实记录参考实现在极小库上的退化。
//
// 这不是 bug 而是参考实现的固有性质：权重是 0.2 + 0.8*min(时间恢复, 条数恢复)，
// 若所有候选都是「刚刚用过」，时间恢复全 ≈0 ⇒ 权重全被压到下限 0.2。
// 2 张图时退化成均匀随机（重复率 50%），与「无冷却」没有区别。
//
// 为什么照样要测：这条守住「我们与参考实现一致」。
// 哪天有人把公式改成「硬排除」或「只按时间衰减」，这里会红。
// 同时它也是给后来人的路标：想彻底消掉极小库上的连续重复，
// 得改参考实现的语义，那是产品决策，不是修 bug。
func TestCooldownDegeneratesForTinyLibrary(t *testing.T) {
	// 固定整秒，避免纳秒截断让 recovery 变成 0.000x 而断言失败。
	now := time.Unix(1_700_000_000, 0)
	// 两张都是「刚刚发过」：时间恢复 = 0 ⇒ 权重都是下限 0.2。
	a := cooldownWeight(now.Unix(), now, 1, true)
	b := cooldownWeight(now.Unix(), now, 0, true)
	if math.Abs(a-0.2) > 1e-9 || math.Abs(b-0.2) > 1e-9 {
		t.Fatalf("两张都刚用过时权重应都是 0.2，实际 a=%.4f b=%.4f", a, b)
	}
	repeatRate := b / (a + b)
	if math.Abs(repeatRate-0.5) > 1e-9 {
		t.Errorf("退化后的重复率 = %.3f，期望 0.5（均匀随机）", repeatRate)
	}
}

// TestCooldownIsWeightNotExclusion 是反向对照。
//
// 参考实现对「刚发过」的那张是**降权到 0.2**，不是排除（semantic_match.py:58）。
// 硬排除会让重复率变成 0，而那是与参考实现相反的行为。
// 这条测试断言「必须出现重复」—— 它和 TestCooldownPreventsHabituation 一起，
// 才能把「照抄降权」与「自作聪明改成硬排除」区分开。
//
// 用可控时钟 + 每轮推进 3 分钟，复刻真实聊天节奏。
// 不用「毫秒内连发 200 次」——那会让所有图都变成刚用过，
// 权重全塌到 0.2，测到的是退化而非降权（详见
// TestCooldownDegeneratesForTinyLibrary）。
func TestCooldownIsWeightNotExclusion(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	clock := time.Now().Add(-time.Hour).Truncate(time.Second)
	m.sel.mu.Lock()
	m.sel.now = func() time.Time { return clock }
	m.sel.rng = rand.New(rand.NewSource(13))
	m.sel.mu.Unlock()

	const n = 5
	for i := 0; i < n; i++ {
		seedEmoji(t, db, fmt.Sprintf("w%d", i), "开心", clock.Add(-2*time.Hour))
	}

	var last string
	repeats := 0
	total := 0
	for i := 0; i < 400; i++ {
		clock = clock.Add(180 * time.Second)
		pick, ok := m.Pick(ctx, "开心")
		if !ok {
			t.Fatalf("第 %d 次选图失败", i+1)
		}
		if last != "" {
			total++
			if pick.Hash == last {
				repeats++
			}
		}
		last = pick.Hash
		markUsed(t, db, pick.Hash, clock)
	}

	// 5 张候选、权重 0.2 : 1.0×4 ⇒ 单次重复概率约 0.048 ⇒ 400 次约 19 次。
	// 硬排除会得到 0。断言「至少 5 次」留足余量。
	if repeats < 5 {
		t.Errorf("400 次里只重复了 %d 次：冷却可能被实现成了硬排除，"+
			"与参考实现（降权到 0.2，重复率约 4.8%%）不符", repeats)
	}
	t.Logf("重复 %d/%d 次（约 %.1f%%），参考实现降权预期的约 4.8%%",
		repeats, total, 100*float64(repeats)/float64(total))
}

// TestCooldownUsesTimeWindow 验证时间维度真的被读到。
//
// 构造：两张同标签（分数相同），一张「11 分钟前用过」（冷却已满），
// 另一张「刚用过」。参考实现的 recovery = clamp(dt/600, 0, 1)，
// 所以前者的时间权重是 1.0、后者是 0。
//
// ⚠ 用可控时钟：如果这里用 time.Now()，300 次循环在毫秒内跑完，
// 两次 markUsed(now) 的时间差会被误当成「刚用过」，两者都塌到 0.2。
func TestCooldownUsesTimeWindow(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	clock := time.Now().Truncate(time.Second)
	m.sel.mu.Lock()
	m.sel.now = func() time.Time { return clock }
	m.sel.rng = rand.New(rand.NewSource(11))
	m.sel.mu.Unlock()

	seedEmoji(t, db, "eeee", "嘲讽", time.Time{})
	seedEmoji(t, db, "ffff", "嘲讽", time.Time{})

	// 每轮都重置成同一个时间格局：eeee 在窗外、ffff 刚用过。
	// 这样观察的是「单次选择」的稳态分布，不受上一轮选择污染。
	pickedRecent := 0
	for i := 0; i < 400; i++ {
		markUsed(t, db, "eeee", clock.Add(-11*time.Minute))
		markUsed(t, db, "ffff", clock)

		pick, ok := m.Pick(ctx, "嘲讽")
		if !ok {
			t.Fatalf("第 %d 次选图失败", i+1)
		}
		if pick.Hash == "ffff" {
			pickedRecent++
		}
		// 清掉最近队列，让条数维度不干扰本轮（只观察时间维度）。
		m.sel.mu.Lock()
		m.sel.recent = nil
		m.sel.mu.Unlock()
	}

	// ffff 权重 = 0.2 + 0.8*min(0, 1) = 0.2；eeee = 0.2+0.8*min(1,1) = 1.0。
	// 期望 ffff 被选中约 0.2/1.2 = 16.7% ≈ 67/400。
	rate := float64(pickedRecent) / 400
	// 若时间窗被忽略（两者都 1.0），rate 会是 0.5。
	if rate > 0.30 {
		t.Errorf("刚用过的图被选了 %d/400 次（%.1f%%），期望约 16.7%%。"+
			"时间冷却窗没生效（忽略时间窗时会是 50%%）", pickedRecent, rate*100)
	}
	t.Logf("刚用过的图被选中 %.1f%%（参考实现理论值 16.7%%）", rate*100)
}

// TestRecentWindowKeepsOnlyN 验证条数窗长度就是 RECENT_EMOJI_WINDOW=2。
func TestRecentWindowKeepsOnlyN(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		seedEmoji(t, db, fmt.Sprintf("h%d", i), "乐", time.Time{})
	}

	for i := 0; i < 10; i++ {
		if _, ok := m.Pick(ctx, "乐"); !ok {
			t.Fatalf("第 %d 次选图失败", i+1)
		}
	}

	recent := m.RecentHashes()
	if len(recent) != recentEmojiWindow {
		t.Errorf("最近队列长度 = %d，期望 %d（对齐 RECENT_EMOJI_WINDOW=2）",
			len(recent), recentEmojiWindow)
	}
}

// TestSemanticMatchPicksBestTag 验证语义匹配真的按标签选。
//
// 这张库里有 3 张图，只有一张的标签与查询高度贴合。
// 断言：选中的必须是那张（编辑距离 0 的那张是「精确匹配」）。
//
// 注意这里走的是标签降级路径（测试没配 embedding 模型），
// 而语义匹配的主路径是向量 —— 那条路径用
// TestSemanticMatchViaEmbedding 单独覆盖。
func TestSemanticMatchPicksBestTag(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	seedEmoji(t, db, "exact", "开心", time.Time{})
	seedEmoji(t, db, "near", "开心果", time.Time{})
	seedEmoji(t, db, "far", "悲伤", time.Time{})

	for i := 0; i < 20; i++ {
		pick, ok := m.Pick(ctx, "开心")
		if !ok {
			t.Fatalf("第 %d 次选图失败", i+1)
		}
		// 「开心」与 exact 的相似度是 1.0，与 near 是 0.666（3/4? 见下），
		// 分数窗口是 0.1 —— 差距足够大，near/far 不该进候选。
		if pick.Hash != "exact" {
			t.Fatalf("第 %d 次选中 %q（%q），期望 exact（相似度最高的那张）",
				i+1, pick.Hash, pick.Description)
		}
	}
}

// TestTagScoresLevenshtein 逐条对照参考实现的相似度公式。
//
// 参考实现 emoji_manager.py:1314-1317：
//
//	1 - Levenshtein.distance(a, b) / max(len(a), len(b))
//
// 这里直接测 tagScores，不经过抽样，所以是确定性的。
func TestTagScoresLevenshtein(t *testing.T) {
	emojis := map[string]*store.Emoji{
		"same":   {FileHash: "same", Description: "开心"},
		"prefix": {FileHash: "prefix", Description: "开心大笑"},
		"half":   {FileHash: "half", Description: "开"},
		"nope":   {FileHash: "nope", Description: "悲伤"},
	}

	got := tagScores("开心", emojis)

	// 「开心」vs「开心」→ 距离 0，相似度 1。
	if v := got["same"]; v != 1.0 {
		t.Errorf("同词相似度 = %v，期望 1.0", v)
	}
	// 「开心」vs「开心大笑」→ 多两个字，距离 2，分母 max(2,4)=4 → 0.5。
	if v := got["prefix"]; v != 0.5 {
		t.Errorf("前缀相似度 = %v，期望 0.5（1 - 2/4）", v)
	}
	// 「开心」vs「开」→ 少一个字，距离 1，分母 max(2,1)=2 → 0.5。
	if v := got["half"]; v != 0.5 {
		t.Errorf("单字相似度 = %v，期望 0.5（1 - 1/2）", v)
	}
	// 「开心」vs「悲伤」→ 两个字都不同，距离 2，分母 2 → 0。
	if v := got["nope"]; v != 0.0 {
		t.Errorf("无关词相似度 = %v，期望 0.0", v)
	}
}

// TestTagScoresTakesMaxAcrossTags 验证「一个表情包多标签取最大值」。
//
// 参考实现 emoji_manager.py:1324 `max(emotion_similarities)`。
func TestTagScoresTakesMaxAcrossTags(t *testing.T) {
	emojis := map[string]*store.Emoji{
		"multi": {FileHash: "multi", Description: "悲伤，开心，愤怒"},
	}
	got := tagScores("开心", emojis)
	if v := got["multi"]; v != 1.0 {
		t.Errorf("多标签相似度 = %v，期望 1.0（应取三个标签里的最大值，不是平均值）", v)
	}
}

// TestSplitTagsUsesReferenceSeparators 验证分隔符与参考实现一致。
//
// 参考实现 emoji_manager.py:148 的正则 `[,，、;；\r\n\t]+`。
func TestSplitTagsUsesReferenceSeparators(t *testing.T) {
	got := splitTags("开心，大笑、嘲讽;无语；生气\n 抓狂\t乐")
	want := []string{"开心", "大笑", "嘲讽", "无语", "生气", "抓狂", "乐"}
	if len(got) != len(want) {
		t.Fatalf("切出 %d 个标签 %v，期望 %d 个 %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 个标签 = %q，期望 %q", i, got[i], want[i])
		}
	}

	// 半角逗号与空格不该被当成标签。
	if empty := splitTags("，、；,;  "); len(empty) != 0 {
		t.Errorf("纯分隔符应切出 0 个标签，实际 %v", empty)
	}
}

// TestSelectMatchSoftmaxWindow 直接测 selectMatch 的打分规则。
//
// 参考实现 semantic_match.py:46-48：
//
//	ranked     = 分数前 10
//	candidates = 与最高分相差 <= 0.1 的那些
//
// 断言：差距 > 0.1 的候选**永远**不会被选中。
func TestSelectMatchSoftmaxWindow(t *testing.T) {
	m, _, _ := newTestManager(t, nil)

	emojis := map[string]*store.Emoji{
		"best": {FileHash: "best"},
		"near": {FileHash: "near"}, // 差距 0.05，在窗口内
		"far":  {FileHash: "far"},  // 差距 0.5，在窗口外
	}
	scores := map[string]float64{
		"best": 0.90,
		"near": 0.85,
		"far":  0.40,
	}

	hits := map[string]int{}
	for i := 0; i < 200; i++ {
		got, ok := m.selectMatch(scores, emojis)
		if !ok {
			t.Fatal("selectMatch 应返回结果")
		}
		hits[got]++
	}

	if hits["far"] != 0 {
		t.Errorf("差距 0.5 的候选被选中 %d 次，分数窗口（0.1）没生效", hits["far"])
	}
	if hits["best"] == 0 || hits["near"] == 0 {
		t.Errorf("窗口内的两个候选都该有机会，实际 best=%d near=%d", hits["best"], hits["near"])
	}
}

// TestSelectMatchSingleCandidate 验证只有一张图时不会崩也不会空转。
//
// 这是「单张库」的边界：没有冷却对比对象，必须照常返回那一张。
func TestSelectMatchSingleCandidate(t *testing.T) {
	m, _, _ := newTestManager(t, nil)
	emojis := map[string]*store.Emoji{"only": {FileHash: "only"}}
	scores := map[string]float64{"only": 0.7}

	got, ok := m.selectMatch(scores, emojis)
	if !ok || got != "only" {
		t.Fatalf("单张库应返回 only，实际 %q / %v", got, ok)
	}

	// 空输入不 panic。
	if _, ok := m.selectMatch(nil, emojis); ok {
		t.Error("空分数表应返回 false")
	}
}

// TestPickEmptyLibraryDoesNotPanic 覆盖空库。
func TestPickEmptyLibraryDoesNotPanic(t *testing.T) {
	m, _, _ := newTestManager(t, nil)
	ctx := context.Background()

	if _, ok := m.Pick(ctx, "开心"); ok {
		t.Error("空库应返回 false")
	}
	if _, ok := m.Pick(ctx, ""); ok {
		t.Error("空库 + 空情绪应返回 false")
	}
	// 空库不该污染最近队列。
	if got := m.RecentHashes(); len(got) != 0 {
		t.Errorf("空库选图后最近队列应为空，实际 %v", got)
	}
}

// TestPickSingleImageLibrary 覆盖单张库：每次都必须返回那一张。
func TestPickSingleImageLibrary(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()
	seedEmoji(t, db, "only", "无语", time.Time{})

	for i := 0; i < 5; i++ {
		pick, ok := m.Pick(ctx, "无语")
		if !ok {
			t.Fatalf("第 %d 次选图失败", i+1)
		}
		if pick.Hash != "only" {
			t.Errorf("单张库应返回 only，实际 %q", pick.Hash)
		}
		if pick.Path == "" {
			t.Error("Path 不该为空（runtime 要靠它读文件）")
		}
	}
}

// TestPickDisabledReturnsFalse 验证总开关关闭时不选图。
func TestPickDisabledReturnsFalse(t *testing.T) {
	m, db, _ := newTestManager(t, func(cfg *config.Config) {
		cfg.Emoji.Enabled = false
	})
	seedEmoji(t, db, "x", "无语", time.Time{})

	if _, ok := m.Pick(context.Background(), "无语"); ok {
		t.Error("总开关关闭时不该选图")
	}
}

// TestPickEmptyEmotionIsRandom 验证「没给情绪词」时随机取，且仍然记冷却。
func TestPickEmptyEmotionIsRandom(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()
	seedEmoji(t, db, "r1", "无语", time.Time{})
	seedEmoji(t, db, "r2", "开心", time.Time{})

	pick, ok := m.Pick(ctx, "  ")
	if !ok {
		t.Fatal("空情绪应随机取一张，不该失败")
	}
	if pick.Hash != "r1" && pick.Hash != "r2" {
		t.Errorf("返回了库里不存在的哈希 %q", pick.Hash)
	}
	if got := m.RecentHashes(); len(got) != 1 || got[0] != pick.Hash {
		t.Errorf("随机路径也该记冷却，最近队列 = %v，期望 [%s]", got, pick.Hash)
	}
}

// TestPickEmojiReturnsPrimitives 守 agent 侧的接口匹配。
//
// agent.emojiPicker 要求签名是
// `PickEmoji(ctx, emotion) (hash, path, description string, ok bool)`。
// 哪天有人把它改成返回结构体，跨包断言会静默失败，
// 表现是「表情包功能突然全部不工作」—— 所以在这里钉死。
func TestPickEmojiReturnsPrimitives(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	seedEmoji(t, db, "prim", "无语", time.Time{})

	hash, path, desc, ok := m.PickEmoji(context.Background(), "无语")
	if !ok {
		t.Fatal("应选中一张")
	}
	if hash != "prim" {
		t.Errorf("hash = %q，期望 prim", hash)
	}
	if path == "" {
		t.Error("path 不该为空")
	}
	if desc != "无语" {
		t.Errorf("desc = %q，期望 无语", desc)
	}

	// 空库必须返回四个零值 + false。
	m2, _, _ := newTestManager(t, nil)
	h2, p2, d2, ok2 := m2.PickEmoji(context.Background(), "无语")
	if ok2 || h2 != "" || p2 != "" || d2 != "" {
		t.Errorf("空库应返回全零值 + false，实际 %q %q %q %v", h2, p2, d2, ok2)
	}
}

// TestDeterministicRNG 验证固定种子下结果可复现。
//
// 抽样测试要能断言分布，就必须先让随机序列可控。
// 这里把 rng 换成一个确定种子，验证两次相同输入得到相同输出。
func TestDeterministicRNG(t *testing.T) {
	run := func() []string {
		m, db, _ := newTestManager(t, nil)
		ctx := context.Background()
		for i := 0; i < 4; i++ {
			seedEmoji(t, db, fmt.Sprintf("d%d", i), "乐", time.Time{})
		}
		m.sel.rng = rand.New(rand.NewSource(42))

		out := make([]string, 0, 10)
		for i := 0; i < 10; i++ {
			pick, ok := m.Pick(ctx, "乐")
			if !ok {
				t.Fatalf("第 %d 次选图失败", i+1)
			}
			out = append(out, pick.Hash)
		}
		return out
	}

	a := run()
	b := run()
	if len(a) != len(b) {
		t.Fatalf("两次运行长度不同：%d vs %d", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("同种子下第 %d 次结果不同：%q vs %q", i, a[i], b[i])
		}
	}
}
