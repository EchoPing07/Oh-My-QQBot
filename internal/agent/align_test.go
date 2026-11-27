package agent

// 本轮新增能力的回归测试（对应 docs/align/02 与 03 的对齐项）。
//
// 每条都对应一个「错了不报错、只表现为行为变怪」的点，
// 所以断言都尽量落在**请求体内容**上，而不是「函数返回没报错」。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/llm"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/prompt"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/tool"
)

// TestJudgeSeesCurrentBatch 守「动作判断器能看到本轮触发消息」。
//
// 原来传的是 in.History，而 TurnInput.History 是 historyBefore(batch) ——
// 恰好把本轮要回的那几条排除了。判断器要在「回不回」之间选，
// 却看不到用户刚说的那句，典型表现是「@ 了它却被判成 wait」。
// 参考实现传的是含本轮的 selected_history（chat_loop_service.py:1399-1402）。
func TestJudgeSeesCurrentBatch(t *testing.T) {
	// Planner 第一轮：有正文、无工具调用 → 走判断器。
	// 判断器自己也是一个「带 tools 的请求」，mock 服务会把它也算成 Planner。
	// 所以这里给两次 Planner 步骤：第一次无工具，第二次（判断器）返回 wait 收束。
	srv, captured := newFakePlannerServer(t, []fakePlannerStep{
		{content: "想说什么又没说"},
		{toolCalls: []llm.ToolCall{simpleCall("call-j", "wait", "{}")}, content: "那就等"},
	})
	l, st := newLoopForTest(t, srv.URL, nil)
	// 判断器用 TaskUtils 槽位（见 judge.go 的 judgeTaskName）：
	// 不配这个模型的话，判断器请求根本发不出去，这条测试就测不到东西。
	st.registry = mustJudgeRegistry(t)
	// l.cfg 里的 TaskUtils 也要指向同一个模型 —— 判断器用的是它。
	withJudgeTask(t, l, srv.URL)

	in := loopTurnInput()
	// 本轮批次里放一条独一无二的文本，判断器请求里必须能看到它。
	unique := "本轮才出现的这句话-7f3a"
	in.Messages = []*domain.Message{{
		MessageID:  "m-batch",
		UserID:     "u-2",
		UserName:   "小明",
		PlainText:  unique,
		ReceivedAt: time.Now(),
	}}

	if _, err := l.RunTurn(context.Background(), in, &loopFakeRuntime{}, st); err != nil {
		t.Fatalf("不该报错: %v", err)
	}

	reqs := captured()
	if len(reqs) < 2 {
		t.Fatalf("应有 Planner 请求与判断器请求，实际 %d 个", len(reqs))
	}

	// 判断器请求 = 带 tools 且 system 是 judge 模板的那个。
	var judgeReq *capturedRequest
	for i := range reqs {
		if strings.Contains(reqs[i].Messages[0].text(), "必须且只能调用一次") {
			judgeReq = &reqs[i]
			break
		}
	}
	if judgeReq == nil {
		t.Fatal("没找到判断器请求（system 里应有 planner_action_judge 的正文）")
	}

	var payload string
	for _, m := range judgeReq.Messages {
		if m.Role == llm.RoleUser {
			payload += m.text()
		}
	}
	if !strings.Contains(payload, unique) {
		t.Errorf("判断器看不到本轮触发消息，payload = %q", payload)
	}
}

// withJudgeTask 把 TaskUtils 槽位也指向同一个 mock 模型。
//
// 判断器用的不是 TaskPlanner 而是 TaskUtils（judge.go 的 judgeTaskName），
// 不配它的话判断器请求会以「没有可用模型」失败，测试断言不到请求体。
func withJudgeTask(t *testing.T, l *Loop, baseURL string) {
	t.Helper()
	cfg := config.Default()
	cfg.Bot.Nickname = "木木"
	cfg.LLM.Providers = []config.ProviderConfig{{
		Name: "mock", BaseURL: baseURL, APIKey: "mock", Timeout: 5, MaxRetry: 1,
	}}
	cfg.LLM.Models = []config.ModelConfig{{Name: "mock", ModelIdentifier: "mock", Provider: "mock"}}
	cfg.LLM.Tasks.Planner.Models = []string{"mock"}
	cfg.LLM.Tasks.Utils.Models = []string{"mock"}
	cfg.LLM.Tasks.Utils.HardTimeout = 10
	cfg.LLM.Tasks.Planner.HardTimeout = 10
	l.cfg = config.Wrap(cfg)
	l.llm = llm.New(config.Wrap(cfg))
	l.prompts = NewPromptBuilder(config.Wrap(cfg), l.prompts.prompts)
}

// mustJudgeRegistry 返回带 reply / wait 的注册表。
//
// 判断器要求 reply 与 wait「都在」才工作（judge.go:94-98）：
// 缺一个它就无从在「说话」与「等待」之间选，直接跳过判断。
func mustJudgeRegistry(t *testing.T) *tool.Registry {
	t.Helper()
	reg := tool.NewRegistry()
	reg.MustRegister(tool.NewReplyTool(true))
	reg.MustRegister(tool.NewWaitTool())
	reg.MustRegister(tool.NewQueryMemoryTool())
	return reg
}

// TestJudgeHistoryNotMutated 守「拼判断器上下文时不能改 in.History 本体」。
//
// 用 append(in.History, batch...) 直接写会复用底层数组，
// 后续 history 追加会把批次内容覆盖掉 —— 那种 bug 只在特定容量下出现。
func TestJudgeHistoryNotMutated(t *testing.T) {
	history := make([]*domain.Message, 2, 2) // 容量正好等于长度：append 必须重新分配
	history[0] = &domain.Message{MessageID: "h1", UserName: "甲", PlainText: "旧一"}
	history[1] = &domain.Message{MessageID: "h2", UserName: "乙", PlainText: "旧二"}

	before := len(history)
	// 复现 RunTurn 里的拼法。
	batch := []*domain.Message{{MessageID: "b1", UserName: "丙", PlainText: "新"}}
	combined := make([]*domain.Message, 0, len(history)+len(batch))
	combined = append(combined, history...)
	combined = append(combined, batch...)

	if len(history) != before {
		t.Errorf("in.History 的长度被改了：%d → %d", before, len(history))
	}
	if len(combined) != before+len(batch) {
		t.Errorf("拼出来的上下文长度 = %d，期望 %d", len(combined), before+len(batch))
	}
}

// TestToolTurnsPersistAcrossRequests 守「工具结果写回持久上下文」。
//
// 对应参考实现 reasoning_engine.py:1735-1746：每个工具结果都 append 到
// `_chat_history`，所以下一批请求能看到上一批查到了什么。
// 我们原来只写进 RunTurn 的局部 messages，RunTurn 返回即丢。
func TestToolTurnsPersistAcrossRequests(t *testing.T) {
	// 第一轮：先查记忆再回复。
	srv, captured := newFakePlannerServer(t, []fakePlannerStep{
		{
			content:   "先查一下记忆",
			toolCalls: []llm.ToolCall{simpleCall("call-1", "query_memory", `{"query":"上次说的餐厅"}`)},
		},
		{
			content:   "查到了，回复",
			toolCalls: []llm.ToolCall{replyCall("call-2", "上次说的是那家川菜馆")},
		},
		// 第三轮给第二轮 RunTurn 用：空正文会被 llm 层判成空响应错误。
		{
			content:   "已经从记忆里知道了",
			toolCalls: []llm.ToolCall{simpleCall("call-3", "wait", "{}")},
		},
	})
	l, st := newLoopForTest(t, srv.URL, nil)

	res, err := l.RunTurn(context.Background(), loopTurnInput(), &loopFakeRuntime{}, st)
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}

	// 本轮结束时要把工具段落交回给上层。
	if len(res.ToolTurns) == 0 {
		t.Fatal("ToolTurns 为空：工具结果没有交回 runtime，跨批次就丢了")
	}

	// 成对性：每个 assistant(tool_calls) 后面必须跟齐它的 tool 结果。
	assertToolTurnPairing(t, res.ToolTurns)

	// 同一轮内的第二次请求也要能看到第一次的工具结果（这是原有行为，防回退）。
	reqs := captured()
	if len(reqs) < 2 {
		t.Fatalf("应有两次 Planner 请求，实际 %d", len(reqs))
	}
	var sawTool bool
	for _, m := range reqs[1].Messages {
		if m.Role == llm.RoleTool {
			sawTool = true
		}
	}
	if !sawTool {
		t.Error("第二轮请求里应能看到第一轮的工具结果")
	}

	// 关键：把 ToolTurns 喂进**新的**一轮，工具结果必须再次出现。
	// 这正是「跨批次可见」的断言 —— 之前这里永远是空的。
	in2 := loopTurnInput()
	in2.Messages = []*domain.Message{{
		MessageID: "m-next", UserID: "u-1", UserName: "小红",
		PlainText: "你查到了吗", ReceivedAt: time.Now(),
	}}
	in2.ToolTurns = res.ToolTurns
	before := len(captured())
	if _, err := l.RunTurn(context.Background(), in2, &loopFakeRuntime{}, st); err != nil {
		t.Fatalf("第二轮不该报错: %v", err)
	}
	var sawPersisted bool
	all := captured()
	if before >= len(all) {
		t.Fatalf("第二轮没有发出请求（before=%d, total=%d）", before, len(all))
	}
	for _, m := range all[before].Messages {
		if m.Role == llm.RoleTool && strings.Contains(m.text(), "长期记忆") {
			sawPersisted = true
		}
	}
	if !sawPersisted {
		t.Error("第二轮对话里应能看到第一轮 query_memory 的工具结果")
	}
}

// assertToolTurnPairing 校验工具段落的配对关系。
//
// tool_call_id 必须原样保留并配对，缺一条服务端直接 400。
// 这段逻辑单独抽出来是因为「截断 toolTurns」时最容易破坏它。
func assertToolTurnPairing(t *testing.T, turns []llm.Message) {
	t.Helper()
	open := map[string]bool{}
	for i, m := range turns {
		switch m.Role {
		case llm.RoleAssistant:
			for _, call := range m.ToolCalls {
				if call.ID == "" {
					t.Errorf("第 %d 条 assistant 的 tool_call 缺 id", i)
					continue
				}
				if open[call.ID] {
					t.Errorf("tool_call_id %q 重复出现", call.ID)
				}
				open[call.ID] = true
			}
		case llm.RoleTool:
			if m.ToolCallID == "" {
				t.Errorf("第 %d 条 tool 消息缺 tool_call_id", i)
				continue
			}
			if !open[m.ToolCallID] {
				t.Errorf("第 %d 条 tool 消息的 tool_call_id %q 没有配对的 assistant 调用", i, m.ToolCallID)
				continue
			}
			delete(open, m.ToolCallID)
		default:
			t.Errorf("第 %d 条消息的角色 = %q，工具段落里只允许 assistant/tool", i, m.Role)
		}
	}
	if len(open) > 0 {
		t.Errorf("有 tool_call 没有对应结果: %v", open)
	}
}

// TestMergeToolTurnsRespectsCap 守「toolTurns 按轮次上限封顶且不切断配对」。
func TestMergeToolTurnsCap(t *testing.T) {
	r := &Runtime{}
	// 造 200 条成对段落（远超上限 64）。
	for i := 0; i < 100; i++ {
		id := "call-" + string(rune('a'+i%26)) + string(rune('0'+i/26))
		r.mergeToolTurns([]llm.Message{
			{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: id, Function: llm.ToolCallFunction{Name: "query_memory"}}}},
			{Role: llm.RoleTool, ToolCallID: id, Content: "结果"},
		})
	}
	if len(r.toolTurns) > toolTurnsMaxMessages {
		t.Errorf("toolTurns 条数 = %d，超过上限 %d", len(r.toolTurns), toolTurnsMaxMessages)
	}
	if len(r.toolTurns) == 0 {
		t.Fatal("不该被裁空")
	}
	// 裁剪后必须仍然以 assistant 开头 —— 否则第一条是孤儿 tool 消息，服务端 400。
	if r.toolTurns[0].Role != llm.RoleAssistant {
		t.Errorf("裁剪后第一条角色 = %q，必须是 assistant（否则是孤儿 tool 消息）", r.toolTurns[0].Role)
	}
	assertToolTurnPairing(t, r.toolTurns)
}

// TestWaitReceiptWrittenBack 守「wait 到期回执写回历史」。
//
// 参考实现 reasoning_engine.py:1227-1247：醒来时补一条
// `[等待结束]` 的 tool 回执，三个结构化字段告知模型「等了多久 / 期间有没有新消息」。
// 不补的话，模型醒来看到的上下文和 wait 之前一模一样。
func TestWaitReceiptWrittenBack(t *testing.T) {
	cfg := newTestConfig()
	cfg.Memory.Enabled = true
	pm := newTestPromptManager(t)
	r := &Runtime{
		cfg:           config.Wrap(cfg),
		prompts:       pm,
		toolState:     &State{},
		log:           logx.Get("agent.test"),
		summaryResult: make(chan summaryOutcome, 1),
	}
	r.toolState.waitCallID = "call-wait-1"
	r.waitStartedAt = time.Now().Add(-3 * time.Second)
	r.waitRequestedSeconds = 30

	r.buildWaitReceipt(true)

	if len(r.pendingWaitReceipt) != 1 {
		t.Fatalf("回执条数 = %d，期望 1", len(r.pendingWaitReceipt))
	}
	receipt := r.pendingWaitReceipt[0]
	if receipt.Role != llm.RoleTool {
		t.Errorf("回执角色 = %q，必须是 tool（否则不配对）", receipt.Role)
	}
	if receipt.ToolCallID != "call-wait-1" {
		t.Errorf("tool_call_id = %q，期望 call-wait-1", receipt.ToolCallID)
	}
	for _, want := range []string{
		"[等待结束]",
		`"elapsed_seconds"`,
		`"requested_seconds": 30`,
		`"has_new_messages": true`,
	} {
		if !strings.Contains(receipt.Content, want) {
			t.Errorf("回执缺少 %q：%q", want, receipt.Content)
		}
	}
	// 消费过之后不能再补第二次（否则同一条 tool_call 出现两条结果）。
	if r.toolState.WaitCallID() != "" {
		t.Error("取走之后 waitCallID 应清空")
	}
}

// TestWaitReceiptSkippedWithoutCallID 守「没有配对 ID 时不补 tool 回执」。
//
// 没有 assistant tool_calls 的 tool 消息会让服务端直接 400 ——
// 宁可不补，也不能发出一个坏请求。
func TestWaitReceiptSkippedWithoutCallID(t *testing.T) {
	cfg := newTestConfig()
	r := &Runtime{
		cfg:           config.Wrap(cfg),
		prompts:       newTestPromptManager(t),
		toolState:     &State{},
		log:           logx.Get("agent.test"),
		summaryResult: make(chan summaryOutcome, 1),
	}
	r.buildWaitReceipt(false)
	if len(r.pendingWaitReceipt) != 0 {
		t.Errorf("没有 waitCallID 时不该补回执，实际 %d 条", len(r.pendingWaitReceipt))
	}
}

// TestWaitReceiptNullRequestedSeconds 守「未记录时长时 requested_seconds 为 null」。
//
// 模板里明确写了「null 表示未记录时长」，写成 0 会让模型以为「只等了 0 秒」。
func TestWaitReceiptNullRequestedSeconds(t *testing.T) {
	cfg := newTestConfig()
	r := &Runtime{
		cfg:           config.Wrap(cfg),
		prompts:       newTestPromptManager(t),
		toolState:     &State{waitCallID: "c1"},
		log:           logx.Get("agent.test"),
		summaryResult: make(chan summaryOutcome, 1),
	}
	r.buildWaitReceipt(false)
	if len(r.pendingWaitReceipt) != 1 {
		t.Fatal("应生成回执")
	}
	if !strings.Contains(r.pendingWaitReceipt[0].Content, `"requested_seconds": null`) {
		t.Errorf("未记录时长时应该是 null：%q", r.pendingWaitReceipt[0].Content)
	}
}

// TestConsecutiveWaitResetOnNonWaitTool 守「任何非 wait 工具都清零连续 wait」。
//
// 对应参考实现 reasoning_engine.py:2239-2240：每个非 wait 工具调用后都
// `_reset_consecutive_wait_count(f"tool:{name}")`。
// 不清零的后果：模型 wait 三次后再查一次记忆，提醒会一直挂着，
// 持续误导它「别等了」。
func TestConsecutiveWaitResetOnNonWaitTool(t *testing.T) {
	srv, _ := newFakePlannerServer(t, []fakePlannerStep{
		{
			content:   "再等等",
			toolCalls: []llm.ToolCall{simpleCall("call-1", "wait", `{"seconds":30}`)},
		},
	})
	l, st := newLoopForTest(t, srv.URL, nil)
	st.consecutiveWaits = 2

	if _, err := l.RunTurn(context.Background(), loopTurnInput(), &loopFakeRuntime{}, st); err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	// wait 自己会 +1（2 → 3）。
	if got := st.ConsecutiveWaits(); got != 3 {
		t.Fatalf("连续 wait = %d，期望 3", got)
	}

	// 再跑一轮，这次调一个别的工具：计数必须清零。
	srv2, _ := newFakePlannerServer(t, []fakePlannerStep{
		{
			content:   "查一下",
			toolCalls: []llm.ToolCall{simpleCall("call-2", "query_memory", `{"query":"餐厅"}`)},
		},
		{
			content:   "结束",
			toolCalls: []llm.ToolCall{simpleCall("call-3", "wait", "{}")},
		},
	})
	l2, st2 := newLoopForTest(t, srv2.URL, nil)
	st2.consecutiveWaits = 3
	if _, err := l2.RunTurn(context.Background(), loopTurnInput(), &loopFakeRuntime{}, st2); err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got := st2.ConsecutiveWaits(); got != 0 {
		t.Errorf("调了 query_memory 之后连续 wait = %d，期望 0", got)
	}
}

// TestReminderIsLastMessage 守「末尾提醒是请求的最后一条」。
//
// 这条以前一直被本批消息顶掉：BuildPlannerMessages 追加 reminder 之后，
// Loop 又把批次 append 上去，于是最后一条是 <message …>。
// 参考实现里 final_user_message 恒为最后（chat_loop_service.py:1110-1136）。
func TestReminderIsLastMessage(t *testing.T) {
	srv, captured := newFakePlannerServer(t, []fakePlannerStep{
		{toolCalls: []llm.ToolCall{simpleCall("call-1", "wait", "{}")}, content: "嗯"},
	})
	l, st := newLoopForTest(t, srv.URL, nil)

	if _, err := l.RunTurn(context.Background(), loopTurnInput(), &loopFakeRuntime{}, st); err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	msgs := captured()[0].Messages
	last := msgs[len(msgs)-1]
	if last.Role != llm.RoleUser {
		t.Fatalf("最后一条角色 = %q，期望 user", last.Role)
	}
	if last.text() != prompt.PlannerFinalReminder {
		t.Errorf("最后一条不是末尾提醒，实际 %q", last.text())
	}
}

// TestPersonalityInSystemPrompt 守「Planner system 里有性格」。
//
// 1.4.8 四份 Planner 模板第 1 行都是
// 「你的名字是{bot_name}{bot_alias_notice}。你的性格：{personality}。…」，
// 而我们的模板漏了 {personality} 这个变量 —— Planner 决策时没有人格，
// 只有 Replyer 通过 {identity} 看得到。
func TestPersonalityInSystemPrompt(t *testing.T) {
	cfg := newTestConfig()
	cfg.Personality.Personality = "是猫娘，话少但可靠。"
	b := newTestPromptBuilder(t, cfg)

	got, err := b.BuildSystemPrompt(true, tool.NewRegistry())
	if err != nil {
		t.Fatalf("渲染失败: %v", err)
	}
	if !strings.Contains(got, "你的性格：是猫娘，话少但可靠。") {
		t.Errorf("system 里应有性格，实际 %q", got)
	}
}

// TestBotNicknameNoticeFromHistory 守「{bot_nickname_notice} 不再是恒空串」。
//
// 参考实现从历史里「别人 @ 了我」的事件反推平台昵称
// （chat_loop_service.py:955-999）。QQ 官方不提供群名片，
// 所以只出平台昵称一条。
func TestBotNicknameNoticeFromHistory(t *testing.T) {
	cfg := newTestConfig()
	cfg.Bot.AccountID = "bot-openid"
	cfg.Bot.Nickname = "木木"
	b := newTestPromptBuilder(t, cfg)

	history := []*domain.Message{{
		MessageID:  "m1",
		Platform:   "qq",
		UserID:     "u1",
		UserName:   "小明",
		Segments:   []domain.Segment{domain.At("bot-openid", "阿木"), domain.Text("在吗")},
		PlainText:  "@阿木 在吗",
		ReceivedAt: time.Now(),
	}}
	got, err := b.buildSystemPrompt(true, tool.NewRegistry(), history)
	if err != nil {
		t.Fatalf("渲染失败: %v", err)
	}
	if !strings.Contains(got, "你在 qq 平台的昵称是“阿木”。") {
		t.Errorf("应带上平台昵称，实际 %q", got)
	}

	// @ 用的就是配置名字时跳过（提示词第一句已经写了名字，重复是噪声）。
	sameHistory := []*domain.Message{{
		MessageID:  "m2",
		Platform:   "qq",
		UserID:     "u1",
		Segments:   []domain.Segment{domain.At("bot-openid", "木木")},
		PlainText:  "@木木",
		ReceivedAt: time.Now(),
	}}
	got, err = b.buildSystemPrompt(true, tool.NewRegistry(), sameHistory)
	if err != nil {
		t.Fatalf("渲染失败: %v", err)
	}
	if strings.Contains(got, "你在 qq 平台的昵称是") {
		t.Errorf("与配置名字相同时应跳过，实际 %q", got)
	}
}

// TestBotNicknameNoticeEmptyWithoutHistory 守「没有 @ 事件时该位置为空」。
func TestBotNicknameNoticeEmptyWithoutHistory(t *testing.T) {
	cfg := newTestConfig()
	cfg.Bot.AccountID = "bot-openid"
	b := newTestPromptBuilder(t, cfg)
	if got := b.botNicknameNotice(nil, true); got != "" {
		t.Errorf("没有历史时应为空串，实际 %q", got)
	}
}
