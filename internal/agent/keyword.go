package agent

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// keywordMatcher 是编译好的关键词反应规则集。
//
// 对应 MaiBot 的 KeywordReactionConfig + maisaka_generator_base.py 的
// _build_keyword_reaction_prompt。
//
// 编译一次、运行时只做匹配：正则在配置校验阶段就编译过一遍（config.Validate），
// 这里再编一次是为了拿到 *regexp.Regexp；编不出来就跳过该条规则，
// 不让一条坏规则拖垮整个回复。
type keywordMatcher struct {
	rules []compiledRule
}

type compiledRule struct {
	keywords []string
	regex    []*regexp.Regexp
	reaction string
}

// newKeywordMatcher 编译规则集。cfg 为空时返回 nil（调用方需容忍 nil）。
func newKeywordMatcher(rules []config.KeywordRule) *keywordMatcher {
	if len(rules) == 0 {
		return nil
	}

	m := &keywordMatcher{}
	for _, r := range rules {
		reaction := strings.TrimSpace(r.Reaction)
		if reaction == "" {
			continue
		}
		compiled := compiledRule{reaction: reaction}

		for _, kw := range r.Keywords {
			if kw = strings.TrimSpace(kw); kw != "" {
				compiled.keywords = append(compiled.keywords, kw)
			}
		}
		for _, pattern := range r.Regex {
			pattern = strings.TrimSpace(pattern)
			if pattern == "" {
				continue
			}
			// 配置校验已经检查过一遍，这里失败说明是运行期才出现的极端情况
			// （例如配置被外力改过），跳过即可。
			if re, err := regexp.Compile(pattern); err == nil {
				compiled.regex = append(compiled.regex, re)
			}
		}

		if len(compiled.keywords) == 0 && len(compiled.regex) == 0 {
			continue
		}
		m.rules = append(m.rules, compiled)
	}

	if len(m.rules) == 0 {
		return nil
	}
	return m
}

// match 返回命中规则拼成的提示文本，没命中返回空串。
//
// 输出格式逐字照抄参考实现 keyword_reaction.py:44-49：
//
//	lines = "\n".join(f"- {reaction}" for reaction in reactions)
//	return f"【关键词反应】\n最新消息命中了预设反应规则，请在回复时优先参考以下要求：\n{lines}"
//
// 注意：**结尾没有换行**。我们第一版每条后面都 WriteString("\n")，
// 于是末尾多一个换行；它不会报错，只是提示词里多一个空行。
func (m *keywordMatcher) match(text string) string {
	if m == nil || strings.TrimSpace(text) == "" {
		return ""
	}

	var reactions []string
	for _, rule := range m.rules {
		// 关键词优先：命中关键词就直接进下一条规则，不再跑正则。
		//
		// 对齐 keyword_reaction.py:25-27：
		//   if keywords and any(keyword in text for keyword in keywords):
		//       reactions.append(reaction); continue
		//
		// 这里必须用独立的 matched 标志，不能像第一版那样拿
		// 「上一次追加的 reaction 文本」当「本条规则已命中」用 ——
		// 两条规则的 reaction 文本相同时会漏掉后一条的正则匹配，
		// 而且不报任何错，用户只看到「某条规则不生效」。
		matched := false
		// 关键词走子串匹配，与参考实现一致（`keyword in text`）。
		for _, kw := range rule.keywords {
			if strings.Contains(text, kw) {
				reactions = append(reactions, rule.reaction)
				matched = true
				break
			}
		}
		if matched {
			continue
		}

		// 关键词没命中才跑正则。
		for _, re := range rule.regex {
			loc := re.FindStringSubmatchIndex(text)
			if loc == nil {
				continue
			}
			// 捕获组用 [名称] 语法，对齐参考实现的 _replace_capture_groups。
			reactions = append(reactions, expandNamedCaptures(rule.reaction, re, text, loc))
			break
		}
	}

	if len(reactions) == 0 {
		return ""
	}

	lines := make([]string, 0, len(reactions))
	for _, r := range reactions {
		lines = append(lines, "- "+r)
	}
	return "【关键词反应】\n" +
		"最新消息命中了预设反应规则，请在回复时优先参考以下要求：\n" +
		strings.Join(lines, "\n")
}

// expandNamedCaptures 把 reaction 里的 [名称] 换成同名捕获组的内容。
//
// 对齐参考实现 keyword_reaction.py:8-12：
//
//	def _replace_capture_groups(reaction, match):
//	    for group_name, group_value in match.groupdict().items():
//	        reaction = reaction.replace(f"[{group_name}]", group_value or "")
//
// # 一处无法照抄的语言差异
//
// 参考实现用 Python 的命名组，组名**可以是中文**（`(?P<称呼>...)`）。
// Go 的 regexp 只接受 ASCII 组名，实测：
//
//	regexp.Compile(`(?P<称呼>x)`) → error parsing regexp: invalid named capture
//	regexp.Compile(`(?P<name>x)`)  → OK
//
// 所以「中文组名 + [中文占位]」这条组合在 Go 里编译期就过不去。
// 两条路：
//  1. 要求用户写 ASCII 组名（破坏「照抄参考实现」的配置兼容性）；
//  2. 把中文占位当成**位置占位**处理。
//
// 选 2：`[任何非 ASCII 标识符]` 按出现顺序映射到第 1、2、3…个捕获组。
// 理由：用户从 MaiBot 搬配置过来时，正则里写 `(?P<称呼>...)` 会被我们
// 的 Validate 拒绝（编译失败），此时用户唯一能写的就是未命名组 `(...)`；
// 而未命名组在参考实现里没有名字，用户仍会在 reaction 里写 `[称呼]`。
// 按位置映射能让这类配置直接可用，且不需要用户理解 Go 与 Python 的差异。
//
// 优先匹配同名 ASCII 组；找不到同名组时按位置取。
func expandNamedCaptures(reaction string, re *regexp.Regexp, text string, loc []int) string {
	names := re.SubexpNames()
	groupCount := len(loc)/2 - 1

	out := reaction
	// 第一轮：同名 ASCII 组，语义最明确，优先。
	for i, name := range names {
		if i == 0 || name == "" {
			continue
		}
		out = strings.ReplaceAll(out, "["+name+"]", groupValue(text, loc, i))
	}

	// 第二轮：剩下的 [中文占位] 按出现顺序映射到尚未用掉的捕获组。
	out = replacePositionalPlaceholders(out, text, loc, groupCount)

	// 第三轮：数字语法兜底（我们自己的历史配置在用）。
	for i := groupCount; i >= 1; i-- {
		if loc[2*i] < 0 || loc[2*i+1] < 0 {
			continue
		}
		out = strings.ReplaceAll(out, "$"+strconv.Itoa(i), text[loc[2*i]:loc[2*i+1]])
	}
	return out
}

// groupValue 安全地取第 i 个捕获组的值。未参与匹配时返回空串
// （对齐参考实现的 `group_value or ""`）。
func groupValue(text string, loc []int, i int) string {
	if 2*i+1 >= len(loc) || loc[2*i] < 0 || loc[2*i+1] < 0 {
		return ""
	}
	return text[loc[2*i]:loc[2*i+1]]
}

// replacePositionalPlaceholders 把剩余的中文占位按出现顺序映射到捕获组。
//
// 只在「占位不是 ASCII 组名」时介入 —— ASCII 组名在第一轮已经处理过，
// 这里再遇到说明该名字没有对应的捕获组，正好按位置兜底。
//
// 实现上必须**一次遍历重建**，不能在原串上边算索引边替换：
// 替换会让后面的索引整体偏移（第一版就是从后往前替换仍越界，
// 因为索引是在替换前的字符串上算出来的）。
func replacePositionalPlaceholders(reaction, text string, loc []int, groupCount int) string {
	matches := placeholderPattern.FindAllStringSubmatchIndex(reaction, -1)
	if len(matches) == 0 {
		return reaction
	}

	var b strings.Builder
	next := 1
	prev := 0
	for _, m := range matches {
		start, end := m[0], m[1]
		nameStart, nameEnd := m[2], m[3]

		b.WriteString(reaction[prev:start])
		prev = end

		name := reaction[nameStart:nameEnd]
		// ASCII 组名已由第一轮处理过；没有剩余捕获组时保持原样。
		if isASCII(name) || next > groupCount {
			b.WriteString(reaction[start:end])
			continue
		}
		b.WriteString(groupValue(text, loc, next))
		next++
	}
	b.WriteString(reaction[prev:])
	return b.String()
}

// placeholderPattern 匹配 reaction 里的 [占位名]。
//
// 用非贪婪的单行字符类，限定 1~32 个字符且不含方括号，
// 避免把长句子里的方括号内容整个吞掉。
var placeholderPattern = regexp.MustCompile(`\[([^\[\]]{1,32})\]`)

// isASCII 判断字符串是否全是 ASCII 字符。
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// lastUserText 返回最近一条用户消息的纯文本，用于关键词匹配。
//
// 参考实现取的是「最新一条 source_kind == user 的消息」，
// 这里保持一致：机器人自己的发言不参与匹配。
func lastUserText(msgs []*domain.Message, botIDs map[string]struct{}) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m == nil {
			continue
		}
		if _, isBot := botIDs[m.UserID]; isBot {
			continue
		}
		text := strings.TrimSpace(m.PlainText)
		if text != "" {
			return text
		}
	}
	return ""
}

// buildExpressionHabits 把学到的表达方式拼成注入文本。
//
// 对应参考实现 maisaka_expression_selector 产出的 expression_habits。
// 参考实现的措辞我们照抄 —— 它明确要求「不要直接复述」，这条约束很重要，
// 否则模型会把学到的例句原样贴出来，一眼假。
func buildExpressionHabits(items []string) string {
	if len(items) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("【表达习惯参考】\n")
	b.WriteString("以下是你在类似场景下常用的说话方式，可以参考它的语气和句式，但不要直接照搬原句：\n")
	for _, it := range items {
		it = strings.TrimSpace(it)
		if it == "" {
			continue
		}
		b.WriteString("- ")
		b.WriteString(it)
		b.WriteString("\n")
	}
	if b.Len() == 0 {
		return ""
	}
	return b.String()
}

// formatExpression 把一条表达渲染成「当 X 时，可以 Y」。
func formatExpression(situation, style string) string {
	situation = strings.TrimSpace(situation)
	style = strings.TrimSpace(style)
	switch {
	case situation == "" && style == "":
		return ""
	case situation == "":
		return style
	case style == "":
		return situation
	}
	return "当「" + situation + "」时，可以「" + style + "」"
}
