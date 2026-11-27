package tool

// read_tool_result 工具：取回被截短的原始结果。
//
// 对应参考实现 `src/maisaka/builtin_tool/read_tool_result.py`（约 160 行）。
//
// # 为什么需要它
//
// 超长结果（记忆检索、以后的联网搜索）写进 Planner 历史时只写预览，
// 原文存在 `ToolResultStore` 里。没有读取入口，那些预览里的
// 「完整原文已保存为 r3」就是一句**做不到的承诺** ——
// 模型照着调用 `read_tool_result` 会失败，白烧一轮（第 14 条同款）。
//
// # 两种读法，用途不同
//
//   - `offset` 顺序读：模型知道大概在第几段，或者想从头细看；
//   - `keyword` 定位：模型只想找某个细节，按关键词取上下文片段。
//
// 参考两个都实现了，我们照抄。

import (
	"context"
	"fmt"
	"strings"
)

const (
	// readToolResultDefaultChars 是一次读取的默认长度。
	// 对齐参考 `READ_DEFAULT_MAX_CHARS = 2000`。
	readToolResultDefaultChars = 2000
	// readToolResultMaxChars 是单次读取上限。
	// 对齐参考 `READ_MAX_CHARS_LIMIT = 2800`。
	//
	// 为什么封顶：读回来的内容会进 Planner 历史，
	// 一次读 1 万字等于把「截短」的意义抵消掉。
	readToolResultMaxChars = 2800
	// keywordContextChars 是关键词命中前后各带多少字上下文。
	// 对齐参考 `KEYWORD_CONTEXT_CHARS = 250`。
	keywordContextChars = 250
	// keywordMaxMatches 是最多返回几处命中。
	// 对齐参考 `KEYWORD_MAX_MATCHES = 5`。
	keywordMaxMatches = 5
)

// ReadToolResultTool 是 read_tool_result 工具。
type ReadToolResultTool struct {
	store *ToolResultStore
}

// NewReadToolResultTool 创建工具。
//
// store 为 nil 时工具仍然注册但每次返回「暂存不可用」——
// 这比不注册好：不注册时提示词里不能提它，而「超长结果被截短」
// 这个事实本身需要一句解释（否则模型以为结果就只有那么长）。
func NewReadToolResultTool(store *ToolResultStore) *ReadToolResultTool {
	return &ReadToolResultTool{store: store}
}

func (t *ReadToolResultTool) Name() string { return "read_tool_result" }

// Description 逐字对齐参考 read_tool_result.py:30-34。
func (t *ReadToolResultTool) Description() string {
	return "取回某次工具调用保存的原始结果。联网工具预览或超长结果的整理结论会附有编号（如 r3）；" +
		"当你需要其中没有的细节时，用这个编号分段读取原文，或用 keyword 直接查找相关片段。" +
		"已有内容够用时不需要调用。"
}

// Schema 逐字对齐参考 read_tool_result.py:35-62。
func (t *ReadToolResultTool) Schema() map[string]any {
	return objectSchema(map[string]any{
		"result_id": map[string]any{
			"type":        "string",
			"description": "工具返回的原始结果编号，例如 r3。",
		},
		"keyword": map[string]any{
			"type":        "string",
			"description": "可选。只返回原文中包含该关键词的片段及其前后文；不填则按 offset 顺序读取。",
		},
		"offset": map[string]any{
			"type":        "integer",
			"minimum":     0,
			"description": "可选。从原文第几个字开始读，默认 0；上一次读取会告诉你下一段的 offset。",
		},
		"max_chars": map[string]any{
			"type":        "integer",
			"minimum":     1,
			"maximum":     readToolResultMaxChars,
			"description": fmt.Sprintf("可选。本次最多读取多少字，默认 %d。", readToolResultDefaultChars),
		},
	}, []string{"result_id"})
}

// readToolResultArgs 是参数。
type readToolResultArgs struct {
	ResultID string `json:"result_id"`
	Keyword  string `json:"keyword"`
	// Offset / MaxChars 用指针：0 与「没填」要分开。
	//
	// offset=0 是**合法且常见**的（从头读），用 int 的零值判断
	// 「没填」会让第一次读取永远从 0 开始 —— 恰好结果一样，
	// 所以这个 bug 不会以明显的方式暴露，只在「显式传 offset=0
	// 但代码走了默认分支」这种细节上错。指针没这个歧义。
	Offset   *int `json:"offset"`
	MaxChars *int `json:"max_chars"`
}

// Execute 执行读取。
func (t *ReadToolResultTool) Execute(_ context.Context, inv Invocation, rt Runtime) (Result, error) {
	var args readToolResultArgs
	if err := inv.Decode(&args); err != nil {
		return TextResult("参数解析失败: " + err.Error()), nil
	}

	resultID := strings.TrimSpace(args.ResultID)
	if resultID == "" {
		// 参考原文：「read_tool_result 需要提供 result_id。」
		return TextResult("read_tool_result 需要提供 result_id。"), nil
	}

	if t.store == nil {
		return TextResult("工具结果暂存不可用（未启用）。需要这部分内容时请重新调用原来的工具。"), nil
	}
	if rt == nil {
		return TextResult("工具结果暂存不可用（没有会话上下文）。"), nil
	}

	stored, ok := t.store.Get(rt.SessionID(), resultID)
	if !ok {
		// 参考原文：「没有找到编号为 X 的原始结果：它可能已经过期。
		// 需要这部分内容时请重新调用原来的工具。」
		//
		// 第三句很重要：不告诉模型「重新调原工具」，它会反复换编号试，
		// 或者干脆放弃然后编一个答案。
		return TextResult(fmt.Sprintf(
			"没有找到编号为 %s 的原始结果：它可能已经过期。需要这部分内容时请重新调用原来的工具。",
			resultID)), nil
	}

	if kw := strings.TrimSpace(args.Keyword); kw != "" {
		return TextResult(readByKeyword(stored, kw)), nil
	}

	offset := 0
	if args.Offset != nil {
		offset = *args.Offset
	}
	maxChars := readToolResultDefaultChars
	if args.MaxChars != nil {
		maxChars = *args.MaxChars
	}
	// 夹取而不是报错：模型填了 99999 时按上限读，
	// 比让它失败一次再改参数省一轮。
	if maxChars < 1 {
		maxChars = 1
	}
	if maxChars > readToolResultMaxChars {
		maxChars = readToolResultMaxChars
	}
	return TextResult(readByOffset(stored, offset, maxChars)), nil
}

// readByOffset 按偏移顺序读一段原文。
//
// 逐字对齐参考 `_read_by_offset`：同样的表头格式、同样的
// 「后面还有 N 字，用 offset=X 继续读取」尾注。
func readByOffset(stored *StoredToolResult, offset, maxChars int) string {
	runes := []rune(stored.Content)
	total := len(runes)

	start := offset
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	end := start + maxChars
	if end > total {
		end = total
	}

	header := fmt.Sprintf("[%s · %s 原始结果 · 共 %d 字 · 本段 %d–%d]",
		stored.ResultID, stored.ToolName, total, start, end)
	if start >= total {
		return header + "\n（offset 已超出原文末尾，没有更多内容。）"
	}

	remaining := total - end
	footer := "\n（已到原文末尾。）"
	if remaining > 0 {
		footer = fmt.Sprintf("\n（后面还有 %d 字，用 offset=%d 继续读取。）", remaining, end)
	}
	return header + "\n" + string(runes[start:end]) + footer
}

// readByKeyword 返回原文中包含关键词的片段。
//
// 逐字对齐参考 `_read_by_keyword`：
//   - 大小写不敏感；
//   - 落在上一个片段范围内的命中不单独成段（避免同一处出现两次）；
//   - 最多 KEYWORD_MAX_MATCHES 段，但 `total_matches` 统计**全部**命中 ——
//     只报「显示了 3 段」而不报「一共命中 12 处」会让模型以为只有 3 处。
func readByKeyword(stored *StoredToolResult, keyword string) string {
	content := stored.Content
	lowered := strings.ToLower(content)
	loweredKeyword := strings.ToLower(keyword)
	kwLen := len(loweredKeyword)

	var snippets []string
	totalMatches := 0
	searchFrom := 0
	lastSnippetEnd := -1

	for {
		idx := strings.Index(lowered[searchFrom:], loweredKeyword)
		if idx < 0 {
			break
		}
		matchIdx := searchFrom + idx
		totalMatches++
		searchFrom = matchIdx + kwLen
		if kwLen == 0 {
			break
		}
		// 落在上一个片段范围内 → 不单独成段；段数够了也不再收集。
		if matchIdx < lastSnippetEnd || len(snippets) >= keywordMaxMatches {
			continue
		}
		start := matchIdx - keywordContextChars
		if start < 0 {
			start = 0
		}
		end := matchIdx + kwLen + keywordContextChars
		if end > len(content) {
			end = len(content)
		}
		lastSnippetEnd = end
		snippets = append(snippets, fmt.Sprintf("--- 位置 %d–%d ---\n%s", start, end, content[start:end]))
	}

	header := fmt.Sprintf("[%s · %s 原始结果 · 共 %d 字 · 关键词“%s”命中 %d 处]",
		stored.ResultID, stored.ToolName, len([]rune(content)), keyword, totalMatches)
	if len(snippets) == 0 {
		return header + "\n（原文中没有这个关键词，可以换一个词，或不填 keyword 按 offset 顺序读取。）"
	}

	footer := ""
	if totalMatches > len(snippets) {
		footer = fmt.Sprintf("\n（只显示了前 %d 个片段；可以用 offset 读取指定位置附近的原文。）", len(snippets))
	}
	return header + "\n" + strings.Join(snippets, "\n") + footer
}