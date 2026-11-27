package mock_test

// 黑话注入的端到端回归。
//
// 这条测试守的是一个**曾经完全断掉的链路**：
// 黑话的含义由 4/8/25/100 四个阈值触发推断（每次推断调三次模型），
// 但推断出的含义在此之前**没有任何注入路径** —— 只进库和管理页，
// 对机器人行为零影响。推断花的模型调用 100% 白费。
//
// docs/align/06 §3.8 把它记为 P0：「4/8/25/100 推断出的含义 100% 无出口」。
//
// 现在链路是：
//   库里 is_jargon=1 且 meaning<>' 的黑话
//     → store.ListJargonCandidates（SQL 筛 is_jargon + 会话 scope）
//     → learning.JargonCandidatesFrom（转 agent 传参类型）
//     → agent.BuildJargonInjection（子串匹配 + 打分 + 上限 10）
//     → PlannerInjections.Jargons
//     → BuildPlannerMessagesWithInjections（历史之后、当前时间之前的一条 user 消息）

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/mock"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// seedJargon 往库里播一条「已判定为黑话且有含义」的记录。
//
// 必须同时把 is_jargon 置真：注入侧的 SQL 筛选条件就是
// `is_jargon = 1 AND meaning <> ''`（对齐参考
// jargon_context_matcher.py:191-216）。只写 meaning 而不置 is_jargon
// 的记录**不会**被注入 —— 那是「误把普通词当黑话」的防线。
func seedJargon(t *testing.T, h *mock.Harness, content, meaning, sessionID string, count int) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().Unix()

	j := &store.Jargon{
		Content:   content,
		Meaning:   meaning,
		SessionID: sessionID,
		Count:     count,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := h.DB.Memory().SaveJargon(ctx, j); err != nil {
		t.Fatalf("播种黑话 %q 失败: %v", content, err)
	}
	got, err := h.DB.Memory().GetJargon(ctx, content)
	if err != nil || got == nil {
		t.Fatalf("读回黑话 %q 失败: %v", content, err)
	}
	if err := h.DB.Memory().UpdateJargonMeaning(ctx, got.ID,
		store.JargonVerdict{Meaning: meaning, IsJargon: true}, got.Count, now); err != nil {
		t.Fatalf("标记黑话 %q 失败: %v", content, err)
	}
}

// TestJargonInjectionReachesPlanner 是黑话注入的端到端回归。
//
// 断言三件事，缺一不可：
//  1. 命中词出现在 Planner 请求里（否则整条链路白做）；
//  2. 含义也出现（只注入词没有意义 —— 模型本来就看得到那个词）；
//  3. 注入块位置在「历史之后、当前时间之前」（放错位置会让模型
//     把它当成很早以前的事，或当成对整段会话的通用词汇表）。
func TestJargonInjectionReachesPlanner(t *testing.T) {
	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: func(cfg *config.Config) {
			cfg.Learning.JargonEnabled = true
		},
		Planner: func(_ *mock.RecordedRequest, _ int) *mock.Reply {
			return mock.ToolReply("wait", `{}`)
		},
	})

	seedJargon(t, h, "yyds", "永远的神，用来夸人或夸事", "", 10)

	h.SendMessage("这把操作有点 yyds 啊", true)
	if !h.WaitForLLMCalls(1, 10*time.Second) {
		t.Fatal("没有触发模型调用")
	}

	reqs := h.PlannerRequests()
	if len(reqs) == 0 {
		t.Fatal("应有 Planner 请求")
	}
	req := reqs[0]

	var sawContent, sawMeaning bool
	var jargonIdx, timeIdx = -1, -1
	for i, m := range req.Messages {
		text := m.ContentText()
		if strings.Contains(text, "yyds") && strings.Contains(text, "永远的神") {
			sawContent = true
			sawMeaning = true
			if jargonIdx < 0 {
				jargonIdx = i
			}
		}
		if strings.Contains(text, "当前时间") && timeIdx < 0 {
			timeIdx = i
		}
	}
	if !sawContent {
		t.Fatalf("命中的黑话没有进 Planner 请求 —— 注入链路断了。消息列表：\n%s",
			dumpText(req))
	}
	if !sawMeaning {
		t.Errorf("含义没进请求（只有词没有义，模型本来就看得到那个词）：\n%s", dumpText(req))
	}

	// 位置断言：黑话块必须在「当前时间」之前。
	//
	// 这里不断言「历史之后」的精确下标 —— 历史条数取决于防抖
	// 与上下文恢复，脆弱；而「在时间之前」抓住了真正的风险：
	// 放到最后会被 PLANNER_FINAL_USER_REMINDER 盖过权重。
	if jargonIdx >= 0 && timeIdx >= 0 && jargonIdx > timeIdx {
		t.Errorf("黑话块（第 %d 条）应在当前时间（第 %d 条）之前", jargonIdx, timeIdx)
	}
}

// TestJargonInjectionSkipsNonJargon 守「is_jargon=false 的词不注入」。
//
// 这是「误把普通词当黑话」的防线：没有它，库里每一条学到过的普通词
// 都会在它出现时被塞进 Planner 上下文，而那个注入块的位置权重很高
// （紧挨当前时间），会把真正有用的信息挤掉。
func TestJargonInjectionSkipsNonJargon(t *testing.T) {
	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: func(cfg *config.Config) {
			cfg.Learning.JargonEnabled = true
		},
		Planner: func(_ *mock.RecordedRequest, _ int) *mock.Reply {
			return mock.ToolReply("wait", `{}`)
		},
	})

	// 直接写库，**不**置 is_jargon —— 模拟「compare 判定它不是黑话」。
	ctx := context.Background()
	now := time.Now().Unix()
	if err := h.DB.Memory().SaveJargon(ctx, &store.Jargon{
		Content: "确实", Meaning: "表示同意", SessionID: "", Count: 50,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("播种失败: %v", err)
	}

	h.SendMessage("确实是这样", true)
	if !h.WaitForLLMCalls(1, 10*time.Second) {
		t.Fatal("没有触发模型调用")
	}

	reqs := h.PlannerRequests()
	if len(reqs) == 0 {
		t.Fatal("应有 Planner 请求")
	}
	if strings.Contains(dumpText(reqs[0]), "【黑话参考】") {
		t.Errorf("is_jargon=false 的词不该被注入：\n%s", dumpText(reqs[0]))
	}
}

// TestJargonInjectionDisabledByConfig 守「学习开关关掉时不查库、不注入」。
//
// 关掉开关时查库是纯浪费（每轮 Planner 一次热路径），
// 而且会让「我没开黑话学习，为什么上下文里有词义表」变得无法解释。
func TestJargonInjectionDisabledByConfig(t *testing.T) {
	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: func(cfg *config.Config) {
			cfg.Learning.JargonEnabled = false
		},
		Planner: func(_ *mock.RecordedRequest, _ int) *mock.Reply {
			return mock.ToolReply("wait", `{}`)
		},
	})

	seedJargon(t, h, "yyds", "永远的神", "", 10)

	h.SendMessage("这把操作有点 yyds 啊", true)
	if !h.WaitForLLMCalls(1, 10*time.Second) {
		t.Fatal("没有触发模型调用")
	}

	reqs := h.PlannerRequests()
	if len(reqs) == 0 {
		t.Fatal("应有 Planner 请求")
	}
	if strings.Contains(dumpText(reqs[0]), "【黑话参考】") {
		t.Errorf("jargon_enabled=false 时不该注入：\n%s", dumpText(reqs[0]))
	}
}