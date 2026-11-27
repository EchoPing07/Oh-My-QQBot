package tool

import (
	"context"
	"fmt"
	"strings"
)

// QueryMemoryTool 检索长期记忆。
//
// 对应 MaiBot builtin_tool/query_memory.py。
//
// schema 与参考实现对齐，但 mode 枚举只有 search / time / hybrid：
// 参考实现还有 episode / aggregate，那两种依赖向量库的「经历」与「综合」检索，
// 本项目用 FTS5，没有等价实现。宁可少一个枚举值，也不接受"传了但静默降级"。
type QueryMemoryTool struct {
	// resultStore 用于暂存超长结果的完整原文（配合 read_tool_result 回查）。
	//
	// 可以为 nil：那样超限时只截断并注明，不退化为「功能不可用」。
	resultStore *ToolResultStore
}

// NewQueryMemoryTool 创建长期记忆检索工具（无暂存）。
func NewQueryMemoryTool() *QueryMemoryTool { return &QueryMemoryTool{} }

// NewQueryMemoryToolWithStore 创建带结果暂存的检索工具。
//
// 有暂存时超长结果会被完整保存并返回编号，模型可用
// `read_tool_result` 分段取回 —— 对齐参考 memory_result_preview.py:24-28。
func NewQueryMemoryToolWithStore(store *ToolResultStore) *QueryMemoryTool {
	return &QueryMemoryTool{resultStore: store}
}

func (t *QueryMemoryTool) Name() string { return "query_memory" }

func (t *QueryMemoryTool) Description() string {
	return "检索长期记忆（之前的聊天回想）。只在回复明显依赖过去对话、共同经历、约定或长期偏好时使用。"
}

func (t *QueryMemoryTool) Schema() map[string]any {
	return objectSchema(map[string]any{
		"query": map[string]any{
			"type":        "string",
			"description": "关键词或问题；mode=time 时可省略。",
		},
		"mode": map[string]any{
			"type":        "string",
			"description": "检索模式：search 按关键词检索；time 按时间范围检索；hybrid 同时使用两者。",
			"enum":        []string{"search", "time", "hybrid"},
			"default":     "search",
		},
		"limit": map[string]any{
			"type":        "integer",
			"description": "返回条数，默认 5。",
		},
		"person_name": map[string]any{
			"type":        "string",
			"description": "人物名，用于定向过滤。",
		},
		"time_start": map[string]any{
			"type":        "string",
			"description": "起始时间，格式 YYYY/MM/DD 或 YYYY/MM/DD HH:mm。",
		},
		"time_end": map[string]any{
			"type":        "string",
			"description": "结束时间，格式 YYYY/MM/DD 或 YYYY/MM/DD HH:mm。",
		},
	}, nil)
}

func (t *QueryMemoryTool) Execute(_ context.Context, inv Invocation, rt Runtime) (Result, error) {
	var args struct {
		Query      string `json:"query"`
		Mode       string `json:"mode"`
		Limit      int    `json:"limit"`
		PersonName string `json:"person_name"`
		TimeStart  string `json:"time_start"`
		TimeEnd    string `json:"time_end"`
	}
	if err := inv.Decode(&args); err != nil {
		return ErrorResult("参数解析失败: %v", err), nil
	}

	mode := strings.ToLower(strings.TrimSpace(args.Mode))
	if mode == "" {
		mode = "search"
	}
	switch mode {
	case "search", "time", "hybrid":
	default:
		return ErrorResult("不支持的检索模式：%s。可选值：search / time / hybrid。", mode), nil
	}

	// 时间解析放在工具层：模型给的是人类可读日期，runtime 只认 Unix 秒。
	start, err := parseQueryTime(args.TimeStart, false)
	if err != nil {
		return ErrorResult("time_start 格式无效：%v", err), nil
	}
	end, err := parseQueryTime(args.TimeEnd, true)
	if err != nil {
		return ErrorResult("time_end 格式无效：%v", err), nil
	}

	query := strings.TrimSpace(args.Query)
	// 与参考实现一致的校验：既没关键词又没时间范围时直接拒绝，
	// 不要退化成"查全库"——那会把无关记忆灌进上下文。
	if query == "" && start == 0 && end == 0 {
		return ErrorResult("query_memory 需要提供 query，或至少提供 time_start / time_end 中的一个。"), nil
	}
	if mode == "time" && start == 0 && end == 0 {
		return ErrorResult("mode=time 时必须提供 time_start 或 time_end。"), nil
	}

	result, err := rt.SearchMemory(MemoryQuery{
		Query:      query,
		Mode:       mode,
		TimeStart:  start,
		TimeEnd:    end,
		PersonName: strings.TrimSpace(args.PersonName),
		Limit:      args.Limit,
	})
	if err != nil {
		return ErrorResult("长期记忆检索失败：%v", err), nil
	}

	if len(result.Hits) == 0 {
		if result.Fallback {
			return TextResult("未找到匹配的长期记忆（已尝试降级检索）。"), nil
		}
		return TextResult("未找到匹配的长期记忆。"), nil
	}

	return TextResult(BuildMemoryResultPreviewWithStore(t.resultStore, rt.SessionID(), result, FormatMemoryHits(result))), nil
}

// MemoryResultMaxChars 是 query_memory 首次返回正文的长度上限。
//
// 逐字对齐参考实现 builtin_tool/memory_result_preview.py:6 的
// `MEMORY_RESULT_MAX_CHARS = 2800`。
const MemoryResultMaxChars = 2800

// BuildMemoryResultPreview 把超长的记忆检索结果截成预览。
//
// 对应参考实现 memory_result_preview.py:9-37 的 build_memory_result_preview：
// 超限时把完整原文存进 tool_result_store 并回一个编号，
// 让模型用 `read_tool_result` 按编号分段取回。
//
// 这是「截短但不丢」与「截短就丢」的区别：
//   - 只截断：模型看到被砍掉一半的记忆，只能凭半句话下判断；
//   - 截断 + 暂存：模型知道细节在哪、按需取，token 花在真要用的地方。
//
// 传 store=nil 时退化为「只截断 + 注明被截断」——
// 那是「暂存不可用」的降级路径，必须保留：没有它，
// 一个没装配暂存的部署会连记忆检索都不可用。
func BuildMemoryResultPreview(result MemoryResult, content string) string {
	return BuildMemoryResultPreviewWithStore(nil, "", result, content)
}

// BuildMemoryResultPreviewWithStore 是带暂存的版本。
//
// store 非 nil 且内容超限时，把完整原文暂存并拿到编号（如 r3），
// 在预览头部告诉模型「完整原文已保存为 r3，需要细节时调用
// read_tool_result(result_id="r3")」—— 逐字对齐参考
// memory_result_preview.py:24-28 的那段提示。
func BuildMemoryResultPreviewWithStore(store *ToolResultStore, sessionID string, result MemoryResult, content string) string {
	runes := []rune(content)
	if len(runes) <= MemoryResultMaxChars {
		return content
	}

	// 先尝试暂存完整原文，拿到编号后再拼头部 ——
	// 顺序不能反：头部要写编号，而编号来自暂存结果。
	resultID := ""
	if store != nil {
		resultID = store.Save(sessionID, "query_memory", content)
	}

	header := ""
	if resultID != "" {
		header = fmt.Sprintf(
			"以下为记忆片段预览，共 %d 条；片段被截短，不代表完整事实。\n"+
				"完整原文已保存为 %s，需要细节时调用 read_tool_result(result_id=\"%s\")，"+
				"可加 keyword 查找或用 offset 分段读取。\n",
			len(result.Hits), resultID, resultID,
		)
	} else {
		// 降级：没有暂存就如实说「被截断了」，别让模型以为这就是全部。
		header = fmt.Sprintf(
			"以下为记忆片段预览，共 %d 条；片段被截短，不代表完整事实。\n（结果共 %d 字，已截断到 %d 字）\n",
			len(result.Hits), len(runes), MemoryResultMaxChars,
		)
	}

	// 给每条命中均分预算，避免首条长记忆挤掉其余命中。
	// 与参考实现 memory_result_preview.py:29-34 同一个思路
	// （参考是 `per_hit = max(1, budget // count - 16)`）。
	budget := MemoryResultMaxChars - len([]rune(header))
	if budget <= 0 {
		return clipRunes(header, MemoryResultMaxChars)
	}
	count := len(result.Hits)
	perHit := 1
	if count > 0 {
		perHit = budget/count - 16
	}
	if perHit < 1 {
		perHit = 1
	}

	var b strings.Builder
	b.WriteString(header)
	for i, hit := range result.Hits {
		b.WriteString(fmt.Sprintf("%d. ", i+1))
		if hit.TimeRange != "" {
			b.WriteString(fmt.Sprintf("（%s）", hit.TimeRange))
		}
		summary := collapseWhitespace(hit.Summary)
		if len([]rune(summary)) > perHit {
			summary = clipRunes(summary, perHit) + "…"
		}
		b.WriteString(summary)
		b.WriteString("\n")
	}
	return clipRunes(strings.TrimRight(b.String(), "\n"), MemoryResultMaxChars)
}

// clipRunes 按 rune 截断，绝不按 byte 切。
//
// 按 byte 切会把汉字劈成非法 UTF-8，整条 JSON 请求都发不出去
// （AGENTS.md 第 21 条）。
func clipRunes(s string, limit int) string {
	if limit <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}

// FormatMemoryHits 把检索结果排成给模型看的文本。
func FormatMemoryHits(result MemoryResult) string {
	var b strings.Builder
	b.WriteString("【长期记忆-内部参考】\n")
	b.WriteString("以下内容来自更早的聊天记录，仅供理解背景，不要向用户逐字复述。\n")

	count := len(result.Hits)
	b.WriteString(fmt.Sprintf("命中：%d 条", count))
	if result.Mode != "" {
		b.WriteString(fmt.Sprintf("（模式：%s）", result.Mode))
	}
	b.WriteString("\n")

	for i, hit := range result.Hits {
		b.WriteString(fmt.Sprintf("%d. ", i+1))
		if hit.TimeRange != "" {
			b.WriteString(fmt.Sprintf("（%s）", hit.TimeRange))
		}
		b.WriteString(collapseWhitespace(hit.Summary))
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// collapseWhitespace 把连续空白压成单个空格，避免摘要里的换行撑爆提示词。
func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
