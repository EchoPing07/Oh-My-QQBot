package tool

import (
	"context"
	"fmt"
	"strconv"
)

// 内置工具的通用 schema 片段。

func objectSchema(properties map[string]any, required []string) map[string]any {
	if properties == nil {
		properties = map[string]any{}
	}
	if required == nil {
		required = []string{}
	}
	return map[string]any{
		"type":       "object",
		"properties": properties,
		"required":   required,
	}
}

// WaitTool 让 Planner 暂停并等待，或直接结束本轮思考。
//
// 对应 MaiBot builtin_tool/wait.py。
//
// # 1.4.4 把 stop 合并进来了
//
// 参考实现在 1.4.4 删掉了整个 stop.py，把语义并进 wait：
// `seconds` **不填 = 结束本轮思考**（等价旧 stop），
// 填了 = 定时等待。这样模型只需要记一个工具，
// 而不是在两个语义相近的工具之间犹豫。
//
// 这个合并有个必踩的坑：原来 seconds 是 **required**，
// 而 Execute 里的 `Seconds` 默认 0。如果只删 stop、不改 schema，
// 「不填 seconds」的含义会变成「等待 0 秒」——
// 表现是模型想结束，结果立刻把自己唤醒，空转一轮。
// 所以 schema 与 Execute 的缺省分支必须同时改。
type WaitTool struct{}

// NewWaitTool 创建 wait 工具。
//
// 连续 wait 的次数上限**不在这里判断**：它由 runtime 每次执行后
// 读配置比对（agent/runtime.go），这样改配置立刻生效。
// 早先这里存了一份 MaxConsecutive 副本，但从来没有人读它 ——
// 那种字段比没有更糟：后来人会以为改它就能调上限。
func NewWaitTool() *WaitTool { return &WaitTool{} }

func (t *WaitTool) Name() string { return "wait" }

// Description 逐字对齐参考实现 wait.py:29。
//
// 描述里必须写清「不填 = 结束本轮」，否则模型不会想到可以这样用 ——
// 它会继续在两个相近的意图之间猜，而猜错的代价是空转一轮。
func (t *WaitTool) Description() string {
	return "暂停当前思考，不发送消息。" +
		"不填 seconds 表示结束本轮，等待新消息；" +
		"填写 seconds 表示定时等待，普通群聊到期时按当前查看概率判断是否继续思考。" +
		"定时等待可能被新消息提前唤醒。"
}

// Schema 里 seconds **不是 required**。
//
// 对齐参考实现 wait.py:28-38：它只写了 type / minimum / description，
// 没有 required ——「不填」本身就是一种合法且重要的输入；
// 顶层还带 `additionalProperties: False`。
func (t *WaitTool) Schema() map[string]any {
	schema := objectSchema(map[string]any{
		"seconds": map[string]any{
			"type":        "integer",
			"minimum":     0,
			"description": "等待秒数。",
		},
	}, nil)
	schema["additionalProperties"] = false
	return schema
}

// 与 wait 结果相关的元数据键。
//
// 为什么用 Metadata 而不是让上层解析文案：文案是给人看的，
// 随时可能改措辞；上层（Loop）靠它区分「结束本轮」与「定时等待」
// 两种语义，用字符串匹配会在改字时静默失效。
const (
	// MetaWaitEndsTurn 标记这次 wait 是「结束本轮」（没填 seconds）。
	MetaWaitEndsTurn = "wait_ends_turn"
	// MetaWaitSeconds 携带本次定时等待的秒数。
	MetaWaitSeconds = "wait_seconds"
	// MetaConsecutiveWaitCount 携带「含本次在内的连续 wait 次数」。
	//
	// 对应参考实现 wait.py:73-76 的 metadata：`consecutive_wait_count`。
	// 计数只有循环层知道（agent.State），所以由 Runtime.ConsecutiveWaits 透出，
	// 工具自己再 +1。
	MetaConsecutiveWaitCount = "consecutive_wait_count"
)

func (t *WaitTool) Execute(ctx context.Context, inv Invocation, rt Runtime) (Result, error) {
	// 用指针区分「没填」与「填了 0」。
	//
	// 这是本次合并的核心：`seconds: 0` 与「不填 seconds」是两回事 ——
	// 前者是「立刻到期」，后者是「结束本轮」。用 int 的话两者都会是 0，
	// 语义就分不开了。
	var args struct {
		Seconds *int `json:"seconds"`
	}
	if err := inv.Decode(&args); err != nil {
		return ErrorResult("参数解析失败: %v", err), nil
	}

	// 不填 seconds = 结束本轮（等价旧 stop）。
	if args.Seconds == nil {
		rt.Stop("tool_wait_without_seconds")
		res := TextResult("已结束本轮思考，等待新消息。")
		res.Metadata = map[string]string{MetaWaitEndsTurn: "1"}
		return res, nil
	}

	seconds := *args.Seconds
	// 负数直接报错，不静默钳成 0。
	//
	// 逐字对齐参考实现 wait.py:16-17 的 `raise ValueError("seconds 必须是非负整数")`。
	// 钳成 0 的后果是「模型填 -1 → 我们当成 0 → 立刻唤醒自己空转一轮」，
	// 而且日志里看不出任何异常。
	if seconds < 0 {
		return ErrorResult("seconds 必须是非负整数"), nil
	}

	// 失败分支已删除。
	//
	// 这里曾经有 `如果 rt.Wait 返回错误就「连续 wait 达到上限、进入休息」`。
	// 那个上限（max_consecutive_wait_count）已按参考实现删掉，
	// Runtime.Wait 现在**永远返回 nil**，所以那段代码是死的：
	// 它的文案永远不会出现，但读代码的人会以为「连续 wait 还有上限」。
	// 保留一个永远不成立的分支比没有它更糟 —— 见 AGENTS.md 第 56 条。
	rt.Wait(float64(seconds), inv.Reasoning)

	// 回执文案逐字照抄参考实现 wait.py:69-76：
	//
	//	wait_detail = "本次连续思考已结束，定时等待 {n} 秒。私聊在收到新消息并完成防抖后或
	//	               倒计时到期时唤醒。普通群聊对新消息和到期倒计时均按当前查看概率判定。"
	//	content = f"{wait_detail}连续 wait 次数：{count}。"
	//
	// 注意这里不能承诺「新消息可提前结束等待」—— 群聊里参考明确说按查看概率判定。
	count := 1
	if rt != nil {
		count = rt.ConsecutiveWaits() + 1
	}
	res := TextResult(fmt.Sprintf(
		"本次连续思考已结束，定时等待 %d 秒。私聊在收到新消息并完成防抖后或倒计时到期时唤醒。"+
			"普通群聊对新消息和到期倒计时均按当前查看概率判定。"+
			"连续 wait 次数：%d。",
		seconds, count,
	))
	res.Metadata = map[string]string{
		MetaWaitSeconds:          strconv.Itoa(seconds),
		MetaConsecutiveWaitCount: strconv.Itoa(count),
	}
	return res, nil
}
