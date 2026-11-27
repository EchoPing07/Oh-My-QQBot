package learning

// 本文件实现「提示词示例泄漏」黑名单。
//
// 逐字照抄 refs/MaiBot/src/learners/expression_style_utils.py:4-10：
//
//	PROMPT_EXAMPLE_EXPRESSION_STYLES: Final[frozenset[str]] = frozenset(
//	    {
//	        "我嘞个xxxx",
//	        "对对对",
//	        "这么强！",
//	    }
//	)
//
// 为什么需要这份黑名单：learn_style.prompt 的 JSON 示例里就写着
// `{"style": "使用 我嘞个xxxx"}` 这类样例。模型提取表达时会照着示例
// 抄一遍，于是这三句「提示词里的例子」被当成学到的东西入库，
// 之后每一轮 Replyer 都会收到它们 —— 表现就是「机器人说话像提示词」。
//
// 参考实现在两个位置过滤（不是只在一处）：
//   - maisaka_expression_selector.py:98-103  加载候选时
//   - maisaka_expression_selector.py:358,400 hook 返回值时
//
// 我们对应地在两处过滤：
//   - 入库前：Learner.filterExpressions（见 learner.go）
//   - 注入前：FilterPromptExampleStyles（由 agent 侧注入前调用，
//     因为历史库里已经存下的脏数据只能靠注入侧兜住）
//
// 只在一侧过滤是不够的：入库侧挡住新脏数据，注入侧挡住老脏数据。

import "strings"

// promptExampleExpressionStyles 是提示词示例内容的黑名单。
//
// 三条与参考实现 frozenset 逐字相同，**连标点符号都不能动**：
// 判断是精确相等（不是包含），多一个空格就会漏过。
var promptExampleExpressionStyles = map[string]struct{}{
	"我嘞个xxxx": {},
	"对对对":     {},
	"这么强！":    {},
}

// normalizeStyle 见 parse.go（去掉模型照抄的「使用」前缀）。
// 参考对应的函数是 normalize_expression_style_for_learning。

// IsPromptExampleStyle 判断一条 style 是否是提示词示例泄漏。
//
// 判定顺序照抄参考 is_prompt_example_expression_style：
// 先用 normalize_expression_style_for_learning 规范化（去「使用」前缀 + trim），
// 再与黑名单做**精确**比对。精确比对是参考的选择 ——
// 「我嘞个xxxx啊」这种变体它会放行，我们也不擅自收紧。
func IsPromptExampleStyle(style string) bool {
	normalized := normalizeStyle(style)
	if normalized == "" {
		return false
	}
	_, hit := promptExampleExpressionStyles[normalized]
	return hit
}

// FilterPromptExampleStyles 从注入列表里剔掉黑名单命中的行。
//
// 这是「注入前那一道」的入口：输入是已经渲染好的注入文本（通常是
// agent.formatExpression 产出的「当「X」时，可以「Y」」），
// 输出是过滤后的列表。
//
// 为什么按整行做包含判断而不是解析出 style 再判断：
// 渲染后的文本已经把 situation 与 style 混在一起了，而注入侧拿到的
// 就是这份文本。命中黑名单的示例在渲染后必然包含黑名单原串
// （渲染只是加上「当…时，可以…」外壳，不改 style 本身），
// 所以用包含判断既够用又不会误伤（三条都不可能是正常表达的一部分）。
//
// 接线点（agent 包不可改，见最终回复）：
//
//	agent.buildExpressionHabits（runtime.go 里的方法，不是 keyword.go 的同名函数）
//	在 `lines` 拼好之后、调用 buildExpressionHabits(lines) 之前过滤一次。
func FilterPromptExampleStyles(lines []string) []string {
	if len(lines) == 0 {
		return lines
	}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if isPromptExampleLine(line) {
			continue
		}
		out = append(out, line)
	}
	return out
}

// isPromptExampleLine 判断一行注入文本是否含黑名单原串。
func isPromptExampleLine(line string) bool {
	if strings.TrimSpace(line) == "" {
		return false
	}
	// 先按整行做规范化后的精确判断（覆盖「当…时」被剥掉的情况）。
	if IsPromptExampleStyle(line) {
		return true
	}
	for example := range promptExampleExpressionStyles {
		if strings.Contains(line, example) {
			return true
		}
	}
	return false
}

// FilterExpressionItems 丢掉「提示词示例泄漏」的表达候选（入库前那一道）。
//
// 对应参考 maisaka_expression_selector.py:98-103 在加载候选时的过滤：
//
//	normalized_style = normalize_expression_style_for_learning(str(style or ""))
//	if (... or is_prompt_example_expression_style(normalized_style)):
//	    continue
//
// 参考只按 **style** 判，不看 situation —— 我们照抄（只看 Style）。
// 比如 situation="表示惊叹"、style="我嘞个xxxx" 这条要丢；
// 而 situation 里恰好含「对对对」这种情形不会被误杀。
func FilterExpressionItems(items []ExpressionItem) []ExpressionItem {
	if len(items) == 0 {
		return items
	}
	out := make([]ExpressionItem, 0, len(items))
	for _, it := range items {
		if IsPromptExampleStyle(it.Style) {
			continue
		}
		out = append(out, it)
	}
	return out
}

// normalizeMatchText 是「规范化后子串匹配」用的工具函数。
//
// 与 agent/jargon.go 的同名函数保持一致的口径（strip → lower → 空白折叠），
// 因为参考用同一个 `_normalize_match_text` 同时服务匹配与去重（:392-397）。
// 两个包各留一份而不是共享：agent 不能依赖 learning 的内部工具，
// 而 learning 也不该为了一个三行函数引入 agent。
func normalizeMatchText(text string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(text))), " ")
}
