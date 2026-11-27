package agent

// 本文件测 internal/agent/jargon.go（§3.24 黑话上下文机械匹配注入）。
//
// 逐条对照参考 refs/MaiBot/src/maisaka/jargon_context_matcher.py：
//   - 头文案            :37  _JARGON_REFERENCE_HEADER
//   - 上限 10           :24  MAX_JARGON_REFERENCE_MATCHES
//   - 匹配 + 打分 + 排序 :349-403
//   - 输出格式          :95-96 `f"{match.content}：{match.meaning}"`

import (
	"strings"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/learning"
)

// TestMaxJargonReferenceMatchesMatchesReference 守上限 = 10。
func TestMaxJargonReferenceMatchesMatchesReference(t *testing.T) {
	if MaxJargonReferenceMatches != 10 {
		t.Errorf("MaxJargonReferenceMatches = %d，期望 10（照抄参考 :24）", MaxJargonReferenceMatches)
	}
}

// TestJargonReferenceHeaderMatchesReference 守头文案逐字相同。
//
// 参考 :37：
//
//	_JARGON_REFERENCE_HEADER = "以下释义来自当前上下文中部分词汇的猜测含义，仅作理解聊天语境的参考，不一定为真，需要根据情景理解："
//
// 一个标点都不能改：「：」是全角冒号，末尾必须有。
func TestJargonReferenceHeaderMatchesReference(t *testing.T) {
	want := "以下释义来自当前上下文中部分词汇的猜测含义，仅作理解聊天语境的参考，不一定为真，需要根据情景理解："
	if jargonReferenceHeader != want {
		t.Errorf("头文案不符：\n实际 = %q\n期望 = %q", jargonReferenceHeader, want)
	}
}

// TestBuildJargonInjectionBasic 守最基本的一条：命中就输出参考块。
func TestBuildJargonInjectionBasic(t *testing.T) {
	items := []JargonCandidate{
		{Content: "yyds", Meaning: "永远的神，表示极度推崇", Count: 10},
	}

	got := BuildJargonInjection("小红: 这个配置 yyds", items)

	if got == "" {
		t.Fatal("应命中并输出参考块")
	}
	if !strings.HasPrefix(got, "【黑话参考】\n") {
		t.Errorf("缺少【黑话参考】标题：%q", got)
	}
	if !strings.Contains(got, jargonReferenceHeader) {
		t.Errorf("缺少参考头文案：%q", got)
	}
	// 词条行格式：`{content}：{meaning}`（中文全角冒号）
	if !strings.Contains(got, "yyds：永远的神，表示极度推崇") {
		t.Errorf("词条行格式不符（应为「词：义」）：%q", got)
	}
}

// TestBuildJargonInjectionNoMatchReturnsEmpty 守「没命中返回空串」。
//
// 必须返回空串而不是空块：调用方据此跳过注入，
// 而部分服务端对空 content 的 user 消息直接 400。
func TestBuildJargonInjectionNoMatchReturnsEmpty(t *testing.T) {
	items := []JargonCandidate{{Content: "yyds", Meaning: "永远的神", Count: 10}}

	if got := BuildJargonInjection("今天天气不错，去吃饭吧", items); got != "" {
		t.Errorf("没命中应返回空串，实际 %q", got)
	}
	if got := BuildJargonInjection("", items); got != "" {
		t.Errorf("空文本应返回空串，实际 %q", got)
	}
	if got := BuildJargonInjection("有文本", nil); got != "" {
		t.Errorf("空候选应返回空串，实际 %q", got)
	}
	if got := BuildJargonInjection("   \n  \n", items); got != "" {
		t.Errorf("全空白应返回空串，实际 %q", got)
	}
}

// TestBuildJargonInjectionSubstringMatch 守子串匹配（参考 :398-399
// `_contains_mechanical_match` 就是 `normalized_term in normalized_text`）。
func TestBuildJargonInjectionSubstringMatch(t *testing.T) {
	items := []JargonCandidate{{Content: "绝绝子", Meaning: "太棒了", Count: 5}}

	// 词在句子中间也要命中。
	got := BuildJargonInjection("小红: 这家店真的绝绝子好吃", items)
	if got == "" {
		t.Error("子串匹配应命中")
	}

	// 词的片段不该命中（yyds 不能匹配 yy）。
	items2 := []JargonCandidate{{Content: "yyds", Meaning: "永远的神", Count: 5}}
	if got := BuildJargonInjection("小红: yy 一下", items2); got != "" {
		t.Errorf("不该命中更短的片段，实际 %q", got)
	}
}

// TestBuildJargonInjectionNormalizesText 守规范化（参考 :392-397
// `_normalize_match_text`：strip + lower + 空白折叠）。
func TestBuildJargonInjectionNormalizesText(t *testing.T) {
	items := []JargonCandidate{{Content: "YYDS", Meaning: "永远的神", Count: 5}}

	// 文本里是小写、候选是大写 → 仍应命中。
	got := BuildJargonInjection("小明: 这波 yyds", items)
	if got == "" {
		t.Error("大小写不同时应命中（两边都 lower）")
	}
	// 输出保留候选的原始大小写。
	if !strings.Contains(got, "YYDS：") {
		t.Errorf("输出应保留候选原文大小写：%q", got)
	}

	// 文本里的多余空白应被折叠（"永远  的 神" vs "永远的 神" 不该因空白差异漏掉）。
	items2 := []JargonCandidate{{Content: "永远 的 神", Meaning: "m", Count: 5}}
	if got := BuildJargonInjection("小红: 永远   的   神", items2); got == "" {
		t.Error("连续空白应折叠后命中")
	}
}

// TestBuildJargonInjectionCapsAtTen 守上限 10（参考 :403 `[:normalized_limit]`）。
func TestBuildJargonInjectionCapsAtTen(t *testing.T) {
	// 造 15 条都能命中的候选。
	items := make([]JargonCandidate, 15)
	var b strings.Builder
	b.WriteString("小明: ")
	for i := 0; i < 15; i++ {
		items[i] = JargonCandidate{
			Content: "词" + string(rune('A'+i)),
			Meaning: "含义" + string(rune('A'+i)),
			Count:   10,
		}
		b.WriteString(items[i].Content)
		b.WriteString(" ")
	}

	got := BuildJargonInjection(b.String(), items)

	// 头 + 【黑话参考】 + 最多 10 条词条行。
	lines := strings.Split(strings.TrimPrefix(got, "【黑话参考】\n"), "\n")
	// 第一行是头文案，之后是词条行。
	wordLines := 0
	for _, line := range lines[1:] {
		if strings.Contains(line, "：") {
			wordLines++
		}
	}
	if wordLines > MaxJargonReferenceMatches {
		t.Errorf("词条行数 = %d，期望 <= %d", wordLines, MaxJargonReferenceMatches)
	}
	if wordLines != MaxJargonReferenceMatches {
		t.Errorf("词条行数 = %d，期望正好 %d（15 条候选都命中）", wordLines, MaxJargonReferenceMatches)
	}
}

// TestBuildJargonInjectionScoresByCount 守打分：count 高的排前面。
//
// 参考 :355 `return candidate_count + high_frequency_score - first_message_index * 0.01`
// 我们没有高频词表，所以 high_frequency_score 恒为 0。
func TestBuildJargonInjectionScoresByCount(t *testing.T) {
	items := []JargonCandidate{
		{Content: "低分词", Meaning: "m1", Count: 4},
		{Content: "高分词", Meaning: "m2", Count: 100},
		{Content: "中分词", Meaning: "m3", Count: 25},
	}

	got := BuildJargonInjection("小明: 低分词 高分词 中分词", items)

	hi := strings.Index(got, "高分词：")
	mid := strings.Index(got, "中分词：")
	lo := strings.Index(got, "低分词：")
	if hi < 0 || mid < 0 || lo < 0 {
		t.Fatalf("三条都该命中：%q", got)
	}
	if !(hi < mid && mid < lo) {
		t.Errorf("排序不对（应按 count 降序）：high=%d mid=%d low=%d\n%s", hi, mid, lo, got)
	}
}

// TestBuildJargonInjectionPenalizesLatePosition 守位置罚分
// （参考 :362 `- first_message_index * 0.01`）。
//
// 两条 count 相同时，先出现的那条排前面。
func TestBuildJargonInjectionPenalizesLatePosition(t *testing.T) {
	items := []JargonCandidate{
		{Content: "晚出现", Meaning: "m2", Count: 10},
		{Content: "早出现", Meaning: "m1", Count: 10},
	}

	got := BuildJargonInjection("小明: 早出现\n小红: 晚出现", items)

	early := strings.Index(got, "早出现：")
	late := strings.Index(got, "晚出现：")
	if early < 0 || late < 0 {
		t.Fatalf("两条都该命中：%q", got)
	}
	if early > late {
		t.Errorf("先出现的那条应排前面：early=%d late=%d\n%s", early, late, got)
	}
}

// TestBuildJargonInjectionDedupesByContent 守同一条黑话只输出一次
// （参考 :380-382 `matches_by_content` 字典）。
func TestBuildJargonInjectionDedupesByContent(t *testing.T) {
	items := []JargonCandidate{{Content: "yyds", Meaning: "永远的神", Count: 10}}

	// 文本里出现三次同一个词。
	got := BuildJargonInjection("甲: yyds\n乙: yyds 啊\n丙: yyds", items)

	if n := strings.Count(got, "yyds："); n != 1 {
		t.Errorf("同一词条出现 %d 次，期望 1 次（按 content 去重）\n%s", n, got)
	}
}

// TestBuildJargonInjectionSkipsEmptyFields 守「词或义为空时不注入」。
//
// 空含义的词条注入出去只会浪费上下文（参考的 SQL 就带 `meaning != ""`）。
func TestBuildJargonInjectionSkipsEmptyFields(t *testing.T) {
	items := []JargonCandidate{
		{Content: "", Meaning: "有义无词", Count: 10},
		{Content: "有词无义", Meaning: "", Count: 10},
		{Content: "  ", Meaning: "  ", Count: 10},
	}

	if got := BuildJargonInjection("有义无词 有词无义", items); got != "" {
		t.Errorf("词或义为空时不该注入，实际 %q", got)
	}
}

// TestBuildJargonInjectionLongerContentFirstOnTie 守排序的最后一级：
// 分数与位置都相同时长词优先（参考 `-len(item.content)`）。
func TestBuildJargonInjectionLongerContentFirstOnTie(t *testing.T) {
	items := []JargonCandidate{
		{Content: "绝", Meaning: "m1", Count: 10},
		{Content: "绝绝子", Meaning: "m2", Count: 10},
	}

	got := BuildJargonInjection("小明: 绝绝子", items)

	short := strings.Index(got, "绝：")
	long := strings.Index(got, "绝绝子：")
	if long < 0 {
		t.Fatalf("长词该命中：%q", got)
	}
	if short >= 0 && short < long {
		t.Errorf("长词应排前（更具体）：short=%d long=%d\n%s", short, long, got)
	}
}

// TestJargonItemsFromLearning 守 learning → agent 的类型转换。
func TestJargonItemsFromLearning(t *testing.T) {
	in := []learning.JargonCandidate{
		{Content: "yyds", Meaning: "永远的神", Count: 10},
		{Content: "xswl", Meaning: "笑死我了", Count: 4},
	}

	got := JargonItemsFromLearning(in)
	if len(got) != 2 {
		t.Fatalf("条数 = %d，期望 2", len(got))
	}
	for i := range in {
		if got[i].Content != in[i].Content ||
			got[i].Meaning != in[i].Meaning ||
			got[i].Count != in[i].Count {
			t.Errorf("第 %d 条转换丢失字段: %+v vs %+v", i, got[i], in[i])
		}
	}
	if out := JargonItemsFromLearning(nil); out != nil {
		t.Errorf("nil 应返回 nil，实际 %v", out)
	}
}

// TestJargonMatchScoreFormula 守打分公式的数值逐项对照。
//
// 参考 :355-362（我们无高频词表，high_frequency_score = 0）：
//
//	return candidate_count + 0 - first_message_index * 0.01
func TestJargonMatchScoreFormula(t *testing.T) {
	cases := []struct {
		count int
		index int
		want  float64
	}{
		{10, 0, 10},
		{10, 1, 9.99},
		{10, 2, 9.98},
		{4, 5, 3.95},
		{100, 10, 99.9},
		{0, 0, 0},
	}
	for _, tc := range cases {
		got := jargonMatchScore(tc.count, tc.index)
		if diff := got - tc.want; diff > 1e-9 || diff < -1e-9 {
			t.Errorf("jargonMatchScore(%d, %d) = %v，期望 %v", tc.count, tc.index, got, tc.want)
		}
	}
}

// TestNormalizeMatchText 守规范化口径（参考 :392-397）。
func TestNormalizeMatchText(t *testing.T) {
	cases := map[string]string{
		"  YYDS  ":  "yyds",
		"永远  的   神": "永远 的 神",
		"":          "",
		"   ":       "",
		"a\tb\nc":   "a b c",
	}
	for in, want := range cases {
		if got := normalizeMatchText(in); got != want {
			t.Errorf("normalizeMatchText(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// TestUserTextLines 守按行切分（近似「一条消息一行」）。
func TestUserTextLines(t *testing.T) {
	got := userTextLines("甲: 你好\n\n乙: 你好啊\n   \n")
	if len(got) != 2 {
		t.Fatalf("行数 = %d，期望 2（空行丢弃）；实际 %v", len(got), got)
	}
	if got[0] != "甲: 你好" || got[1] != "乙: 你好啊" {
		t.Errorf("切分结果不符: %v", got)
	}
	if got := userTextLines("   "); got != nil {
		t.Errorf("全空白应返回 nil，实际 %v", got)
	}
}

// TestBuildJargonInjectionExcludesBotSelfText 守「机器人自己的发言不参与匹配」。
//
// 参考 :365-403 `_extract_other_user_texts` 里 `if message.source_kind != "user": continue`
// 与 `is_bot_self(...)` 双重排除。
//
// 我们的入口是纯文本（没有消息来源信息），所以这一条由调用方保证：
// 调用方只应把 USER 文本传进来。这里用一条测试把这个契约写下来，
// 防止后来人把整段渲染历史直接丢进来（那会把木木自己说过的话也算作证据）。
func TestBuildJargonInjectionContractOnlyUserText(t *testing.T) {
	items := []JargonCandidate{{Content: "yyds", Meaning: "永远的神", Count: 10}}

	// 调用方传「只有用户发言」→ 命中。
	if got := BuildJargonInjection("小红: 这个 yyds", items); got == "" {
		t.Error("用户发言应参与匹配")
	}

	// 如果调用方错误地把机器人发言也传进来，函数本身拦不住 ——
	// 这是接口设计上的已知边界。用注释与这条测试提醒调用方。
	// 契约：BuildJargonInjection 的入参只包含其他用户的文本。
}
