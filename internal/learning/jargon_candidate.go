package learning

// 本文件是「黑话是不是黑话」的判定与会话过滤。
//
// # 与参考实现的关系
//
// 参考用数据库列做筛选（refs/MaiBot/src/maisaka/jargon_context_matcher.py:191-216）：
//
//	select(Jargon)
//	  .where(col(Jargon.is_jargon).is_(True))
//	  .where(col(Jargon.meaning) != "")
//	  .order_by(col(Jargon.count).desc(), col(Jargon.id).desc())
//
// 然后按 `is_global` / `session_id_dict` 限定会话 scope（:216-232）。
//
// # 我们现在的做法（已对齐）
//
// migration 0012 给 `jargons` 加了 `is_jargon` / `is_complete` 两列，
// 判定由 compare 阶段写回（learner.persistInference），筛选交给
// `store.ListJargonCandidates`（SQL 里直接做 `is_jargon = 1 AND meaning <> ''`
// 与会话过滤）。**不再需要「先全库取 500 条再在 Go 侧筛」那套有损折中。**
//
// 保留 IsJargonCandidate 的理由：它是**回填与自检**用的纯函数 ——
// 升级前的存量数据（migration 0012 的 UPDATE 已按
// `last_inference_count > 0 AND meaning <> ''` 回填）如果还有漏网的，
// 可以用它批量重算，不必再跑一遍模型。生产注入路径**不走它**。

import (
	"strings"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// jargonCandidateMinCount 是「可以当作黑话注入」的最低命中次数。
//
// 为什么取第一个推断阈值 4：
//   - 参考的 is_jargon 由 compare 阶段写回，而 compare 只在
//     `_should_infer_meaning` 通过时才跑 —— 也就是 count 达到 4/8/25/100。
//     所以「is_jargon=true」在参考里天然蕴含「count >= 4」。
//   - 这个常量只服务于回填函数，门槛取同一个值才能让回填结果
//     与「真跑过 compare」的数据形态一致。
const jargonCandidateMinCount = 4

// IsJargonCandidate 判断一条学到的词条是否够格作为「黑话参考」注入。
//
// **只用于回填与自检**，生产注入路径用 store.ListJargonCandidates
// （后者读的是 compare 阶段真正写回的 is_jargon）。见文件头。
//
// 判据（对应参考的 WHERE 条件，逐条映射）：
//  1. content 非空 —— 参考在 Python 侧对每条记录再判一次（:216-222）；
//  2. meaning 非空 —— 直接对应 `.where(col(Jargon.meaning) != "")`；
//  3. count >= jargonCandidateMinCount —— 对应 `is_jargon is True`
//     （见常量的推导）。
func IsJargonCandidate(content, meaning string, count int) bool {
	if strings.TrimSpace(content) == "" {
		return false
	}
	if strings.TrimSpace(meaning) == "" {
		return false
	}
	return count >= jargonCandidateMinCount
}

// JargonCandidate 是一条可用于注入的黑话。
//
// 这是 learning → agent 的传参类型，故意只放必要字段：
// agent 侧（jargon.go）只需要「词」「义」做子串匹配与渲染，外加 count 参与打分；
// 把 store.Jargon 整个搬过去会让 agent 依赖 store 的字段变化。
type JargonCandidate struct {
	Content string
	Meaning string
	// Count 是该词被学到的次数，参与打分（参考 _calculate_match_score 的
	// candidate_count 项）。
	Count int
}

// JargonCandidatesFrom 把 store 查出来的候选转成 agent 侧的传参类型。
//
// 输入必须已经过 SQL 筛选（store.ListJargonCandidates），这里只做
// 「去空白 + 类型转换」，不再重复判定 —— 重复判定会让两处判据分叉，
// 而分叉的表现是「库里有、注入侧没有」，查起来要靠猜。
func JargonCandidatesFrom(jargons []*store.Jargon) []JargonCandidate {
	if len(jargons) == 0 {
		return nil
	}
	out := make([]JargonCandidate, 0, len(jargons))
	for _, j := range jargons {
		if j == nil {
			continue
		}
		content := strings.TrimSpace(j.Content)
		meaning := strings.TrimSpace(j.Meaning)
		if content == "" || meaning == "" {
			// SQL 已经保证 meaning 非空；这里再挡一次是防调用方传了没筛过的数据。
			continue
		}
		out = append(out, JargonCandidate{
			Content: content,
			Meaning: meaning,
			Count:   j.Count,
		})
	}
	return out
}