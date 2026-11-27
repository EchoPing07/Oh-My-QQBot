package emoji

// 本文件是「语义匹配选图 + 最近使用冷却」的实现。
//
// 逐条对应参考实现 refs/MaiBot（tag v1.4.8）：
//
//	refs/MaiBot/src/emoji_system/semantic_match.py:272  match_emoji_description  语义匹配入口
//	refs/MaiBot/src/emoji_system/semantic_match.py:42   _select_match            分数窗口 + softmax + 冷却加权抽样
//	refs/MaiBot/src/emoji_system/semantic_match.py:105  _score_matches           余弦相似度
//	refs/MaiBot/src/emoji_system/emoji_manager.py:838   get_emoji_for_emotion    无向量时的标签相似度路径
//	refs/MaiBot/src/emoji_system/emoji_manager.py:1294  _calculate_emotion_similarity_list  编辑距离相似度
//	refs/MaiBot/src/emoji_system/emoji_manager.py:685   update_emoji_usage_by_hash          记录使用
//	refs/MaiBot/src/emoji_system/emoji_manager.py:40    RECENT_EMOJI_WINDOW = 2
//
// 与参考实现的偏离（每条都写清「参考是什么 / 我们是什么 / 为什么」）：
//
//  1. 词条向量存内存而非 sqlite。参考把描述向量持久化在
//     data/emoji_semantic_index.sqlite3（semantic_match.py:29 / :119-155）。
//     我们存进程内缓存（selectState.vecCache）。理由：加持久化表要动
//     internal/store 的迁移，不在本次改动范围；向量是确定性函数，
//     重启后重算的代价只是首轮一次批量 embed。
//
//  2. 只有一个「情绪」轴。参考用 emoji_grouped_tags 提示词让 VLM 产出
//     emotion_tags + content_tags 两组标签（emoji_grouped_tags.prompt，
//     semantic_match.py:63-78 EmojiTags），分别建向量、两根轴取平均。
//     我们的库只有 description 一列（逗号分隔的情绪标签，来自
//     emoji_content_analysis 提示词），所以只有情绪轴。要做内容轴得先
//     改打标签提示词与表结构，超出本次范围。
//
//  3. 条数窗口在「选中时」入队。参考在发送成功后入队
//     （send_service.py:794-811 → emoji_manager.py:720）。我们的入队点在
//     Runtime，那次改动超出本次授权范围。后果：发送失败的那张也会占一格
//     冷却 —— 最坏是少一个候选，不会导致「只发同一张」。
//
//  4. 降级路径的接法。参考的 _calculate_emotion_similarity_list 被
//     get_emoji_for_emotion 用来取 top10 再**均匀**随机（emoji_manager.py:856-858）。
//     我们把这同一批相似度送进 selectMatch，让冷却窗口对「向量路径」与
//     「标签路径」一致。相似度公式本身逐字照抄，改的只是取样方式。

import (
	"context"
	"math"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/embedding"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// 选图常量，逐条照抄参考实现，改任何一个都会让行为和参考实现分叉。
const (
	// recentEmojiWindow 是「最近使用」条数窗口。
	// 抄自 emoji_manager.py:40 `RECENT_EMOJI_WINDOW = 2`。
	recentEmojiWindow = 2

	// cooldownSeconds 是时间冷却窗（秒）。
	// 抄自 semantic_match.py:35 `_COOLDOWN_SECONDS = 600.0`。
	cooldownSeconds = 600.0

	// recentUseWeight 是「刚发过」时保留的权重下限，**不是排除**。
	// 抄自 semantic_match.py:36 `_RECENT_USE_WEIGHT = 0.2`。
	recentUseWeight = 0.2

	// matchScoreWindow 是「算作同分」的分数跨度。
	// 抄自 semantic_match.py:37 `_MATCH_SCORE_WINDOW = 0.1`。
	matchScoreWindow = 0.1

	// matchTemperature 是 softmax 温度。
	// 抄自 semantic_match.py:38 `_MATCH_TEMPERATURE = 0.05`。
	matchTemperature = 0.05

	// matchCandidateLimit 是参与抽样的候选上限。
	// 抄自 semantic_match.py:39 `_MATCH_CANDIDATE_LIMIT = 10`。
	matchCandidateLimit = 10
)

// Pick 是一次选图结果。保留给包内使用与测试断言。
//
// 对外（agent 侧）暴露的是 PickEmoji 的三个基本类型返回值，
// 见 PickEmoji 的注释。
type Pick struct {
	// Hash 是内容哈希，全局唯一。
	Hash string
	// Path 是相对工作目录的文件路径。
	Path string
	// Description 是该表情包的情绪标签原文。
	Description string
}

// cachedVector 是一条描述向量及其来源，描述变了缓存就作废。
type cachedVector struct {
	description string
	vec         []float32
}

// selectState 是选图用的全部可变状态。
//
// 单独持一把锁而不是复用 Manager 的：选图在聊天热路径上，
// 后台打标签任务持有的锁不该和它互斥。
type selectState struct {
	mu   sync.Mutex
	rng  *rand.Rand
	now  func() time.Time
	seed int64

	// recent 是按发送顺序的最近哈希队列，长度上限 recentEmojiWindow。
	// 与参考实现一样：重复发送也占一格，最近一次使用重新开始冷却。
	recent []string

	// vecCache 是「描述 → 向量」的进程内缓存。
	vecCache map[string]cachedVector
	// vecModel 是缓存对应的 embedding 模型指纹（模型名 + 维度）。
	// 换了模型必须整体作废，否则不同空间的向量算余弦会得到无意义分数
	// （AGENTS.md 第 45 条）。
	vecModel string
	// vecWarming 标记后台预热是否在跑，避免每次选图都起一个 goroutine。
	vecWarming bool
}

func newSelectState() selectState {
	const seed = 1
	return selectState{
		rng:      rand.New(rand.NewSource(seed)),
		now:      time.Now,
		seed:     seed,
		vecCache: make(map[string]cachedVector),
	}
}

// PickEmoji 按情绪描述选一张表情包。
//
// emotion 为空表示「随便给一张」（show_emoji_list 这类探索场景），
// 此时不走打分，直接随机 —— 与参考实现 _cap_emoji_get_random 同义。
//
// 返回 ok=false 表示库是空的或全部不可用，调用方应静默跳过而不是报错。
//
// 返回三个基础类型而不是结构体：agent 侧把它当成一个最小接口来断言
// （见 agent.emojiPicker）。Go 的接口不认「字段一样」的两个结构体，
// 返回自定义类型会让跨包断言永远失败。
func (m *Manager) PickEmoji(ctx context.Context, emotion string) (hash, path, description string, ok bool) {
	p, ok := m.Pick(ctx, emotion)
	if !ok {
		return "", "", "", false
	}
	return p.Hash, p.Path, p.Description, true
}

// Pick 是 PickEmoji 的结构体版本，包内与测试用。
func (m *Manager) Pick(ctx context.Context, emotion string) (Pick, bool) {
	if m == nil || m.store == nil || !m.cfg.Get().Emoji.Enabled {
		return Pick{}, false
	}

	emotion = strings.TrimSpace(emotion)
	emojis, err := m.allEmojis(ctx)
	if err != nil {
		m.log.Warn("读取表情包库失败", "err", err)
		return Pick{}, false
	}
	if len(emojis) == 0 {
		return Pick{}, false
	}

	if emotion == "" {
		e := m.randomEmoji(emojis)
		if e == nil {
			return Pick{}, false
		}
		m.recordRecent(e.FileHash)
		return pickOf(e), true
	}

	scores := m.scores(ctx, emotion, emojis)
	if len(scores) == 0 {
		return Pick{}, false
	}
	chosen, ok := m.selectMatch(scores, emojis)
	if !ok {
		return Pick{}, false
	}
	m.recordRecent(chosen)
	e := emojis[chosen]
	if e == nil {
		return Pick{}, false
	}
	return pickOf(e), true
}

// scores 产出「哈希 → 相似度」。
//
// 优先走向量（参考实现 semantic_match.py 的做法）；
// 没有配置 embedding 模型，或向量还没预热完，就退回标签编辑距离
// （参考实现 emoji_manager.py:1294 的做法）。两条路都不会「功能失效」。
func (m *Manager) scores(ctx context.Context, emotion string, emojis map[string]*store.Emoji) map[string]float64 {
	if vectors, ok := m.vectorScores(ctx, emotion, emojis); ok {
		return vectors
	}
	return tagScores(emotion, emojis)
}

// vectorScores 用描述向量算余弦相似度。
//
// 返回 ok=false 表示「这次用不了向量」：没配模型、缓存还没暖完、
// 或嵌入调用失败。调用方据此降级，而不是报错。
func (m *Manager) vectorScores(ctx context.Context, emotion string, emojis map[string]*store.Emoji) (map[string]float64, bool) {
	if m.embed == nil || !m.embed.Enabled() {
		return nil, false
	}

	// 只有带描述的表情包能被语义检索。
	candidates := make(map[string]*store.Emoji, len(emojis))
	for hash, e := range emojis {
		if strings.TrimSpace(e.Description) != "" {
			candidates[hash] = e
		}
	}
	if len(candidates) == 0 {
		return nil, false
	}

	fingerprint := m.embedFingerprint()
	m.sel.mu.Lock()
	if m.sel.vecModel != fingerprint {
		// 换了模型/维度：旧向量属于另一个空间，必须整体作废。
		m.sel.vecCache = make(map[string]cachedVector)
		m.sel.vecModel = fingerprint
	}
	cached := make(map[string][]float32, len(candidates))
	missing := 0
	for hash, e := range candidates {
		if cv, ok := m.sel.vecCache[hash]; ok && cv.description == e.Description {
			cached[hash] = cv.vec
			continue
		}
		missing++
	}
	m.sel.mu.Unlock()

	// 有缺的条目时先在后台补齐，本次仍用标签路径 ——
	// 库可能几十上百张，同步嵌入会把这轮思考拖到超时。
	if missing > 0 {
		m.warmVectors(candidates)
		if len(cached) == 0 {
			return nil, false
		}
	}

	vecs, err := m.embed.Embed(ctx, []string{emotion})
	if err != nil || len(vecs) == 0 {
		m.log.Debug("情绪描述向量化失败，本次改用标签相似度", "err", err)
		return nil, false
	}

	out := make(map[string]float64, len(cached))
	for hash, vec := range cached {
		out[hash] = embedding.Cosine(vecs[0], vec)
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// warmVectors 在后台补齐缺失的描述向量。
//
// 失败只记日志：向量路径是「更好」，标签路径是「能跑」，
// 后者永远在，所以这里不需要重试逻辑。
func (m *Manager) warmVectors(candidates map[string]*store.Emoji) {
	m.sel.mu.Lock()
	if m.sel.vecWarming {
		m.sel.mu.Unlock()
		return
	}
	m.sel.vecWarming = true
	fingerprint := m.sel.vecModel
	m.sel.mu.Unlock()

	todo := make(map[string]*store.Emoji, len(candidates))
	m.sel.mu.Lock()
	for hash, e := range candidates {
		if cv, ok := m.sel.vecCache[hash]; ok && cv.description == e.Description {
			continue
		}
		todo[hash] = e
	}
	m.sel.mu.Unlock()

	if len(todo) == 0 {
		m.sel.mu.Lock()
		m.sel.vecWarming = false
		m.sel.mu.Unlock()
		return
	}

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer func() {
			m.sel.mu.Lock()
			m.sel.vecWarming = false
			m.sel.mu.Unlock()
		}()

		hashes := make([]string, 0, len(todo))
		texts := make([]string, 0, len(todo))
		for hash, e := range todo {
			hashes = append(hashes, hash)
			texts = append(texts, e.Description)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		vecs, err := m.embed.Embed(ctx, texts)
		if err != nil {
			m.log.Debug("表情包描述向量预热失败，选图继续用标签相似度", "err", err)
			return
		}
		if len(vecs) != len(hashes) {
			m.log.Debug("表情包向量预热返回条数不一致，丢弃本批",
				"want", len(hashes), "got", len(vecs))
			return
		}

		m.sel.mu.Lock()
		defer m.sel.mu.Unlock()
		if m.sel.vecModel != fingerprint {
			// 预热期间换了模型，这批向量作废。
			return
		}
		for i, hash := range hashes {
			if len(vecs[i]) == 0 {
				continue
			}
			m.sel.vecCache[hash] = cachedVector{description: todo[hash].Description, vec: vecs[i]}
		}
	}()
}

// embedFingerprint 返回「模型名 + 维度」的指纹。
//
// 维度未探明时返回的指纹里带 0，等首次 embed 之后维度已知，
// 指纹变化会让缓存作废一次并重算 —— 这是预期行为，不是抖动。
func (m *Manager) embedFingerprint() string {
	models := m.cfg.Get().ResolveModels(config.TaskEmbedding)
	name := ""
	if len(models) > 0 {
		name = models[0]
	}
	dim := 0
	if m.embed != nil {
		dim = m.embed.Dimension()
	}
	return name + "#" + strconv.Itoa(dim)
}

// selectMatch 在相近的高分候选里按权重抽样。
//
// 逐字对应 semantic_match.py:42-60：
//
//	ranked      = 分数前 10
//	candidates  = 与最高分相差 <= 0.1 的那些
//	recovery    = clamp((now - last_used) / 600, 0, 1)，从未用过 = 1
//	count_recovery = min(1, 距上次发出隔了几张 / 2)
//	cooldown    = 0.2 + 0.8 * min(recovery, count_recovery)
//	weight      = exp((score - best) / 0.05) * cooldown
//
// ⚠ 冷却**只降权重、不排除**。这是参考实现的原样设计，别当 bug 修掉：
// 对「刚发过的那张」权重是 0.2、其余是 1.0 —— 2 张同分的库里，
// 连发同一张仍有 0.2/(0.2+1.0) ≈ 1/6 的概率发生；库里候选越多
// 重复率越低（N 张时约 0.2/(N-1+0.2)）。想让重复率归零就得改参考实现
// 的语义，那是产品决策不是修 bug。
func (m *Manager) selectMatch(scores map[string]float64, emojis map[string]*store.Emoji) (string, bool) {
	if len(scores) == 0 {
		return "", false
	}

	// 先按哈希排序再按分数稳定排序：参考实现的并列项顺序取决于 dict
	// 插入顺序，Go map 没有顺序，用哈希排序把「并列怎么排」固定下来，
	// 否则同样的输入每次跑出不同的候选顺序，测试无法断言。
	keys := make([]string, 0, len(scores))
	for hash := range scores {
		keys = append(keys, hash)
	}
	sort.Strings(keys)
	sort.SliceStable(keys, func(i, j int) bool { return scores[keys[i]] > scores[keys[j]] })

	if len(keys) > matchCandidateLimit {
		keys = keys[:matchCandidateLimit]
	}
	best := scores[keys[0]]

	candidates := make([]string, 0, len(keys))
	for _, hash := range keys {
		if best-scores[hash] <= matchScoreWindow {
			candidates = append(candidates, hash)
		}
	}
	if len(candidates) == 0 {
		return "", false
	}
	if len(candidates) == 1 {
		return candidates[0], true
	}

	m.sel.mu.Lock()
	now := m.sel.now()
	recent := append([]string(nil), m.sel.recent...)
	rng := m.sel.rng
	m.sel.mu.Unlock()

	// 从旧到新覆盖：同一表情以最后一次发送为准（对应 Python 里
	// `{key: len(recent)-index-1 for index, key in enumerate(recent)}`）。
	sendsSinceUse := make(map[string]int, len(recent))
	for i, hash := range recent {
		sendsSinceUse[hash] = len(recent) - i - 1
	}

	weights := make([]float64, len(candidates))
	total := 0.0
	for i, hash := range candidates {
		e := emojis[hash]
		var lastUsed int64
		if e != nil {
			lastUsed = e.LastUsedAt
		}
		since, inRecent := sendsSinceUse[hash]
		cooldown := cooldownWeight(lastUsed, now, since, inRecent)

		w := math.Exp((scores[hash]-best)/matchTemperature) * cooldown
		weights[i] = w
		total += w
	}

	if total <= 0 {
		return candidates[0], true
	}

	target := rng.Float64() * total
	acc := 0.0
	for i, hash := range candidates {
		acc += weights[i]
		if target < acc {
			return hash, true
		}
	}
	return candidates[len(candidates)-1], true
}

// cooldownWeight 计算单个候选的冷却权重。
//
// 逐字对应 semantic_match.py:53-58：
//
//	recovery       = 1.0 if last_used is None else clamp((now-last_used)/600, 0, 1)
//	count_recovery = min(1, sends_since_use / 2)   # 不在最近窗口内时 sends_since_use = 2
//	weight         = 0.2 + 0.8 * min(recovery, count_recovery)
//
// inRecent=false 表示这张图不在最近发送队列里（从未发过，或已经滑出窗口），
// 此时 sends_since_use 按窗口长度计满 —— 对应 Python 里
// `sends_since_use.get(key, RECENT_EMOJI_WINDOW)` 的默认值。
//
// 单独抽成函数是为了能确定性地断言公式本身（见 select_test.go 的
// TestCooldownWeightFormula）；把它埋在内联循环里就只能做概率断言。
func cooldownWeight(lastUsedAt int64, now time.Time, since int, inRecent bool) float64 {
	recovery := 1.0
	if lastUsedAt > 0 {
		elapsed := now.Sub(time.Unix(lastUsedAt, 0)).Seconds()
		if elapsed < 0 {
			elapsed = 0
		}
		recovery = math.Min(1.0, elapsed/cooldownSeconds)
	}

	if !inRecent {
		since = recentEmojiWindow
	}
	countRecovery := math.Min(1.0, float64(since)/float64(recentEmojiWindow))

	// 时间与条数两个冷却取更严格的一项。
	return recentUseWeight + (1.0-recentUseWeight)*math.Min(recovery, countRecovery)
}

// recordRecent 把一次选中的哈希压进最近队列。
func (m *Manager) recordRecent(hash string) {
	if hash == "" {
		return
	}
	m.sel.mu.Lock()
	defer m.sel.mu.Unlock()

	m.sel.recent = append(m.sel.recent, hash)
	if len(m.sel.recent) > recentEmojiWindow {
		m.sel.recent = m.sel.recent[len(m.sel.recent)-recentEmojiWindow:]
	}
}

// RecentHashes 返回最近使用队列的快照（旧→新），供测试与排查用。
func (m *Manager) RecentHashes() []string {
	m.sel.mu.Lock()
	defer m.sel.mu.Unlock()
	return append([]string(nil), m.sel.recent...)
}

// allEmojis 取回整个库，按哈希索引。
//
// 选图必须对全库打分，而 EmojiRepo 没有 List，只有 Random。
// 用 Count + Random(全量) 取全集：Random 按 RANDOM() 排序，我们随后
// 按分数重排，所以返回顺序无所谓。加一个 List 需要动 internal/store，
// 不在本次改动范围。
func (m *Manager) allEmojis(ctx context.Context) (map[string]*store.Emoji, error) {
	n, err := m.store.Emojis().Count(ctx)
	if err != nil {
		return nil, err
	}
	if n <= 0 {
		return map[string]*store.Emoji{}, nil
	}
	list, err := m.store.Emojis().Random(ctx, int(n))
	if err != nil {
		return nil, err
	}
	out := make(map[string]*store.Emoji, len(list))
	for _, e := range list {
		if e.FileHash == "" || e.FilePath == "" {
			continue
		}
		out[e.FileHash] = e
	}
	return out, nil
}

// randomEmoji 从库里均匀取一张，用于「没给情绪词」的探索场景。
func (m *Manager) randomEmoji(emojis map[string]*store.Emoji) *store.Emoji {
	if len(emojis) == 0 {
		return nil
	}
	// 排序保证同样的库 + 同样的随机序列得到同样的结果，便于断言。
	keys := make([]string, 0, len(emojis))
	for hash := range emojis {
		keys = append(keys, hash)
	}
	sort.Strings(keys)

	m.sel.mu.Lock()
	rng := m.sel.rng
	m.sel.mu.Unlock()
	return emojis[keys[rng.Intn(len(keys))]]
}

func pickOf(e *store.Emoji) Pick {
	return Pick{Hash: e.FileHash, Path: e.FilePath, Description: e.Description}
}

// tagScores 用情绪标签的编辑距离相似度打分。
//
// 逐字照抄参考实现 emoji_manager.py:1294-1325
// `_calculate_emotion_similarity_list`：
//
//	normalized = 输入小写去空白
//	对每个表情包：取它每个标签与输入的距离相似度
//	              similarity = 1 - levenshtein / max(len(a), len(b))
//	              （max 分支避免「短标签 vs 长输入」把分母搞成 0）
//	该表情包的分数 = 其全部标签里的最大值
//
// 这是参考实现自己的降级路径（被 get_emoji_for_emotion 使用），
// 不是我们发明的平替。实测它对「模型填的情绪词」命中率不低，
// 因为我们的标签本来就是情绪词（emoji_content_analysis 提示词的产物），
// 词汇表重合度远高于 AGENTS 第 43 条那种「自然语言问题 vs 记忆原文」。
func tagScores(emotion string, emojis map[string]*store.Emoji) map[string]float64 {
	query := []rune(strings.ToLower(strings.TrimSpace(emotion)))
	if len(query) == 0 {
		return nil
	}

	out := make(map[string]float64, len(emojis))
	for hash, e := range emojis {
		best := math.Inf(-1)
		for _, tag := range splitTags(e.Description) {
			candidate := []rune(strings.ToLower(tag))
			if len(candidate) == 0 {
				continue
			}
			denom := len(query)
			if len(candidate) > denom {
				denom = len(candidate)
			}
			sim := 1 - float64(levenshtein(query, candidate))/float64(denom)
			if sim > best {
				best = sim
			}
		}
		if math.IsInf(best, -1) {
			continue
		}
		out[hash] = best
	}
	return out
}

// splitTags 按参考实现的同一组分隔符切分标签。
//
// 对应 emoji_manager.py:148 的正则 `[,，、;；\r\n\t]+`。
func splitTags(description string) []string {
	fields := strings.FieldsFunc(description, func(r rune) bool {
		switch r {
		case ',', '，', '、', ';', '；', '\r', '\n', '\t':
			return true
		}
		return false
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if t := strings.TrimSpace(f); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// levenshtein 计算两个 rune 切片的编辑距离。
//
// 只用于表情包标签（几个字），O(n*m) 的两行滚动数组足够；
// 不引入第三方库（AGENTS.md：不准引入新依赖）。
func levenshtein(a, b []rune) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}

	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := 0; j <= len(b); j++ {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = minInt(
				cur[j-1]+1,     // 插入
				prev[j]+1,      // 删除
				prev[j-1]+cost, // 替换/相同
			)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

func minInt(vals ...int) int {
	m := vals[0]
	for _, v := range vals[1:] {
		if v < m {
			m = v
		}
	}
	return m
}
