package agent

// 上下文闭环的单元测试：摘要注入（compaction）与排队合并。
//
// 对应 docs/align/02 §2.2 与 06 §3.1/§3.2：
//   - 裁切后的回想必须注入 Planner 请求（原来只写库，模型永远看不到）
//   - 摘要闸门忙时改为排队合并，不能整批丢弃

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/memory"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/tool"
)

// newSummaryTestRuntime 造一个只带摘要相关字段的 Runtime。
//
// 不调用 NewRuntime：那会起 run 协程、连数据库、恢复上下文，
// 这里要测的是纯逻辑（注入位置、排队合并）。
//
// summarizer 用一个「空实现」：memory.NewSummarizer 的依赖
// （LLM 客户端 / 数据库 / 向量）传 nil —— 这些测试都不会真的调它，
// 只是让 queueSummary 的 `summarizer == nil` 早退分支不成立。
func newSummaryTestRuntime(t *testing.T) *Runtime {
	t.Helper()
	cfg := newTestConfig()
	cfg.Memory.Enabled = true
	cfg.Memory.SummaryEnabled = true
	cfg.Memory.SummaryMinMessages = 1
	store := config.Wrap(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &Runtime{
		cfg:           store,
		prompts:       newTestPromptManager(t),
		toolState:     &State{},
		log:           logx.Get("agent.test"),
		summaryResult: make(chan summaryOutcome, 4),
		summarizer:    memory.NewSummarizer(store, nil, nil, nil),
		ctx:           ctx,
	}
}

// TestSummaryInjectedBeforeHistory 守「常驻摘要插在历史之前」。
//
// 参考实现 reasoning_engine.py:1446-1474：
//
//	final_history = [summary, *history]
//
// 摘要承载「被裁掉那段原文的结论」，所以必须在最早的位置 ——
// 放在历史之后会被模型当成「刚才发生的事」。
func TestSummaryInjectedBeforeHistory(t *testing.T) {
	b := newTestPromptBuilder(t, newTestConfig())
	base := time.Date(2026, 10, 21, 13, 0, 0, 0, time.UTC)
	history := []*domain.Message{{
		MessageID: "m-1", UserID: "u1", UserName: "小明",
		PlainText: "第一句", ReceivedAt: base,
	}}
	summary := "【聊天回想-内部参考】\n之前聊过要去看电影。"

	msgs, err := b.BuildPlannerMessagesWithInjections(
		true, history, nil, base.Add(time.Minute), tool.NewRegistry(),
		PlannerInjections{Summary: summary},
	)
	if err != nil {
		t.Fatalf("组装失败: %v", err)
	}

	var summaryIdx, historyIdx int = -1, -1
	for i, m := range msgs {
		if strings.Contains(m.Content, "【聊天回想-内部参考】") {
			summaryIdx = i
		}
		if strings.Contains(m.Content, `msg_id="m-1"`) {
			historyIdx = i
		}
	}
	if summaryIdx < 0 {
		t.Fatal("摘要没被注入")
	}
	if historyIdx < 0 {
		t.Fatal("历史没被注入")
	}
	if summaryIdx >= historyIdx {
		t.Errorf("摘要应在历史之前（摘要=%d 历史=%d）", summaryIdx, historyIdx)
	}
	// 摘要紧贴 system 之后：中间插别的消息会削弱「这是背景」的语义。
	if summaryIdx != 1 {
		t.Errorf("摘要应在 system 之后的第一条，实际第 %d 条", summaryIdx)
	}
}

// TestSummaryEmptyNotInjected 守「空摘要不产生空消息」。
//
// 发一条内容为空的 user 消息，部分服务端直接 400。
func TestSummaryEmptyNotInjected(t *testing.T) {
	b := newTestPromptBuilder(t, newTestConfig())
	msgs, err := b.BuildPlannerMessagesWithInjections(
		true, nil, nil, time.Now(), tool.NewRegistry(),
		PlannerInjections{Summary: "   "},
	)
	if err != nil {
		t.Fatalf("组装失败: %v", err)
	}
	for _, m := range msgs {
		if strings.TrimSpace(m.Content) == "" {
			t.Errorf("出现了空的 user 消息：%+v", m)
		}
	}
}

// TestApplySummaryOutcomeStoresLatest 守「只保留最新一条摘要」。
//
// 参考实现是单条滚动状态（ContextSummaryMessage）。
// 累积成几十条会把上下文吃掉，而且旧摘要与新摘要互相矛盾。
func TestApplySummaryOutcomeStoresLatest(t *testing.T) {
	r := newSummaryTestRuntime(t)

	r.applySummaryOutcome(summaryOutcome{text: "第一条摘要", at: time.Now()})
	if r.summaryText != "第一条摘要" {
		t.Errorf("summaryText = %q", r.summaryText)
	}
	r.applySummaryOutcome(summaryOutcome{text: "第二条摘要", at: time.Now()})
	if r.summaryText != "第二条摘要" {
		t.Errorf("应只保留最新一条，实际 %q", r.summaryText)
	}

	// 空结果不能覆盖已有摘要：摘要失败时上一份仍然有效。
	// 对应参考实现 compaction.py:197-198 的 previous_summary 语义。
	r.applySummaryOutcome(summaryOutcome{})
	if r.summaryText != "第二条摘要" {
		t.Errorf("失败不该清掉上一份摘要，实际 %q", r.summaryText)
	}
}

// TestQueueSummaryQueuesWhenBusy 守「摘要忙时排队而不是丢弃」。
//
// 旧代码是 `if r.summarizing { return }` —— 被裁的那批既进不了摘要、
// 也已经从 history 里删了，永久消失。
func TestQueueSummaryQueuesWhenBusy(t *testing.T) {
	r := newSummaryTestRuntime(t)
	// 模拟「当前正在摘要」。
	r.summarizing = true

	removed := []*domain.Message{
		{MessageID: "m1", PlainText: "被裁掉的第一条"},
		{MessageID: "m2", PlainText: "被裁掉的第二条"},
	}
	r.queueSummary(removed)

	if len(r.pendingSummary) != 2 {
		t.Fatalf("排队条数 = %d，期望 2（不能丢）", len(r.pendingSummary))
	}

	// 再裁一批：继续合并，不是覆盖。
	r.queueSummary([]*domain.Message{{MessageID: "m3", PlainText: "第三条"}})
	if len(r.pendingSummary) != 3 {
		t.Errorf("排队条数 = %d，期望 3（应合并而不是覆盖）", len(r.pendingSummary))
	}
}

// TestQueueSummarySkipsBelowMinMessages 守「不足最小条数不触发摘要」。
//
// 这是既有行为（SummaryMinMessages），别让排队改造把它破坏掉。
func TestQueueSummarySkipsBelowMinMessages(t *testing.T) {
	r := newSummaryTestRuntime(t)
	r.cfg = config.Wrap(func() *config.Config {
		c := newTestConfig()
		c.Memory.Enabled = true
		c.Memory.SummaryEnabled = true
		c.Memory.SummaryMinMessages = 5
		return c
	}())
	r.summarizing = true

	r.queueSummary([]*domain.Message{{MessageID: "m1"}, {MessageID: "m2"}})
	if len(r.pendingSummary) != 0 {
		t.Errorf("不足最小条数时不该排队，实际 %d 条", len(r.pendingSummary))
	}
}

// TestQueueSummarySkipsWhenDisabled 守「开关关闭时不摘要」。
func TestQueueSummarySkipsWhenDisabled(t *testing.T) {
	r := newSummaryTestRuntime(t)
	c := newTestConfig()
	c.Memory.Enabled = true
	c.Memory.SummaryEnabled = false
	r.cfg = config.Wrap(c)
	r.summarizing = true

	r.queueSummary([]*domain.Message{{MessageID: "m1"}})
	if len(r.pendingSummary) != 0 {
		t.Errorf("摘要关闭时不该排队，实际 %d 条", len(r.pendingSummary))
	}
}

// TestApplySummaryOutcomeDrainsQueue 守「当前这把完成后放行排队的那批」。
//
// 只排队不放行的话，pendingSummary 会无限增长、摘要永远停在第一批，
// 而历史一直在被裁 —— 越用越「失忆」。
func TestApplySummaryOutcomeDrainsQueue(t *testing.T) {
	r := newSummaryTestRuntime(t)
	r.summarizing = true
	r.pendingSummary = []*domain.Message{{MessageID: "m1"}, {MessageID: "m2"}}

	// 不真的起 goroutine 摘要（summarizer 为 nil），只验证「排队被取走 + 闸门放开」。
	// startSummary 在 batch 为空时会自己放行，这里给 nil summarizer 走的是
	// 同一条「失败也要放行」的路径。
	r.summarizing = false // applySummaryOutcome 会把它置回 true 再由 startSummary 处理
	r.applySummaryOutcome(summaryOutcome{text: "结果"})

	if len(r.pendingSummary) != 0 {
		t.Errorf("排队应被取走，剩余 %d 条", len(r.pendingSummary))
	}
	// 没有 summarizer 时 startSummary 会立刻放行闸门。
	if r.summarizing {
		t.Error("排队放行后闸门应回到空闲（summarizer 为 nil 时立即返回）")
	}
}

// TestTrimHistoryTriggersSummary 守「裁切时把被裁的那段交给摘要」。
//
// 这是整条链路的入口：不调用 queueSummary 的话，回想永远不会生成，
// 也不会注入 —— 表现为「既没有原文，也没有摘要」。
func TestTrimHistoryTriggersSummary(t *testing.T) {
	r := newSummaryTestRuntime(t)
	c := newTestConfig()
	c.Chat.MaxContextSize = 10
	c.Memory.Enabled = true
	c.Memory.SummaryEnabled = true
	c.Memory.SummaryMinMessages = 1
	r.cfg = config.Wrap(c)
	r.isGroup = true
	r.summarizing = true // 借「忙」来观察排队，避开真的调模型

	// 造 12 条历史：超过上限 10 就会裁。
	for i := 0; i < 12; i++ {
		r.history = append(r.history, &domain.Message{
			MessageID:  "m" + string(rune('0'+i)),
			PlainText:  "内容",
			ReceivedAt: time.Now().Add(time.Duration(i) * time.Second),
		})
	}
	r.trimHistory()

	if len(r.history) >= 12 {
		t.Fatalf("历史没被裁，仍 %d 条", len(r.history))
	}
	if len(r.pendingSummary) == 0 {
		t.Error("被裁掉的消息没有交给摘要（回想永远不会生成）")
	}
}
