package agent

// 本文件实现「黑话参考」的机械匹配注入。
//
// 逐字对应参考实现 refs/MaiBot/src/maisaka/jargon_context_matcher.py：
//
//	:24   MAX_JARGON_REFERENCE_MATCHES = 10
//	:68-104  build_jargon_reference_message（构造参考消息）
//	:107-115 extract_jargon_reference_contents（已注入去重）
//	:349-362 _calculate_match_score（打分）
//	:365-403 match_jargons_for_context（主匹配循环 + 排序 + 截断）
//
// 头文案 `_JARGON_REFERENCE_HEADER`（:37）逐字照抄：
//
//	以下释义来自当前上下文中部分词汇的猜测含义，仅作理解聊天语境的参考，不一定为真，需要根据情景理解：
//
// 为什么这条注入价值最高（P0）：4/8/25/100 四档阈值推断出来的含义，
// 在此之前**没有任何消费者** —— internal/agent 与 internal/tool 里
// grep `jargon` 零命中，Meaning 只有 WebUI 列表会读。
// 也就是说模型从来不知道自己学过的那些词是什么意思。
//
// 与参考的偏离（必须写清）：
//
//  1. 高频词加权不做。参考 _calculate_match_score 里 `high_frequency_score`
//     占 1000+ 量级，来自一张独立的 HighFrequencyTerm 表（:265-300），
//     我们**没有**高频词统计这套东西。所以打分退化成
//     `candidate_count - first_message_index*0.01`，两项语义与参考完全相同。
//     影响：排序时不考虑「这个词在本群很常用」，只看「被学到过多少次」
//     与「首次出现得多早」。没有高频词表时参考本身也是这个退化成形态。
//
//  2. 会话作用域用 context 列而非 session_id_dict。见
//     internal/learning/jargon_candidate.go 的说明。
//
//  3. 去重按「本轮已注入的 content」而不是「历史里的黑话参考消息反解」。
//     参考 :86-89 用 excluded_contents 从历史 message 里正则反解已注入的词，
//     我们没有那种消息对象（注入点还没接线），所以只在单轮内去重。
//     接上 PlannerInjections 之后应改为跨轮去重，否则同一个词每轮都会重复注入。
//
// 调用位置（internal/agent 已存在的文件不可改，见最终回复）：
//
//	runtime.go:buildExpressionHabits 附近（约 1446 行）旁边加一个
//	buildJargonInjection()，返回 BuildJargonInjection(...) 的结果，
//	塞进 PlannerInjections 的新字段 Jargons；loop.go:168-175 的
//	PlannerInjections 构造处一并填上。位置与 Profiles 同区
//	（历史之后、当前时间之前）。

import (
	"sort"
	"strings"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/learning"
)

const (
	// MaxJargonReferenceMatches 是一次注入的黑话条数上限。
	// 抄自 jargon_context_matcher.py:24 `MAX_JARGON_REFERENCE_MATCHES = 10`。
	MaxJargonReferenceMatches = 10

	// jargonReferenceHeader 是黑话参考块的头文案。
	// 抄自 jargon_context_matcher.py:37 `_JARGON_REFERENCE_HEADER`，一字不改。
	jargonReferenceHeader = "以下释义来自当前上下文中部分词汇的猜测含义，仅作理解聊天语境的参考，不一定为真，需要根据情景理解："
)

// jargonMatch 是一条命中的黑话，字段与参考 _JargonMatch（:45-55）对应，
// 只保留我们有数据来源的那几个。
type jargonMatch struct {
	content string
	meaning string
	score   float64
	// firstMessageIndex 是首次命中的用户消息下标，用于加罚分与并列排序。
	firstMessageIndex int
	jargonCount       int
}

// BuildJargonInjection 按本轮最近聊天文本构造黑话参考块。
//
// recentText 是「本轮其他用户的发言」拼成的文本。参考侧的对应物是
// `_extract_other_user_texts`（:365-403）：只取 source_kind=="user" 的消息、
// 排除机器人自己、按 message_id 去重，再逐条文本做子串匹配。
//
// 我们没有「消息对象列表」这一层（调用方只有文本），所以这里按行切分
// 近似「一条消息一行」：调用方应把每条用户消息拼成一行再传进来。
// 匹配用的是「规范化后的整段文本包含词条」，与逐条匹配等价 ——
// 子串匹配与消息边界无关，唯一的差别是 firstMessageIndex 的精度：
// 逐行累积时它是「第几行」，整段时恒为 0。为了保住这个罚分项，
// 这里按 `\n` 切并逐行匹配，取**首次**命中的行号。
//
// 返回空串表示没有可注入的内容（调用方应跳过注入，不要塞空消息 ——
// 部分服务端对空 content 直接 400）。
func BuildJargonInjection(recentText string, items []JargonCandidate) string {
	matches := matchJargons(recentText, items)
	if len(matches) == 0 {
		return ""
	}

	lines := make([]string, 0, len(matches)+1)
	lines = append(lines, jargonReferenceHeader)
	for _, mt := range matches {
		// 格式逐字照抄参考 :95-96 `f"{match.content}：{match.meaning}"`
		// （中文全角冒号）。
		lines = append(lines, mt.content+"："+mt.meaning)
	}
	return "【黑话参考】\n" + strings.Join(lines, "\n")
}

// JargonCandidate 是 agent 侧使用的黑话候选。
//
// 与 learning.JargonCandidate 是两个类型，**故意不共用**：
// 这层薄拷贝让 agent 与 learning 之间只靠这个文件耦合，
// 将来 learning 改字段不会顺着编译错误传导到整个 agent 包。
// 转换用 ToLearningCandidates / fromLearningCandidates 两个函数。
type JargonCandidate struct {
	Content string
	Meaning string
	Count   int
}

// JargonItemsFromLearning 把 learning 侧的候选转成 agent 侧的。
func JargonItemsFromLearning(items []learning.JargonCandidate) []JargonCandidate {
	if len(items) == 0 {
		return nil
	}
	out := make([]JargonCandidate, 0, len(items))
	for _, it := range items {
		out = append(out, JargonCandidate{
			Content: it.Content,
			Meaning: it.Meaning,
			Count:   it.Count,
		})
	}
	return out
}

// matchJargons 是 match_jargons_for_context（:349-362）的移植。
//
// 步骤：
//  1. 没有用户文本或没有候选 → 空
//  2. 逐条用户文本（按行）→ 逐条候选 → 规范化后子串匹配
//  3. 每个 content 只记第一次命中（参考 `matches_by_content` 字典，:380-382）
//  4. 打分：candidate_count - first_message_index*0.01
//  5. 排序键 (-score, first_message_index, -len(content), content) 后取前 limit
func matchJargons(recentText string, items []JargonCandidate) []jargonMatch {
	lines := userTextLines(recentText)
	if len(lines) == 0 {
		return nil
	}

	// 候选先规范化，避免在双层循环里反复做同样的字符串处理。
	type candidate struct {
		content string
		meaning string
		count   int
		key     string
	}
	candidates := make([]candidate, 0, len(items))
	for _, it := range items {
		content := strings.TrimSpace(it.Content)
		meaning := strings.TrimSpace(it.Meaning)
		if content == "" || meaning == "" {
			continue
		}
		candidates = append(candidates, candidate{
			content: content,
			meaning: meaning,
			count:   it.Count,
			key:     normalizeMatchText(content),
		})
	}
	if len(candidates) == 0 {
		return nil
	}

	matchesByContent := make(map[string]jargonMatch, len(candidates))
	for idx, line := range lines {
		normalized := normalizeMatchText(line)
		if normalized == "" {
			continue
		}
		for _, c := range candidates {
			if c.key == "" {
				continue
			}
			if _, dup := matchesByContent[c.key]; dup {
				// 已经命中过：保留首次命中（参考 :382 `content_key in matches_by_content`）。
				continue
			}
			if !strings.Contains(normalized, c.key) {
				continue
			}
			matchesByContent[c.key] = jargonMatch{
				content:           c.content,
				meaning:           c.meaning,
				score:             jargonMatchScore(c.count, idx),
				firstMessageIndex: idx,
				jargonCount:       c.count,
			}
		}
	}

	if len(matchesByContent) == 0 {
		return nil
	}

	out := make([]jargonMatch, 0, len(matchesByContent))
	for _, mt := range matchesByContent {
		out = append(out, mt)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.score != b.score {
			return a.score > b.score // -score 升序 ⇒ score 降序
		}
		if a.firstMessageIndex != b.firstMessageIndex {
			return a.firstMessageIndex < b.firstMessageIndex
		}
		if len(a.content) != len(b.content) {
			// -len(content) 升序 ⇒ len 降序：长词优先（更具体）。
			return len(a.content) > len(b.content)
		}
		return a.content < b.content
	})

	if len(out) > MaxJargonReferenceMatches {
		out = out[:MaxJargonReferenceMatches]
	}
	return out
}

// jargonMatchScore 是 _calculate_match_score（:349-362）的移植。
//
// 参考原文：
//
//	high_frequency_score = 0.0
//	if hit_high_frequency:
//	    high_frequency_score = 1000.0 + high_frequency_count * 2.0
//	    if high_frequency_rank > 0:
//	        high_frequency_score += max(0.0, 100.0 - high_frequency_rank)
//	return candidate_count + high_frequency_score - first_message_index * 0.01
//
// 我们没有高频词表（见文件头偏离 1），所以 high_frequency_score 恒为 0，
// 公式退化成最后一行。数值 0.01 照抄。
func jargonMatchScore(candidateCount, firstMessageIndex int) float64 {
	return float64(candidateCount) - float64(firstMessageIndex)*0.01
}

// userTextLines 把一条文本按行拆成「一条消息一行」的近似。
//
// 空行丢弃：调用方用换行拼接多条消息时，末尾换行会产出一个空串，
// 空串参与匹配只会白跑一轮并且把 first_message_index 挤偏。
func userTextLines(text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	raw := strings.Split(text, "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		if strings.TrimSpace(line) == "" {
			continue
		}
		out = append(out, line)
	}
	return out
}

// normalizeMatchText 是 _normalize_match_text（:392-397）的移植：
// strip → lower → 空白折叠成单空格。
func normalizeMatchText(text string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(text))), " ")
}
