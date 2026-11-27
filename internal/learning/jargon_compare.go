package learning

// 本文件实现「黑话含义推断的三步流程」与「证据上下文分段」。
//
// 参考实现 refs/MaiBot/src/learners/jargon_miner.py:428-569 的 infer_meaning：
//
//	步骤 1  with_context     带证据上下文推断；no_info 或空含义 → 推进 last_inference_count 后 return
//	步骤 2  content_only     **无条件**跑（只要步骤 1 给出了含义）
//	步骤 3  compare          比较两个推断是否相似；is_jargon = not is_similar
//	                        finalized_meaning = 推断1 if is_jargon else previous_meaning
//	                        is_complete = count >= 100
//
// 关键点是「无条件」三个字：我们原来的实现（见 git 历史）只在一处
// 早返回，把步骤 1 的结果直接当最终答案 —— 结果是模型编一个含义就落库，
// 没有任何交叉验证。参考用 content_only 做「去掉语境后还能不能得出同样结论」
// 的对照实验：如果一个词脱离上下文也能推出同样的含义，那它多半不是黑话
// （就是普通词汇），此时 is_jargon=False、不采用新含义。
//
// 为什么这个验证重要：黑话库是**注入给 Planner 的**（见 agent/jargon.go）。
// 一条错误的「黑话→含义」映射会持续误导模型理解聊天语境，
// 而它自己没有任何办法察觉 —— 错了就是长期错。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/llm"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/prompt"
)

// jargonCompareResult 是步骤 3（compare）模型返回的结构。
//
// 对应参考 jargon_compare_inference.prompt 要求的 JSON：
//
//	{"is_similar": true/false, "reason": "判断理由"}
//
// reason 只用于日志，不参与任何判定。
type jargonCompareResult struct {
	IsSimilar bool   `json:"is_similar"`
	Reason    string `json:"reason"`
}

// jargonInferenceOutcome 是一次完整推断的结果。
type jargonInferenceOutcome struct {
	// Meaning 是最终采用的含义（可能是空串）。
	Meaning string
	// IsJargon 对应参考写回的 is_jargon。
	IsJargon bool
	// IsComplete 对应参考写回的 is_complete（count >= 100）。
	IsComplete bool
	// NoInfo 表示「步骤 1 就判定信息不足」——参考在这种情况推进
	// last_inference_count 但不改 meaning / is_jargon。
	NoInfo bool
	// Compared 表示三步都跑完了（有 compare 结论）。
	// 为 false 且 NoInfo 为 false 时表示中途模型没给出可用结果，
	// 调用方不应推进 last_inference_count（参考在这些分支也是直接 return）。
	Compared bool
}

// jargonIsCompleteCount 是「这条黑话已经学够了」的次数门槛。
//
// 抄自参考 jargon_miner.py:529 `is_complete = (jargon_obj.count or 0) >= 100`。
// 100 同时也是最后一个推断阈值（jargonInferenceThresholds 的末项），
// 两处共用一个数字不是巧合：到 100 次说明这个词的用法已经足够稳定。
const jargonIsCompleteCount = 100

// formatEvidenceContextSegments 把多组证据上下文格式化成明确分隔的对话片段。
//
// 逐字照抄参考 jargon_miner.py:268-274 `_format_evidence_context_segments`：
//
//	return "\n\n".join(
//	    f"【对话片段 {index}】\n{context_text}" for index, context_text in enumerate(context_texts, start=1)
//	)
//
// 注意分隔是两个换行、编号从 1 开始、编号与正文之间没有空格。
func formatEvidenceContextSegments(contextTexts []string) string {
	segments := make([]string, 0, len(contextTexts))
	index := 1
	for _, text := range contextTexts {
		if strings.TrimSpace(text) == "" {
			continue
		}
		segments = append(segments, fmt.Sprintf("【对话片段 %d】\n%s", index, text))
		index++
	}
	return strings.Join(segments, "\n\n")
}

// inferMeaningFull 是完整的三步推断。
//
// evidenceTexts 是「该词出现的证据句」按组划分的文本列表 —— 每组对应参考的
// 一个 evidence_messages 组（同一条消息里一个词出现一次算一组）。
// 为什么不再传整批聊天：参考的证据是「这个候选被抽出来的那条消息」，
// 不是整批。传整批会让提示词里「词条出现的上下文」这个前提变成假的，
// 模型会把整段群聊里不相干的内容也当成这个词的用法。
//
// 返回 outcome 与错误。错误只在「调用失败」时返回；模型答不出东西
// 不算错误（参考也是 return 而不是 raise）。
func (l *Learner) inferMeaningFull(ctx context.Context, content string, evidenceTexts []string, previousMeaning string) (jargonInferenceOutcome, error) {
	out := jargonInferenceOutcome{}

	// 参考 :414-425：没有可用证据上下文就跳过推断（打 warn 后 return）。
	// 这里与参考一致 —— 不是「降级用整批聊天」，而是真的不推断。
	// 差别在于：我们不推进 last_inference_count（参考那时也已经 return 了，
	// 同样没推进），下一轮拿到证据还会再来一次。
	rawContentText := formatEvidenceContextSegments(evidenceTexts)
	if strings.TrimSpace(rawContentText) == "" {
		return out, nil
	}

	// ===== 步骤 1：带上下文推断 =====
	botName := l.cfg.Get().Bot.Nickname
	previousSection := ""
	previousInstruction := ""
	prev := strings.TrimSpace(previousMeaning)
	if prev != "" {
		previousSection = "\n**上一次推断的含义（仅供参考）**\n" + prev
		previousInstruction = "- 请参考上一次推断的含义，结合新的上下文信息，给出更准确或更新的推断结果"
	}

	prompt1 := renderPrompt(promptNameJargonWithContext, map[string]string{
		"content":                      content,
		"bot_name":                     botName,
		"raw_content_list":             rawContentText,
		"previous_meaning_section":     previousSection,
		"previous_meaning_instruction": previousInstruction,
	})

	inference1, err := l.inferOnce(ctx, prompt1)
	if err != nil {
		return out, err
	}
	if inference1 == nil {
		// 模型没给 JSON：参考在解析失败时直接 return（:465-470）。
		// 我们的 inferOnce 把「非 JSON」当 nil 而不是错误，所以在这里收口。
		return out, nil
	}

	meaning1 := strings.TrimSpace(inference1.Meaning)
	if inference1.NoInfo || meaning1 == "" {
		// 参考 :478-500：信息不足时**推进 last_inference_count** 并 return，
		// 不改 meaning / is_jargon。调用方据此推进计数，避免同一阈值反复重试。
		out.NoInfo = true
		return out, nil
	}

	// ===== 步骤 2：仅凭词条本身推断（**无条件**跑） =====
	prompt2 := renderPrompt(promptNameJargonContentOnly, map[string]string{
		"content": content,
	})
	inference2, err := l.inferOnce(ctx, prompt2)
	if err != nil {
		return out, err
	}
	if inference2 == nil {
		// 参考在解析失败时 return（不落库）。
		return out, nil
	}

	// ===== 步骤 3：比较两个推断 =====
	// 参考 :501-517 把两个 JSON 原样（ensure_ascii=False）填进模板。
	// 我们重新序列化一遍，语义相同：模型看到的是同一个 JSON。
	inference1JSON := marshalJSONNoEscape(inference1)
	inference2JSON := marshalJSONNoEscape(inference2)

	prompt3 := renderJargonComparePrompt(map[string]string{
		"inference1": inference1JSON,
		"inference2": inference2JSON,
	})
	comparison, err := l.inferCompare(ctx, prompt3)
	if err != nil {
		return out, err
	}
	if comparison == nil {
		return out, nil
	}

	// 参考 :524-529 的三行判定，逐字对应：
	//
	//	is_jargon = not is_similar        # 相似 ⇒ 不是黑话
	//	finalized_meaning = inferred_meaning if is_jargon else previous_meaning
	//	is_complete = (jargon_obj.count or 0) >= 100
	//
	// count 由调用方在写库时给（这里是推断函数，不持有 Jargon 对象），
	// 所以 IsComplete 在 persistInference 里算。
	out.IsJargon = !comparison.IsSimilar
	if out.IsJargon {
		out.Meaning = meaning1
	} else {
		// 相似 ⇒ 这是个普通词，不覆盖旧含义（保留上一次推断的结果）。
		out.Meaning = prev
	}
	out.Compared = true
	return out, nil
}

// inferCompare 发一次 compare 请求并解析。
func (l *Learner) inferCompare(ctx context.Context, promptText string) (*jargonCompareResult, error) {
	resp, err := l.llm.Generate(ctx, config.TaskLearner, &llm.Request{
		Messages: []llm.Message{{Role: llm.RoleSystem, Content: promptText}},
	})
	if err != nil {
		return nil, fmt.Errorf("调用模型比较含义推断: %w", err)
	}

	raw := strings.TrimSpace(resp.Content)
	obj, ok := llm.ExtractJSONObject(raw)
	if !ok {
		// 模型没给 JSON：按参考的「解析失败就 return」处理，
		// 不算错误（不落库、不推进计数）。
		return nil, nil
	}
	var out jargonCompareResult
	if err := json.Unmarshal([]byte(obj), &out); err != nil {
		return nil, fmt.Errorf("解析含义比较结果失败: %w", err)
	}
	return &out, nil
}

// marshalJSONNoEscape 把推断结果序列化成中文不转义的 JSON。
//
// 参考用 `json.dumps(x, ensure_ascii=False)`：中文含义若被转成
// `\uXXXX` 填进模板，模型仍能读但会显著增加无意义的 token，
// 且部分模型会照抄转义形式输出。
func marshalJSONNoEscape(v *inferenceResult) string {
	if v == nil {
		return "{}"
	}
	var b strings.Builder
	b.WriteString(`{"meaning":`)
	b.WriteString(jsonString(v.Meaning))
	b.WriteString(`,"no_info":`)
	if v.NoInfo {
		b.WriteString("true")
	} else {
		b.WriteString("false")
	}
	b.WriteString("}")
	return b.String()
}

// jsonString 生成一个 JSON 字符串字面量（不转义非 ASCII）。
func jsonString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				// 控制字符必须转义，否则 JSON 非法。
				b.WriteString(fmt.Sprintf(`\u%04x`, r))
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// promptNameJargonCompare 是 compare 阶段提示词的名字。
//
// 参考侧在 refs/MaiBot/prompts/zh-CN/main/learning/jargon_compare_inference.prompt。
// 我们的 internal/prompt/embedded/zh-CN/ 里**原本没有这份**（internal/prompt
// 不在本次改动范围，不能加内嵌文件），所以按 prompts.go 的既有写法
// 在包内提供内嵌兜底模板（见 embeddedPrompt 调用）。
//
// TODO(prompt): 应迁到 internal/prompt/embedded/zh-CN/jargon_compare_inference.prompt，
// 那样才能在 WebUI 里编辑；迁完之后把内嵌兜底删掉。
const promptNameJargonCompare = "jargon_compare_inference"

// embeddedJargonComparePrompt 是 compare 提示词的逐字副本。
//
// 抄自 refs/MaiBot/prompts/zh-CN/main/learning/jargon_compare_inference.prompt。
// 唯一改动：Python 模板里 `{{` 的转义还原成单花括号（与 prompts.go 的
// 既有约定一致，见该文件头注释）。
const embeddedJargonComparePrompt = `**推断结果1（基于上下文）**
{inference1}

**推断结果2（仅基于词条）**
{inference2}

请比较这两个推断结果，判断它们是否相同或类似。
请忽略细微的差别，关注主要含义是否相似

以 JSON 格式输出：
{
  "is_similar": true/false,
  "reason": "判断理由"
}`

// renderJargonComparePrompt 渲染 compare 提示词。
//
// 取值顺序：
//  1. 若 internal/prompt 的内嵌资源里已经有这份（将来迁过去之后），
//     走 promptScene.Render —— 那就支持 WebUI 编辑，与其它模板完全一致；
//  2. 否则用包内内嵌副本，但**仍然先问 promptScene**：
//     用户可能手工把 jargon_compare_inference.prompt 放进 prompts/zh-CN/，
//     那种情况下 Manager 里有、内嵌资源里没有，也应该生效。
//
// promptScene.Template 在两级都取不到时会返回一句「（提示词 X 缺失…）」
// 的说明串（见 prompt/scene.go），用它当「没有自定义版本」的信号。
func renderJargonComparePrompt(values map[string]string) string {
	if tmpl := promptScene.Template(promptNameJargonCompare); !isMissingTemplateNotice(tmpl) {
		return prompt.Render(tmpl, values)
	}
	return prompt.Render(embeddedJargonComparePrompt, values)
}

// isMissingTemplateNotice 判断 Scene 返回的是不是「模板缺失」的说明串。
//
// 判定用两个特征同时成立：含有模板名、含有「缺失」。
// 之所以不用精确比对：那句说明文案在 prompt 包里可能被改写，
// 但「提到名字 + 说缺失」这两个特征是它的语义，改文案也不会变。
func isMissingTemplateNotice(tmpl string) bool {
	return strings.TrimSpace(tmpl) == "" ||
		(strings.Contains(tmpl, promptNameJargonCompare) && strings.Contains(tmpl, "缺失"))
}
