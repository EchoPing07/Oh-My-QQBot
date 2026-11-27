package learning

import (
	"strings"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/llm"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
)

// TestIsPromptExampleStyle 逐条对照参考的三条黑名单。
//
// 参考 refs/MaiBot/src/learners/expression_style_utils.py:4-10：
//
//	PROMPT_EXAMPLE_EXPRESSION_STYLES = {"我嘞个xxxx", "对对对", "这么强！"}
//
// 判断链路是 normalize（去「使用」前缀 + trim）→ 精确比对。
func TestIsPromptExampleStyle(t *testing.T) {
	cases := []struct {
		name  string
		style string
		want  bool
	}{
		// 三条黑名单本体。
		{"我嘞个xxxx", "我嘞个xxxx", true},
		{"对对对", "对对对", true},
		{"这么强！", "这么强！", true},

		// 模型照抄提示词示例时会带「使用」前缀 —— 必须先规范化再判。
		{"带使用前缀的我嘞个xxxx", "使用 我嘞个xxxx", true},
		{"带使用前缀的对对对", "使用 对对对", true},
		{"带使用前缀的这么强", "使用 这么强！", true},

		// 前后空白不影响。
		{"前后空白", "  对对对  ", true},

		// 正常表达不能误杀。
		{"正常表达", "我嘞个去", false},
		{"对的", "对的", false},
		{"这么强", "这么强", false}, // 少了感叹号，参考是精确比对 ⇒ 放行
		{"对", "对", false},
		{"我嘞个xxxx啊", "我嘞个xxxx啊", false}, // 参考精确比对 ⇒ 变体放行
		{"空串", "", false},
		{"纯空白", "   ", false},
		{"使用但无内容", "使用", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsPromptExampleStyle(tc.style); got != tc.want {
				t.Errorf("IsPromptExampleStyle(%q) = %v，期望 %v", tc.style, got, tc.want)
			}
		})
	}
}

// TestPromptExampleStylesAreExactlyThree 守「三条，一条不多一条不少，且逐字相同」。
//
// 谁改了这三条里的任何字符，这条测试都会红 —— 参考实现是精确字符串，
// 多一个空格（比如把「这么强！」写成「这么强!」）就再也挡不住泄漏了。
func TestPromptExampleStylesAreExactlyThree(t *testing.T) {
	if len(promptExampleExpressionStyles) != 3 {
		t.Fatalf("黑名单条数 = %d，期望 3", len(promptExampleExpressionStyles))
	}
	want := []string{"我嘞个xxxx", "对对对", "这么强！"}
	for _, w := range want {
		if _, ok := promptExampleExpressionStyles[w]; !ok {
			t.Errorf("黑名单里缺少 %q（逐字比对，标点也算）", w)
		}
	}
}

// TestFilterExpressionItemsDropsPromptExamples 守「入库前那一道」。
//
// 参考 maisaka_expression_selector.py:98-103 在加载候选时就过滤；
// 我们对应的位置是 Learner.filterExpressions（入库前）。
func TestFilterExpressionItemsDropsPromptExamples(t *testing.T) {
	items := []ExpressionItem{
		{Situation: "表示惊叹", Style: "我嘞个xxxx", SourceID: "1"},
		{Situation: "表示同意", Style: "对对对", SourceID: "2"},
		{Situation: "表示佩服", Style: "这么强！", SourceID: "3"},
		{Situation: "表示无语", Style: "我嘞个去", SourceID: "4"}, // 正常
	}

	got := FilterExpressionItems(items)
	if len(got) != 1 {
		t.Fatalf("过滤后剩 %d 条，期望 1；实际 %+v", len(got), got)
	}
	if got[0].Style != "我嘞个去" {
		t.Errorf("留下的 = %q，期望 我嘞个去", got[0].Style)
	}
}

// TestFilterPromptExampleStylesOnRenderedLines 守「注入前那一道」。
//
// 为什么注入侧也必须过滤：历史库里已经存下的脏数据只能靠这一侧兜住。
// 参考同样在两处过滤（加载候选时 + hook 返回值时），不是只做一处。
func TestFilterPromptExampleStylesOnRenderedLines(t *testing.T) {
	// agent.formatExpression 产出的形态：当「X」时，可以「Y」
	lines := []string{
		"当「表示惊叹」时，可以「我嘞个xxxx」",
		"当「表示同意」时，可以「对对对」",
		"当「表示佩服」时，可以「这么强！」",
		"当「表示无语」时，可以「我嘞个去」",
	}

	got := FilterPromptExampleStyles(lines)
	if len(got) != 1 {
		t.Fatalf("过滤后剩 %d 行，期望 1；实际 %v", len(got), got)
	}
	if !strings.Contains(got[0], "我嘞个去") {
		t.Errorf("留下的 = %q", got[0])
	}
}

// TestFilterPromptExampleStylesKeepsEmpty 守边界：空输入不 panic，空行不误删。
func TestFilterPromptExampleStylesKeepsEmpty(t *testing.T) {
	if got := FilterPromptExampleStyles(nil); got != nil {
		t.Errorf("nil 输入应返回 nil，实际 %v", got)
	}
	lines := []string{"", "当「X」时，可以「正常的说法」"}
	got := FilterPromptExampleStyles(lines)
	if len(got) != 2 {
		t.Errorf("空行不该被删（它由上层跳过），实际剩 %v", got)
	}
}

// TestLearnExpressionsDropsPromptExamplesBeforeUpsert 是端到端版：
// 确认「这三条示例不会被学习入库」。
//
// 用假模型返回三条示例 + 一条正常，断言库里只有那一条。
func TestLearnExpressionsDropsPromptExamplesBeforeUpsert(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()

	srv, _ := newInferenceServer(t, []string{
		`[{"situation":"表示惊叹","style":"我嘞个xxxx","source_id":"1"},` +
			`{"situation":"表示同意","style":"对对对","source_id":"1"},` +
			`{"situation":"表示佩服","style":"这么强！","source_id":"1"},` +
			`{"situation":"表示无语","style":"我嘞个去","source_id":"1"}]`,
	})

	l := New(Options{Config: config.Wrap(testConfig(srv.URL)), LLM: llm.New(config.Wrap(testConfig(srv.URL))), Store: db})

	sourceByID := map[string]string{"1": "[source_id:1] 小明: 我嘞个去"}
	n, err := l.learnExpressions(ctx, "sess-1", "聊天记录", sourceByID, nil)
	if err != nil {
		t.Fatalf("学习失败: %v", err)
	}
	if n != 1 {
		t.Errorf("入库条数 = %d，期望 1（三条示例被过滤）", n)
	}

	list, err := db.Memory().ListExpressions(ctx, "sess-1", 20)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("库里有 %d 条，期望 1", len(list))
	}
	if list[0].Style != "我嘞个去" {
		t.Errorf("入库的 = %q，期望 我嘞个去", list[0].Style)
	}
}

// TestBlacklistFiltersBySourceUser 守「黑名单按来源消息的真实用户过滤」。
//
// 对应参考实现 expression_learner.py:709-716：按 source_id 找到那条原始消息，
// 用它真实的 platform + user_id 匹配黑名单。
//
// 这条测试防三个具体缺陷：
//  1. 按显示名匹配（重名会误伤另一个「小明」）；
//  2. 整批丢弃（一批 100 条里被屏蔽的人说了 3 条，其余 97 条也跟着废）；
//  3. 平台不匹配（不同平台用户 ID 可能撞号）。
func TestBlacklistFiltersBySourceUser(t *testing.T) {
	cfg := config.Default()
	cfg.Bot.Platform = "qq"
	cfg.Learning.LearningBlacklist = []config.LearningBlacklistUser{
		{Platform: "qq", UserID: "u-banned"},
		// 另一个平台的同号用户不该被误伤。
		{Platform: "telegram", UserID: "u-other"},
	}
	l := &Learner{cfg: config.Wrap(cfg), log: logx.Get("test")}

	items := []ExpressionItem{
		{SourceID: "1", Situation: "被屏蔽的人说的", Style: "嘿"},
		{SourceID: "2", Situation: "正常人的", Style: "哈"},
		{SourceID: "3", Situation: "被屏蔽的人说的", Style: "哟"},
	}
	sourceByID := map[string]string{"1": "line1", "2": "line2", "3": "line3"}
	sourceUserID := map[string]string{"1": "u-banned", "2": "u-ok", "3": "u-banned"}

	got := l.filterExpressions(items, sourceByID, sourceUserID)
	if len(got) != 1 {
		t.Fatalf("只剩 1 条，实际 %d：%+v", len(got), got)
	}
	if got[0].SourceID != "2" {
		t.Errorf("留下的应是正常人那条，实际 %+v", got[0])
	}
}

// TestBlacklistEmptyKeepsEverything 守「没配黑名单时一条都不少」。
func TestBlacklistEmptyKeepsEverything(t *testing.T) {
	cfg := config.Default()
	cfg.Bot.Platform = "qq"
	l := &Learner{cfg: config.Wrap(cfg), log: logx.Get("test")}

	items := []ExpressionItem{
		{SourceID: "1", Situation: "s1", Style: "a"},
		{SourceID: "2", Situation: "s2", Style: "b"},
	}
	got := l.filterExpressions(items,
		map[string]string{"1": "l1", "2": "l2"},
		map[string]string{"1": "u1", "2": "u2"})
	if len(got) != 2 {
		t.Errorf("没配黑名单时不该丢任何一条，实际 %d", len(got))
	}
}

// TestBlacklistOtherPlatformIgnored 守「别的平台的同号用户不误伤」。
//
// 不同平台的用户 ID 命名空间不同，可能真的撞号。
// 只按 UserID 匹配会把另一个平台的同号用户也屏蔽掉。
func TestBlacklistOtherPlatformIgnored(t *testing.T) {
	cfg := config.Default()
	cfg.Bot.Platform = "qq"
	cfg.Learning.LearningBlacklist = []config.LearningBlacklistUser{
		{Platform: "telegram", UserID: "u-same"},
	}
	l := &Learner{cfg: config.Wrap(cfg), log: logx.Get("test")}

	items := []ExpressionItem{{SourceID: "1", Situation: "s", Style: "a"}}
	got := l.filterExpressions(items,
		map[string]string{"1": "l1"},
		map[string]string{"1": "u-same"})
	if len(got) != 1 {
		t.Error("qq 平台的黑名单不该被 telegram 的同号条目命中")
	}
}