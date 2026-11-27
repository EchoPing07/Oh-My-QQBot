package agent

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/llm"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/tool"
)

// DefaultMaxInternalRounds 是一轮思考内最多的工具循环轮次。
// 对应 MaiBot runtime.py 的 MAX_INTERNAL_ROUNDS = 16。
const DefaultMaxInternalRounds = 16

// Loop 是 Planner 的多轮工具调用循环。
//
// 对应 MaiBot 的 reasoning_engine.py。
//
// 一轮内部循环 = 请求模型 → 解析工具调用 → 执行工具 → 把结果写回 → 再请求，
// 直到模型不再调用工具、或调用了 reply/stop/wait、或达到轮次上限。
type Loop struct {
	cfg     *config.Store
	llm     *llm.Client
	prompts *PromptBuilder
	store   *store.DB
	log     *logx.Logger
}

// NewLoop 创建 Planner 循环。
//
// store 可以为 nil（测试与工具场景），此时不写推理记录。
func NewLoop(cfg *config.Store, client *llm.Client, prompts *PromptBuilder, db *store.DB) *Loop {
	return &Loop{
		cfg:     cfg,
		store:   db,
		llm:     client,
		prompts: prompts,
		log:     logx.Get("agent.loop"),
	}
}

// CycleEnd 描述一轮循环是怎么结束的。
//
// 这个值非常关键：空闲退避靠它累计。
// 如果漏了它，退避机制永远不生效。
type CycleEnd struct {
	// Reason 是结束原因，取值见下。
	Reason string
}

// 结束原因常量。前三类属于「空闲」。
//
// 这些字符串与参考实现的 `CycleEnd(...)` 第一参数逐字对齐
// （refs/MaiBot/src/maisaka/reasoning_engine.py），因为它们会：
//   - 落进 reasoning_records 的 payload，WebUI 的时间线按它分类显示
//   - 参与空闲退避判定（is_idle_cycle_reason）
//
// 所以「差不多的字符串」是不行的，必须一样。
const (
	// CycleEndNoTool 是 Planner 没调工具直接结束。
	CycleEndNoTool = "planner_no_tool_end"
	// CycleEndWaitRest 是 Planner 决定休息。
	CycleEndWaitRest = "planner_wait_rest"
	// CycleEndWaitTool 是调用了 wait 工具。
	CycleEndWaitTool = "tool_pause:wait"
	// CycleEndWaitEnd 是「wait 不带 seconds」结束本轮。
	//
	// 参考实现里这条路径走 `_end_planner_no_tool_cycle`
	// → `CycleEnd("planner_no_tool_end", ...)`（reasoning_engine.py:497），
	// 而 `_cycle_end_for_pause_tool` 里 `"wait:end"` 也映射到同一个原因。
	//
	// 我们早先沿用了 `tool_stop_after_execution`（那是**旧 stop 工具**的
	// 结束原因，1.4.8 里留给插件工具用），退避行为等价但 end_reason
	// 与参考不一致 —— 时间线上会把「wait 结束」显示成「stop 工具执行后」。
	CycleEndWaitEnd = "planner_no_tool_end"
	// CycleEndStopTool 保留给插件工具使用，对齐 reasoning_engine.py:2325
	// 的 `_reset_consecutive_wait_count("tool_stop_after_execution")`。
	// **当前没有生产代码产出这个原因**，等真有插件工具需要「执行后即停」再接。
	CycleEndStopTool = "tool_stop_after_execution"
	// CycleEndReplied 是成功回复。
	CycleEndReplied = "reply"
	// CycleEndInterrupted 是被新消息打断。
	CycleEndInterrupted = "planner_interrupted"
	// CycleEndMaxRounds 是达到最大轮次。
	CycleEndMaxRounds = "max_rounds"
	// CycleEndError 是出错。
	CycleEndError = "error"
)

// TurnInput 是一轮思考的输入。
type TurnInput struct {
	// SessionID 是聊天流。
	SessionID string
	// IsGroup 表示群聊。
	IsGroup bool
	// GroupID 用于工具上下文。
	GroupID string
	// Messages 是触发本次思考的消息批次。
	//
	// 它的渲染交给 PromptBuilder（与历史合并成一条时间线），
	// 不再由 Loop 事后 append —— 否则末尾提醒就不是最后一条了。
	Messages []*domain.Message
	// History 是更早的上下文。
	History []*domain.Message
	// BotReplies 是机器人自己说过的话。
	BotReplies []BotReply
	// Now 是当前时间。
	Now time.Time

	// Summary 是裁切上下文时生成的常驻回想摘要（可为空）。
	Summary string
	// ToolTurns 是此前几轮攒下的工具段落（成对的 assistant(tool_calls) + tool 结果）。
	ToolTurns []llm.Message
	// WaitReceipt 是本次要补的 wait 到期回执（成对的 tool_calls + tool 结果）。
	//
	// 与 ToolTurns 分开传而不是让 runtime 直接拼进去：
	// 回执必须在**本次**请求里出现一次，之后就该由 runtime 并进持久 ToolTurns，
	// 两个生命周期不同，混在一起会重复发送。
	WaitReceipt []llm.Message
	// AliasMap 是本次请求实际发送过的历史所建的「别名 → 原始 ID」映射。
	//
	// 模型在参数里填的是别名，执行工具前必须换回原始 ID。
	// 只按本次发送过的消息建映射：全库建会让模型编造的 ID 也被换成它没见过的消息。
	AliasMap map[string]string
}

// TurnResult 是一轮思考的结果。
type TurnResult struct {
	End CycleEnd
	// Rounds 是实际执行的内部轮次。
	Rounds int
	// LastReasoning 是最后一轮模型的思考内容。
	LastReasoning string
	// Interrupted 表示被新消息打断。
	Interrupted bool
	// LastPromptTokens 是最后一次 Planner 请求的输入 token 数。
	//
	// 用途只有一个：token 模式下判断上下文是否超限
	// （参考实现 post_processor.py:58 的 `prompt_tokens >= max_context_tokens`）。
	// 它是**模型自己报的**真实用量，比我们估算准得多 ——
	// 自己数 token 需要一份词表，而不同模型的词表不一样。
	LastPromptTokens int

	// ToolTurns 是本轮产生的工具段落，成对的
	// assistant(tool_calls) + tool 结果，按执行顺序。
	//
	// 对应参考实现 reasoning_engine.py:1735-1746：每个工具结果都 append 到
	// `_chat_history`，所以下一轮 Planner 请求能看到上一轮查到了什么。
	// 我们原来只写进 RunTurn 的局部 messages，RunTurn 返回即丢 ——
	// 跨批次的工具结论对模型等于没查到。
	//
	// 三点约定：
	//  1. **只在内存里**。工具结果可能带 base64 图片，绝不能进 DB（AGENTS 第 24 条），
	//     所以重启即丢，这是有意的；
	//  2. tool_call_id 原样保留，缺一条配对就会被服务端 400；
	//  3. 条数由 maxRounds 封顶（一次思考最多 16 轮 × 若干工具）。
	ToolTurns []llm.Message
}

// State 是单轮思考的可变状态。
type State struct {
	// maxRounds 是内部轮次上限。
	// 与 MaiBot 的 MAX_INTERNAL_ROUNDS 对齐（runtime.py:85 = 16）。
	maxRounds int

	consecutiveWaits int
	stopped          bool
	stopReason       string
	waitRequested    bool
	waitSeconds      float64
	waitReason       string
	// waitCallID 是发起这次 wait 的工具调用 ID。
	//
	// 为什么必须记：wait 到期后要给模型补一条 tool 回执
	// （参考实现 reasoning_engine.py:1227-1247 的 `[等待结束]`），
	// 而 tool 消息必须与 assistant 的 tool_calls **配对**，
	// 否则服务端直接 400。这个配对键只有调用时的 call.ID 才有。
	//
	// 参考实现为此专门加了 `_pending_wait_tool_call_id`，
	// 并在 `_enter_wait_state` 缺 tool_call_id 时直接 raise
	// （runtime.py:1713-1714）—— 说明这不是可选信息。
	waitCallID string

	// toolTurns 是本轮产生的工具段落（成对的 assistant(tool_calls) + tool 结果）。
	//
	// 由 RunTurn 填好后交给 Runtime 持久化（见 TurnResult.ToolTurns）。
	// 只由 run 协程读写。
	toolTurns []llm.Message

	replyTool *tool.ReplyTool
	registry  *tool.Registry
	botName   string
}

// RunTurn 执行一轮完整的思考。
//
// 返回的 TurnResult.End.Reason 会被上层用于累计空闲退避。
func (l *Loop) RunTurn(ctx context.Context, in TurnInput, rt tool.Runtime, st *State) (TurnResult, error) {
	res := TurnResult{}

	registry := st.registry
	if registry == nil {
		return res, fmt.Errorf("工具注册表未初始化")
	}

	// 本轮所有内部循环共用一个 turn_id，WebUI 据此把多轮串成一次思考。
	turnID := newTurnID(in.SessionID)

	// 组装初始消息。
	//
	// 人物画像按本轮 batch 里的人聚合：只注入「正在说话的人」的画像。
	// 注入全员画像是错的做法 —— 群里 40 个人的背景会把上下文淹掉。
	profiles := l.buildProfileInjection(in.Messages, rt)
	injections := PlannerInjections{
		Profiles:         profiles,
		// 【黑话参考】块：当前对话里出现的、已判定为黑话的词及其含义。
		//
		// 之前这里没有它，于是 4/8/25/100 阈值推断出的含义
		// **没有任何注入路径** —— 推断花的模型调用对行为零影响
		// （docs/align/06 §3.8 记的 P0）。
		Jargons:          l.buildJargonInjection(rt),
		Batch:            in.Messages,
		Summary:          in.Summary,
		ToolTurns:        in.ToolTurns,
		TailUserMessages: l.buildTailUserMessages(st),
	}
	// wait 到期回执：作为一条 tool 消息补在工具段落里。
	//
	// 位置必须是「assistant(tool_calls) + tool 结果」成对出现，
	// 所以它由 runtime 通过 ToolTurns 交进来（见 Runtime.toolTurns）。
	if len(in.WaitReceipt) > 0 {
		injections.ToolTurns = append(injections.ToolTurns, in.WaitReceipt...)
	}
	messages, err := l.prompts.BuildPlannerMessagesWithInjections(
		in.IsGroup, in.History, in.BotReplies, in.Now, registry, injections,
	)
	if err != nil {
		return res, fmt.Errorf("组装请求失败: %w", err)
	}

	// 本批消息不再在这里 append。
	//
	// 早期版本在这个位置把批次作为独立 user 消息追加，理由是「带图的消息
	// 必须单独成条并挂 Images」。那个需求现在由 PromptBuilder 满足
	// （它逐条渲染历史 + 本批，并给每条挂 imagesOf(source)，
	// 且本批消息不做截断），而事后 append 的代价是
	// **末尾提醒不再是最后一条** —— 本轮唯一的收束指令被一条普通聊天消息顶掉
	// （参考实现在 chat_loop_service.py:1110-1136 里 final_user_message 恒为最后）。

	// 按场景过滤：私聊请求里不该出现群管理工具（禁言/踢人/撤回）。
	//
	// 代价有两处，都不是「大不了多几个工具」：
	//   - token：每个工具定义约 100-300 token，三个就是近千；
	//   - 误调用：模型看到 kick_member 会去试（被问「你能踢人吗」时尤其），
	//     而私聊里那次调用必然失败，白烧一轮（参考也不对私聊开放它）。
	tools := registry.DefinitionsFor(tool.Availability{IsGroup: in.IsGroup})
	maxRounds := st.maxRounds
	if maxRounds <= 0 {
		maxRounds = DefaultMaxInternalRounds
	}

	for round := 0; round < maxRounds; round++ {
		res.Rounds = round + 1

		// 被新消息打断。
		if ctx.Err() != nil {
			res.End = CycleEnd{Reason: CycleEndInterrupted}
			res.Interrupted = true
			return res, nil
		}

		req := &llm.Request{
			Messages: messages,
			Tools:    tools,
		}
		if len(tools) == 0 {
			req.Tools = nil
		}

		resp, err := l.llm.Generate(ctx, config.TaskPlanner, req)
		// 无论成功失败都记一笔：失败的那次恰恰是最需要回看的。
		roundRecID := l.saveReasoning(ctx, &store.ReasoningRecord{
			SessionID:  in.SessionID,
			TurnID:     turnID,
			Round:      round + 1,
			Kind:       "planner",
			Name:       string(config.TaskPlanner),
			Failed:     err != nil,
			DurationMS: durationOf(resp),
			Request:    buildReasoningRequest(req),
			Response:   buildReasoningResponse(resp) + errSuffix(err),
		})
		if err != nil {
			if ctx.Err() != nil {
				res.End = CycleEnd{Reason: CycleEndInterrupted}
				res.Interrupted = true
				return res, nil
			}
			res.End = CycleEnd{Reason: CycleEndError}
			return res, fmt.Errorf("Planner 请求失败: %w", err)
		}

		// 记下这一轮的输入 token 用量。
		// 每轮都覆盖：我们要的是「最近一次」，不是累计。
		res.LastPromptTokens = resp.Usage.PromptTokens

		// Planner 正文。
		//
		// 对应 MaiBot 的 _get_planner_content：「只提取 Planner 正文，
		// 不将 Provider 原生 reasoning 传给工具和 replyer」。
		//
		// 区别很重要：原生 reasoning 是模型的内部思考（可能几万字符、
		// 英文、自我纠结），拿它当 reply_reference 会让 Replyer 收到一堆噪音。
		// 正文才是模型「打算怎么做」的表达。
		plannerContent := strings.TrimSpace(resp.Content)
		if plannerContent != "" {
			res.LastReasoning = plannerContent
		}

		// 没有工具调用时的处理。
		//
		// 这里曾经直接 `return`，对应参考实现 1.4.4 修的那个 bug：
		// 工具式 Planner 有一种典型失败 —— 模型把「想说的话」写在正文里，
		// 但没有调用 reply 工具。于是这一轮什么都不做，
		// 用户看到的是「机器人想了半天，一个字都没发」，
		// 而日志里一切正常（请求成功、有正文、无错误）。
		//
		// 修法不是重跑 Planner（很可能再次得到同样的结果，且成本是全量的），
		// 而是补一次轻量判断：拿正文 + 最近几条真实消息，问一个便宜模型
		// 「他是想回话，还是想等着」。见 judge.go。
		if len(resp.ToolCalls) == 0 {
			// 判断器必须看到**本轮**触发消息。
			//
			// 原来传的是 in.History，而 TurnInput.History 是
			// historyBefore(batch) —— 恰好把本轮要回的那几条排除了。
			// 判断器要在「回不回」之间选，却看不到用户刚说的那句，
			// 典型表现就是「@ 了它却被判成 wait」。
			// 参考实现传的是含本轮的 selected_history（chat_loop_service.py:1399-1402）。
			//
			// 注意要拼一份新切片，不能改 in.History 本体。
			judgeHistory := in.History
			if len(in.Messages) > 0 {
				judgeHistory = make([]*domain.Message, 0, len(in.History)+len(in.Messages))
				judgeHistory = append(judgeHistory, in.History...)
				judgeHistory = append(judgeHistory, in.Messages...)
			}
			judgment, judgeErr := l.judgePlannerAction(ctx, plannerContent, registry, judgeHistory)
			switch {
			case judgeErr != nil:
				// 判断器自己出错不拖垮本轮：它只是补救机制，
				// 补救失败应当退回原来的 no-tool 行为，而不是报错。
				l.log.Warn("动作判断器失败，按无工具调用结束本轮",
					"session", in.SessionID,
					"err", judgeErr,
				)
				res.End = CycleEnd{Reason: CycleEndNoTool}
				res.ToolTurns = st.toolTurns
				return res, nil
			case judgment == nil:
				// 不适用（例如工具声明里没有 reply/wait，或模板缺失）。
				res.End = CycleEnd{Reason: CycleEndNoTool}
				res.ToolTurns = st.toolTurns
				return res, nil
			}

			// 判断器补出了一个工具调用，按正常工具调用处理。
			l.log.Info("动作判断器补全 Planner 动作",
				"session", in.SessionID,
				"action", judgment.Action,
				"call_id", judgment.Call.ID,
				"duration_ms", judgment.Duration.Milliseconds(),
			)
			resp.ToolCalls = []llm.ToolCall{judgment.Call}
		}

		// 把 assistant 的工具调用写回历史。
		//
		// 同一段既进本轮局部 messages（下一轮请求要用），
		// 也进 st.toolTurns（跨轮持久化给下一批请求用）。
		assistantTurn := llm.Message{
			Role:      llm.RoleAssistant,
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		}
		messages = append(messages, assistantTurn)
		st.toolTurns = append(st.toolTurns, assistantTurn)

		l.log.Info("Planner 返回工具调用",
			"round", round+1,
			"count", len(resp.ToolCalls),
			"tools", toolCallNames(resp.ToolCalls),
			"finish", resp.FinishReason,
		)

		// 逐个执行工具。工具之间可能有依赖，所以顺序执行 —— 这与提示词里
		// 「无依赖可并行」的说明不冲突：并行是给模型的建议，我们这里保守串行，
		// 因为 reply 有副作用，乱序执行会导致发送顺序错乱。
		for _, call := range resp.ToolCalls {
			l.log.Info("执行工具", "tool", call.Function.Name, "args", truncateForLog(call.Function.Arguments, 200))
			toolStart := time.Now()

			// 参数里的 msg_id 可能是别名，执行前必须换回原始 ID。
			//
			// 对应参考实现 reasoning_engine.py:1559 + runtime.py:1126-1132：
			// 渲染用别名，执行前 expand。漏了这一步的表现是
			// 「模型看得见消息，但一回复就说找不到目标」。
			// 递归展开在 alias.go，覆盖 attach_pic/attach_at/attach_emoji 里的 msg_id。
			callArgs := expandToolArguments(call.Function.Arguments, in.AliasMap)

			result, execErr := registry.Execute(ctx, tool.Invocation{
				Name:      call.Function.Name,
				Arguments: []byte(callArgs),
				CallID:    call.ID,
				// 只传 Planner 正文，不传 Provider 原生 reasoning（同 MaiBot）。
				Reasoning: plannerContent,
				TurnID:    turnID,
			}, rt)

			// 工具结果写回上下文。
			content := result.Content
			if execErr != nil {
				l.log.Warn("工具执行失败", "tool", call.Function.Name, "err", execErr)
				if content == "" {
					content = "工具执行失败: " + execErr.Error()
				}
			}
			l.log.Info("工具执行完成",
				"tool", call.Function.Name,
				"is_error", result.IsError,
				"content", truncateForLog(content, 200),
			)

			// 记录工具执行事件。
			//
			// 这是原来完全缺失的一环：时间线上只有「Planner 决定调用 reply」，
			// 没有「reply 实际返回了什么」。参考实现的账本里
			// tool.execution 是独立事件（maisaka-monitor-client.ts:211），
			// 工具卡片显示参数、结果摘要、成功/失败、耗时。
			//
			// 关联到所属 Planner round（Parent），这样前端能把工具
			// 挂到正确的轮次下 —— 只靠时间戳邻近在并发时会串轮次。
			l.saveEvent(ctx, &store.ReasoningRecord{
				SessionID:  in.SessionID,
				TurnID:     turnID,
				Round:      round + 1,
				Kind:       "tool",
				Name:       call.Function.Name,
				Failed:     execErr != nil || result.IsError,
				DurationMS: time.Since(toolStart).Milliseconds(),
				Parent:     roundRecID,
				Payload: buildToolPayload(
					callArgs, content, result.IsError || execErr != nil),
			})

			toolMsg := llm.Message{
				Role:       llm.RoleTool,
				Content:    content,
				ToolCallID: call.ID,
				Name:       call.Function.Name,
			}
			messages = append(messages, toolMsg)

			// wait 成功且「定时等待」时不写回结果。
			//
			// 逐字对齐参考实现 reasoning_engine.py:107 的
			// `HISTORY_DEFERRED_TOOL_RESULT_NAMES = {"wait"}` + :1716-1721：
			// wait 的成功回执**故意延后**，等真正醒来时用 planner_wait_completed
			// 那份 `[等待结束]` 回执替代 —— 否则模型会同时看到
			// 「我去等了」和「我等完了」，两条矛盾的回执。
			deferWaitResult := call.Function.Name == "wait" && !result.IsError &&
				result.Metadata[tool.MetaWaitEndsTurn] != "1"

			if !deferWaitResult {
				st.toolTurns = append(st.toolTurns, toolMsg)
			}

			// 处理工具产生的副作用。
			//
			// 连续 wait 计数在这里统一处理：**任何非 wait 工具都清零**。
			// 逐字对齐参考实现 reasoning_engine.py:2239-2240：
			// 每个非 wait 工具调用后都 `_reset_consecutive_wait_count(f"tool:{name}")`。
			// 不清零的后果：模型 wait 三次后再做别的事，提醒会一直挂着，
			// 持续误导它「别等了」。
			if call.Function.Name != "wait" {
				st.consecutiveWaits = 0
			}
			switch call.Function.Name {
			case "reply":
				if !result.IsError {
					// after_reply 的三条路径，逐字对齐参考实现
					// reasoning_engine.py:2309-2322 与 reply.py:453-470：
					//
					//	wait 且无 wait_seconds → 结束本轮（_enter_stop_state）
					//	wait 且有 wait_seconds → 定时等待，pause_reason="reply:wait"
					//	continue              → 继续思考、继续调用工具
					//
					// 缺 metadata 时按 wait 处理（工具没有元信息说明是旧实现，
					// 旧行为就是「回完即结束本轮」）。
					after := result.Metadata[tool.MetaReplyAfterReply]
					if after == "continue" {
						// 继续循环：不返回，让下一轮 Planner 决定下一步。
						break
					}
					if raw := result.Metadata[tool.MetaReplyWaitSeconds]; raw != "" {
						if seconds, convErr := strconv.ParseFloat(raw, 64); convErr == nil {
							// 定时等待：与 wait 工具走同一条出口（CycleEndWaitTool），
							// runtime 侧据此 arm 定时器。
							st.waitRequested = true
							st.waitSeconds = seconds
							st.waitCallID = call.ID
							st.waitReason = "reply:wait"
							break
						}
					}
					// 没有秒数（或解析失败）→ 结束本轮。
					st.stopped = true
					st.stopReason = CycleEndReplied
				}

			case "wait":
				// wait 两种语义（1.4.4 把 stop 合并进来了）：
				//   - 不填 seconds → 结束本轮（等价旧 stop）
				//   - 填了 seconds → 定时等待
				//
				// 靠结果里的结构化标记区分，不靠文案 ——
				// 文案是给人看的，改措辞就会让这里静默失效。
				//
				// 这里**不再**有 case "stop"：那个工具已经从 Registry 里
				// 彻底消失了（参考实现 1.4.4 删掉整个 stop.py），
				// 留着分支等于给一个永远不存在的工具名留后门，
				// 后来人会以为「调 stop 也能结束」而去注册它。
				if !result.IsError {
					if result.Metadata[tool.MetaWaitEndsTurn] == "1" {
						st.stopped = true
						// 用 CycleEndWaitEnd（= planner_no_tool_end）而不是
						// CycleEndStopTool：参考实现里 wait 不填 seconds 走的就是
						// `_end_planner_no_tool_cycle`，与「没调工具」同一个原因。
						st.stopReason = CycleEndWaitEnd
						// 「进 stop 态清零」——参考实现 runtime.py:1651
						// 的 `_enter_stop_state` 里也重置连续 wait 计数。
						st.consecutiveWaits = 0
						break
					}
					st.waitRequested = true
					st.consecutiveWaits++
					// 记下这次 wait 的调用 ID：到期回执必须与它配对。
					st.waitCallID = call.ID
					// 秒数来自工具返回的 metadata，不是模型原始参数 ——
					// 工具已经做过校验与归一（负数报错、缺省不填）。
					if raw := result.Metadata[tool.MetaWaitSeconds]; raw != "" {
						if seconds, convErr := strconv.ParseFloat(raw, 64); convErr == nil {
							st.waitSeconds = seconds
						}
					}
				}
			}
		}

		// stop 优先于 continue。
		if st.stopped {
			res.End = CycleEnd{Reason: st.stopReason}
			res.ToolTurns = st.toolTurns
			return res, nil
		}

		// wait 请求要中断循环，回到 runtime 层等待。
		if st.waitRequested {
			res.End = CycleEnd{Reason: CycleEndWaitTool}
			res.ToolTurns = st.toolTurns
			return res, nil
		}
	}

	res.End = CycleEnd{Reason: CycleEndMaxRounds}
	res.ToolTurns = st.toolTurns
	return res, nil
}

// extractReplyText 从 reply 工具结果里取出发送内容。
//
// 保留它是为了兼容旧的调用点与测试：现在的判定已经不看回执文本，
// 只看工具是否成功（`!result.IsError`）与 after_reply 的 metadata。
func extractReplyText(result tool.Result) (string, bool) {
	if result.IsError {
		return "", false
	}
	if text, ok := result.Metadata["reply_text"]; ok {
		return text, true
	}
	// 没有 metadata 时，工具成功即认为已发送。
	return "", true
}

// toolCallNames 提取工具名列表，用于日志。
func toolCallNames(calls []llm.ToolCall) []string {
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.Function.Name)
	}
	return out
}

// truncateForLog 截断日志里的长文本，避免刷屏。
func truncateForLog(s string, n int) string {
	// 换行会让单条日志变成多行，先压平。
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// WaitState 返回待处理的 wait 请求。
func (s *State) WaitState() (requested bool, seconds float64, reason string) {
	return s.waitRequested, s.waitSeconds, s.waitReason
}

// WaitCallID 返回发起这次 wait 的工具调用 ID。
//
// 到期回执必须与它配对（tool 消息的 tool_call_id）。
// 空串表示这次「等待」不是工具发起的（例如单测手工构造的状态），
// 此时不能补 tool 回执 —— 没有配对的 tool_calls，服务端直接 400。
func (s *State) WaitCallID() string { return s.waitCallID }

// ClearWait 清理 wait 状态。
func (s *State) ClearWait() {
	s.waitRequested = false
	s.waitSeconds = 0
	s.waitReason = ""
	// 不在这里清 waitCallID：清 wait 的时机是「新一轮开始」，
	// 而到期回执要在**醒来那一轮**用它。真正用过之后再清（见 ConsumeWaitCallID）。
}

// ConsumeWaitCallID 取走 wait 调用 ID 并清空。
//
// 「取走」而不是「读」：回执只能补一次，补两次会让上下文里
// 出现两条指向同一 tool_call 的 tool 消息（服务端会报重复）。
func (s *State) ConsumeWaitCallID() string {
	id := s.waitCallID
	s.waitCallID = ""
	return id
}

// ResetForNewTurn 为新一轮重置状态。
func (s *State) ResetForNewTurn() {
	s.stopped = false
	s.stopReason = ""
	s.waitRequested = false
	s.waitSeconds = 0
	s.waitReason = ""
}

// ConsecutiveWaits 返回连续 wait 次数。
func (s *State) ConsecutiveWaits() int { return s.consecutiveWaits }

// ResetWaits 清零连续 wait。
func (s *State) ResetWaits() { s.consecutiveWaits = 0 }

func messageIDs(msgs []*domain.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.MessageID)
	}
	return out
}
