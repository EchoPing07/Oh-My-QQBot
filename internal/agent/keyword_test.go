package agent

import (
	"strings"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
)

// TestKeywordMatcherHits 验证关键词子串命中。
func TestKeywordMatcherHits(t *testing.T) {
	m := newKeywordMatcher([]config.KeywordRule{
		{Keywords: []string{"报错", "挂了"}, Reaction: "用户遇到技术问题，先安抚再问具体细节"},
	})

	got := m.match("程序又报错了")
	if got == "" {
		t.Fatal("应命中，实际为空")
	}
	// 输出格式照抄参考实现，三个要素都要在。
	for _, want := range []string{"【关键词反应】", "最新消息命中了预设反应规则", "- 用户遇到技术问题"} {
		if !strings.Contains(got, want) {
			t.Errorf("输出缺少 %q，实际 = %q", want, got)
		}
	}
}

// TestKeywordMatcherMiss 验证不命中时返回空串（而不是空块）。
//
// 返回空块会让提示词里出现一个没有内容的「【关键词反应】」标题，
// 模型会疑惑为什么给了个空要求。
func TestKeywordMatcherMiss(t *testing.T) {
	m := newKeywordMatcher([]config.KeywordRule{
		{Keywords: []string{"报错"}, Reaction: "x"},
	})

	if got := m.match("今天天气不错"); got != "" {
		t.Errorf("不该命中，实际 = %q", got)
	}
}

// TestKeywordMatcherRegex 验证正则规则与捕获组替换。
func TestKeywordMatcherRegex(t *testing.T) {
	m := newKeywordMatcher([]config.KeywordRule{
		{
			Regex:    []string{`叫我(.{1,4})就行`},
			Reaction: "对方希望你叫他 $1，回复时用这个称呼",
		},
	})

	got := m.match("以后叫我小明就行")
	if !strings.Contains(got, "叫他 小明") {
		t.Errorf("捕获组未替换，实际 = %q", got)
	}
}

// TestKeywordMatcherSkipsInvalidRegex 验证坏正则不会拖垮其他规则。
//
// 配置校验已经拦过一次，但运行时仍要能容忍 —— 否则一条坏规则
// 会让整个关键词系统失效，而且只有真跑到才报错。
func TestKeywordMatcherSkipsInvalidRegex(t *testing.T) {
	m := newKeywordMatcher([]config.KeywordRule{
		{Regex: []string{`([unclosed`}, Reaction: "坏规则"},
		{Keywords: []string{"好规则"}, Reaction: "有效反应"},
	})

	got := m.match("这是好规则")
	if !strings.Contains(got, "有效反应") {
		t.Errorf("有效规则应生效，实际 = %q", got)
	}
}

// TestKeywordMatcherNil 验证空规则集时返回 nil 且 match 不 panic。
func TestKeywordMatcherNil(t *testing.T) {
	m := newKeywordMatcher(nil)
	if m != nil {
		t.Error("空规则集应返回 nil")
	}
	if got := m.match("随便"); got != "" {
		t.Errorf("nil matcher 应返回空串，实际 = %q", got)
	}
}

// TestKeywordMatcherMultipleRules 验证多条规则同时命中时都输出。
func TestKeywordMatcherMultipleRules(t *testing.T) {
	m := newKeywordMatcher([]config.KeywordRule{
		{Keywords: []string{"报错"}, Reaction: "反应A"},
		{Keywords: []string{"报错"}, Reaction: "反应B"},
	})

	got := m.match("又报错了")
	if !strings.Contains(got, "反应A") || !strings.Contains(got, "反应B") {
		t.Errorf("两条规则都应出现在输出里，实际 = %q", got)
	}
}

// TestKeywordMatcherEmptyReactionSkipped 验证空 reaction 的规则被忽略。
func TestKeywordMatcherEmptyReactionSkipped(t *testing.T) {
	m := newKeywordMatcher([]config.KeywordRule{
		{Keywords: []string{"报错"}, Reaction: "   "},
	})

	if m != nil {
		t.Error("所有规则 reaction 都为空时应返回 nil")
	}
}

// TestBuildExpressionHabits 验证表达注入文本。
func TestBuildExpressionHabits(t *testing.T) {
	got := buildExpressionHabits([]string{"当「表示惊叹」时，可以「我嘞个去」"})

	for _, want := range []string{"【表达习惯参考】", "不要直接照搬原句", "我嘞个去"} {
		if !strings.Contains(got, want) {
			t.Errorf("缺少 %q，实际 = %q", want, got)
		}
	}
}

// TestBuildExpressionHabitsEmpty 验证空输入返回空串。
func TestBuildExpressionHabitsEmpty(t *testing.T) {
	if got := buildExpressionHabits(nil); got != "" {
		t.Errorf("期望空串，实际 = %q", got)
	}
}

// TestFormatExpression 验证「当 X 时，可以 Y」的拼装与缺值处理。
func TestFormatExpression(t *testing.T) {
	cases := []struct {
		name      string
		situation string
		style     string
		want      string
	}{
		{"都齐", "表示惊叹", "我嘞个去", "当「表示惊叹」时，可以「我嘞个去」"},
		{"只有情境", "表示惊叹", "", "表示惊叹"},
		{"只有说法", "", "我嘞个去", "我嘞个去"},
		{"都空", "", "", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatExpression(tc.situation, tc.style); got != tc.want {
				t.Errorf("got %q，want %q", got, tc.want)
			}
		})
	}
}

// TestKeywordMatcherNamedCapture 验证 ASCII 命名组的 [名称] 语法。
//
// 参考实现 keyword_reaction.py:8-12 用 Python 命名组 + [名称] 占位：
//
//	def _replace_capture_groups(reaction, match):
//	    for group_name, group_value in match.groupdict().items():
//	        reaction = reaction.replace(f"[{group_name}]", group_value or "")
//
// 我们第一版只支持 $1 数字语法，配置里写 [名称] 的用户完全不生效且不报错。
//
// 注意这里只能用 ASCII 组名：Go 的 regexp 不接受中文组名（实测
// `(?P<称呼>x)` 直接编译报错），中文占位由下面那条位置映射测试覆盖。
func TestKeywordMatcherNamedCapture(t *testing.T) {
	m := newKeywordMatcher([]config.KeywordRule{
		{
			Regex:    []string{`叫我(?P<who>.{1,4})就行`},
			Reaction: "对方希望你叫他[who]，回复时用这个称呼",
		},
	})

	got := m.match("以后叫我小明就行")
	if !strings.Contains(got, "叫他小明") {
		t.Errorf("[名称] 捕获组未替换，实际 = %q", got)
	}
	if strings.Contains(got, "[who]") {
		t.Errorf("占位符没被替换干净，实际 = %q", got)
	}
}

// TestKeywordMatcherChinesePlaceholder 验证中文占位按位置映射到捕获组。
//
// 这是一处**无法照抄参考实现**的语言差异，理由写在
// expandNamedCaptures 的注释里，核心是：
//
//	Go:     regexp.Compile(`(?P<称呼>x)`) → invalid named capture
//	Python: 允许中文组名
//
// 所以用户从 MaiBot 搬配置过来时，正则只能写未命名组 `(...)`，
// 但 reaction 里仍会按参考文档写 `[称呼]`。
// 按位置映射能让这类配置直接可用，不需要用户理解两种语言的差异。
func TestKeywordMatcherChinesePlaceholder(t *testing.T) {
	m := newKeywordMatcher([]config.KeywordRule{
		{
			// 未命名组：直接对齐 [称呼] 占位。
			Regex:    []string{`叫我(.{1,4})就行`},
			Reaction: "对方希望你叫他[称呼]，回复时用这个称呼",
		},
	})

	got := m.match("以后叫我小明就行")
	if !strings.Contains(got, "叫他小明") {
		t.Errorf("中文占位应映射到第 1 个捕获组，实际 = %q", got)
	}
	if strings.Contains(got, "[称呼]") {
		t.Errorf("占位符没被替换，实际 = %q", got)
	}
}

// TestKeywordMatcherMultipleChinesePlaceholders 验证多个中文占位按顺序取组。
func TestKeywordMatcherMultipleChinesePlaceholders(t *testing.T) {
	m := newKeywordMatcher([]config.KeywordRule{
		{
			Regex:    []string{`从(.{1,6})搬到(.{1,6})`},
			Reaction: "[出发地] → [目的地]",
		},
	})

	got := m.match("从北京搬到上海")
	if !strings.Contains(got, "北京 → 上海") {
		t.Errorf("多个中文占位应按顺序取值，实际 = %q", got)
	}
}

// TestKeywordPlainBracketsUntouched 验证没有捕获组时方括号文本保持原样。
//
// 这条防的是「位置映射」把正常文本吃掉：
// reaction 里写「用户发了[图片]」这种正常描述时不该被替换成空。
func TestKeywordPlainBracketsUntouched(t *testing.T) {
	m := newKeywordMatcher([]config.KeywordRule{
		{Keywords: []string{"报错"}, Reaction: "用户发了[图片]，帮他看看"},
	})

	got := m.match("报错了")
	if !strings.Contains(got, "[图片]") {
		t.Errorf("没有捕获组时方括号文本应保持原样，实际 = %q", got)
	}
}

// TestKeywordRegexStillRunsWhenReactionTextRepeats 是「漏追」bug 的回归。
//
// 第一版的判定：
//
//	already := len(reactions) > 0 && reactions[len(reactions)-1] == rule.reaction
//
// 它拿「上一次追加的 reaction 文本」当「本条规则已命中」用。
// 两条规则的 reaction 文本相同时：
//   - 规则 A 关键词命中 → 追加 "同样的话"
//   - 规则 B 关键词不命中、但正则会命中 → already 判定为真 → 直接跳过
//
// 后果是规则 B 的正则**永远不会跑**，而且不报错。
//
// 正确写法是每条规则一个独立的 matched 标志（对齐
// keyword_reaction.py:25-27），命中关键词就 continue 到下一 rule。
func TestKeywordRegexStillRunsWhenReactionTextRepeats(t *testing.T) {
	m := newKeywordMatcher([]config.KeywordRule{
		// 规则 A：关键词命中，reaction 是 "同样的话"。
		{Keywords: []string{"报错"}, Reaction: "同样的话"},
		// 规则 B：同样的 reaction 文本，关键词不命中，但正则会命中。
		{Keywords: []string{"绝对不会出现的关键词"}, Regex: []string{`崩溃(.+)`}, Reaction: "同样的话"},
	})

	got := m.match("报错之后崩溃在登录页")
	// 两条规则都命中，所以 "同样的话" 应出现两次。
	if n := strings.Count(got, "- 同样的话"); n != 2 {
		t.Errorf("应出现 2 条「同样的话」，实际 %d 条，输出 = %q", n, got)
	}
}

// TestKeywordPromptHasNoTrailingNewline 验证提示文本结尾没有换行。
//
// 参考实现 keyword_reaction.py:46-49 用 "\n".join(...)：
//
//	lines = "\n".join(f"- {reaction}" for reaction in reactions)
//	return f"【关键词反应】\n...：\n{lines}"
//
// 是 join 而不是「每条后面加换行」，所以结尾没有换行。
// 我们第一版每条都 WriteString("\n")，末尾多一个空行 ——
// 它不会报错，只是提示词里多一行空白。
func TestKeywordPromptHasNoTrailingNewline(t *testing.T) {
	m := newKeywordMatcher([]config.KeywordRule{
		{Keywords: []string{"报错"}, Reaction: "反应A"},
	})

	got := m.match("报错了")
	if got == "" {
		t.Fatal("应该命中")
	}
	if strings.HasSuffix(got, "\n") {
		t.Errorf("结尾不该有换行，实际 = %q", got)
	}

	// 完整形态逐字核对。
	want := "【关键词反应】\n最新消息命中了预设反应规则，请在回复时优先参考以下要求：\n- 反应A"
	if got != want {
		t.Errorf("输出 = %q\n期望 = %q", got, want)
	}
}

// TestKeywordKeywordPrefixesRegex 验证「关键词优先于正则」。
//
// 同一条规则里关键词与正则是 OR 关系、关键词先判，
// 命中关键词后不再跑正则（对齐 keyword_reaction.py:25-31）。
func TestKeywordKeywordPrefixesRegex(t *testing.T) {
	m := newKeywordMatcher([]config.KeywordRule{
		{
			Keywords: []string{"报错"},
			Regex:    []string{`报错(.+)`},
			Reaction: "位置=[位置]",
		},
	})

	got := m.match("报错在登录页")
	// 关键词命中就直接用原文 reaction，正则不跑，所以 [位置] 不被替换。
	if !strings.Contains(got, "位置=[位置]") {
		t.Errorf("关键词命中时不应跑正则，实际 = %q", got)
	}
}
