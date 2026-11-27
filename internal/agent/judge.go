package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/llm"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/tool"
)

// Planner 动作判断器。
//
// 对应参考实现 src/maisaka/planner_action_judge.py（142 行）。
//
// # 它修的是什么 bug
//
// 工具式 Planner 有一种典型的失败：模型**写出了想说的话，但没有调用任何工具**。
// 它把「打算说的内容」放在正文里，以为那就是回复，可我们这边的约定是
// 「要说话就调 reply 工具」—— 于是这一轮什么都不做：
//
//	if len(resp.ToolCalls) == 0 {
//	    res.End = CycleEnd{Reason: CycleEndNoTool}
//	    return res, nil
//	}
//
// 用户看到的现象是「机器人想了半天，一个字都没发」。而这个失败在日志里
// 完全正常：Planner 请求成功、有正文、没有错误。
//
// 参考实现 1.4.4 的修法不是重跑 Planner，而是**补一次轻量判断**：
// 拿 Planner 正文 + 最近几条真实消息，问一个便宜的模型
// 「他这是想回话，还是想等着？」——只给 reply / wait 两个工具，
// 强制它输出恰好一个调用。
//
// # 为什么不重跑 Planner
//
// 重跑会重新消耗一次完整 Planner 请求（含全部工具声明与长上下文），
// 而且很可能再次得到同样的「有正文无工具调用」。用 fast 模型 +
// 两个工具声明 + 最近 5 条消息，成本大约是重跑的十分之一。

// judgeSource 标记这次工具调用来自判断器补全。
//
// 写进额外字段供日志与调试区分：「这轮是模型自己调的 reply」与
// 「是判断器补出来的」在排查时是两件完全不同的事。
const judgeSource = "action_judge"

// judgeToolCallIDPrefix 是补全出来的工具调用 ID 前缀。
//
// 前缀让日志一眼能看出这是补全的而不是模型原生的。
const judgeToolCallIDPrefix = "call_action_judge_"

// judgeRecentMessages 是喂给判断器的最近真实消息条数。
//
// 参考实现 build_recent_chat_context 取 5 条，且**排除通知类消息**。
const judgeRecentMessages = 5

// plannerActionJudgment 是一次判断的结果。
type plannerActionJudgment struct {
	// Call 是补出来的工具调用。
	Call llm.ToolCall
	// Action 是工具名（reply / wait）。
	Action string
	// Duration 是这次判断的耗时，用于日志与成本观察。
	Duration time.Duration
}

// judgePlannerAction 判断「有正文、无工具调用」的 Planner 响应该做什么。
//
// 返回 (nil, nil) 表示不需要判断或不适用（例如工具声明里没有 reply/wait），
// 调用方应按原来的 no-tool 路径结束本轮。
//
// 返回 error 表示判断器自己出了问题（模型返回不合规）。
// 调用方应当**记日志并按 no-tool 结束**，不要让判断器的失败拖垮整轮 ——
// 它是个补救机制，补救失败不该比原来更糟。
func (l *Loop) judgePlannerAction(
	ctx context.Context,
	plannerText string,
	registry *tool.Registry,
	history []*domain.Message,
) (*plannerActionJudgment, error) {
	text := strings.TrimSpace(plannerText)
	if text == "" {
		return nil, nil
	}

	// 只给 reply / wait。缺任何一个都不判断 —— 参考
	// planner_action_judge.py:60-62 就是这么判的：
	// 判断器的全部意义是「在说话和等待之间选一个」，
	// 缺一个选项时它无从选起，硬判会出错。
	replyDef, hasReply := findToolDefinition(registry.Definitions(), "reply")
	waitDef, hasWait := findToolDefinition(registry.Definitions(), "wait")
	if !hasReply || !hasWait {
		return nil, nil
	}

	judgePrompt := l.prompts.JudgePrompt()
	if judgePrompt == "" {
		// 模板缺失时跳过而不是报错：判断器是补救机制，
		// 它不可用应该退回原行为，而不是让整轮失败。
		return nil, nil
	}

	payload := map[string]any{
		"recent_chat":  buildRecentChatForJudge(history, judgeRecentMessages),
		"planner_text": text,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("序列化判断器请求失败: %w", err)
	}

	start := time.Now()
	resp, err := l.llm.Generate(ctx, judgeTaskName(l.cfg), &llm.Request{
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: judgePrompt},
			{Role: llm.RoleUser, Content: string(body)},
		},
		Temperature: floatPtr(0),
		Tools:       []llm.ToolDefinition{replyDef, waitDef},
	})
	if err != nil {
		return nil, fmt.Errorf("判断器请求失败: %w", err)
	}

	// 必须**恰好一个**调用。
	//
	// 参考实现 planner_action_judge.py:118-120：
	//   if len(calls) != 1: raise RespParseException(...)
	// 理由：判断器被要求「必须且只能调用一次」，返回 0 个说明它没照做、
	// 返回 2 个说明它想同时说话和等待 —— 两种都不能猜。
	if len(resp.ToolCalls) != 1 {
		return nil, fmt.Errorf("判断器必须返回且仅返回一个 reply 或 wait 工具调用，实际 %d 个", len(resp.ToolCalls))
	}

	call := resp.ToolCalls[0]
	name := strings.TrimSpace(call.Function.Name)
	if name != "reply" && name != "wait" {
		return nil, fmt.Errorf("判断器返回了无效工具 %q（只允许 reply / wait）", name)
	}

	// 参数必须能解成 JSON —— 解不开说明模型输出的是坏 JSON，
	// 直接注入会在工具执行阶段报一个更难懂的错。
	if args := strings.TrimSpace(call.Function.Arguments); args != "" {
		var probe map[string]any
		if err := json.Unmarshal([]byte(args), &probe); err != nil {
			return nil, fmt.Errorf("判断器返回的 %s 参数不是合法 JSON: %w", name, err)
		}
	}

	return &plannerActionJudgment{
		Call: llm.ToolCall{
			// 前缀标明来源；模型原生的 ID 由 Provider 生成，不会有这个前缀。
			ID:   judgeToolCallIDPrefix + shortID(),
			Type: "function",
			Function: llm.ToolCallFunction{
				Name:      name,
				Arguments: call.Function.Arguments,
			},
		},
		Action:   name,
		Duration: time.Since(start),
	}, nil
}

// judgeTaskName 选判断器用的模型任务槽。
//
// 参考实现用独立的 "fast_model" 槽位。我们没有那个任务槽，
// 退一步复用 TaskUtils —— 它是「杂务」档，语义上最接近
// 「便宜、快、不值得占用主模型」。
//
// 这是一处**有意偏离**：AGENTS 的既定策略是「很难复刻就找简单平替」，
// 而新增一个任务槽要求用户多配一份模型，成本远高于收益。
// 若将来真的要独立槽位，把这里换成 config.TaskFast 即可，
// 调用点不用改。
func judgeTaskName(*config.Store) config.TaskName {
	return config.TaskUtils
}

// findToolDefinition 在工具声明里按名字找。
func findToolDefinition(defs []llm.ToolDefinition, name string) (llm.ToolDefinition, bool) {
	for _, d := range defs {
		if d.Function.Name == name {
			return d, true
		}
	}
	return llm.ToolDefinition{}, false
}

// buildRecentChatForJudge 取最近 n 条真实聊天消息的可见文本。
//
// 对齐参考实现 build_recent_chat_context：
//   - **只取真实聊天消息**，排除机器人自己的发言与工具结果；
//   - 倒序找够 n 条后反转，保持时间顺序；
//   - 用 render_visible_text —— 也就是模型看到的那种带属性前缀的形式。
//
// 为什么要排除机器人自己的发言：判断器要回答的是「用户说了这些之后，
// 木木该不该说话」。把木木自己刚才说的话混进去，会让它倾向于
// 「我刚说过，不用再说」或者反过来重复自己。
func buildRecentChatForJudge(history []*domain.Message, n int) []string {
	if n <= 0 || len(history) == 0 {
		return []string{}
	}

	recent := make([]string, 0, n)
	for i := len(history) - 1; i >= 0 && len(recent) < n; i-- {
		m := history[i]
		if m == nil || m.IsSelf {
			continue
		}
		text := strings.TrimSpace(RenderMessage(m))
		if text == "" {
			continue
		}
		recent = append(recent, text)
	}

	// 反转回时间顺序：判断器看到的上下文应该和真实时间线一致。
	for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
		recent[i], recent[j] = recent[j], recent[i]
	}
	return recent
}

// floatPtr 是取 float64 指针的小工具（零值在 llm.Request 里表示「不发送」，
// 所以温度必须用指针表达「明确要 0」）。
func floatPtr(v float64) *float64 { return &v }

// shortID 生成一个短随机标识，只用于给补出来的调用起 ID。
//
// 不引入 uuid 依赖（本项目刻意保持极少依赖），用时间纳秒兜底 ——
// 它只需要在单次运行的日志里可区分，不承担唯一性保证。
func shortID() string {
	return fmt.Sprintf("%d", time.Now().UnixNano())
}
