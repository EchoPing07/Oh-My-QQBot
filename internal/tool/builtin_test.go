package tool

// 本文件覆盖内置工具：reply / wait / stop。
// 只新建测试文件，不修改生产代码。

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unsafe"
)

// TestReplyToolMissingReferenceFallsBackToReasoning
// 防的是「Planner 忘了填 chat_anlyze 就整轮失败」：
// 工具应该用 Planner 正文兜底，而不是直接拒绝。
//
// 旧参数名 reply_reference 仍然被接受（1.3.12 遗留，模型可能还在用），
// 所以这条用旧字段名测兜底路径也顺带守了兼容性。
func TestReplyToolMissingReferenceFallsBackToReasoning(t *testing.T) {
	rt := newFakeRuntime()
	tl := NewReplyTool(false)

	inv := invJSON("reply", `{"msg_id":"m1","reply_reference":"   "}`)
	inv.Reasoning = "  用户在问我吃了没，我想回一句刚吃完  "

	res, err := tl.Execute(context.Background(), inv, rt)
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if res.IsError {
		t.Fatalf("应走兜底而不是报错，实际内容 %q", res.Content)
	}
	if len(rt.replyCalls) != 1 {
		t.Fatalf("Reply 应被调用 1 次，实际 %d 次", len(rt.replyCalls))
	}
	if got, want := rt.replyCalls[0].Reference, "用户在问我吃了没，我想回一句刚吃完"; got != want {
		t.Errorf("Reference = %q，期望 %q（应取 Reasoning 并去空白）", got, want)
	}
}

// TestReplyToolEmptyReferenceAndReasoning 校验两者都为空时返回错误结果。
//
// 文案逐字对齐参考实现 reply.py:538-544。
func TestReplyToolEmptyReferenceAndReasoning(t *testing.T) {
	rt := newFakeRuntime()
	tl := NewReplyTool(false)

	res, err := tl.Execute(context.Background(), invJSON("reply", `{"msg_id":"m1"}`), rt)
	if err != nil {
		t.Fatalf("工具错误应体现在结果里而不是 error: %v", err)
	}
	if !res.IsError {
		t.Fatal("chat_anlyze 与 Reasoning 都为空时应返回错误结果")
	}
	if !strings.Contains(res.Content, "chat_anlyze") {
		t.Errorf("错误内容 = %q，期望提到 chat_anlyze", res.Content)
	}
	if len(rt.replyCalls) != 0 {
		t.Error("校验失败时不应调用 Reply")
	}
}

// TestReplyToolPassesAttachments 是本文件的重点：
// attach_at / attach_pic / reply_style 必须原样传进 ReplyRequest，
// 传丢了就是 AGENTS.md 里那条「@ 和图片发不出去」的回归。
func TestReplyToolPassesAttachments(t *testing.T) {
	rt := newFakeRuntime()
	rt.replyFn = func(ReplyRequest) (ReplyOutcome, error) {
		return ReplyOutcome{Text: "收到了", MessageIDs: []string{"m-out-1", "m-out-2"}}, nil
	}
	tl := NewReplyTool(true)

	args := `{
		"msg_id": " m1 ",
		"reply_reference": " 用户问我吃了没 ",
		"reply_style": " 简短表达 ",
		"attach_at": ["m1", "m2"],
		"attach_pic": [{"msg_id":"m1","index":0},{"msg_id":"m2","index":2}]
	}`

	res, err := tl.Execute(context.Background(), invJSON("reply", args), rt)
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if res.IsError {
		t.Fatalf("不应失败，实际 %q", res.Content)
	}
	if len(rt.replyCalls) != 1 {
		t.Fatalf("Reply 应被调用 1 次，实际 %d 次", len(rt.replyCalls))
	}

	req := rt.replyCalls[0]
	if req.MsgID != "m1" {
		t.Errorf("MsgID = %q，期望 %q（应去空白）", req.MsgID, "m1")
	}
	if req.Reference != "用户问我吃了没" {
		t.Errorf("Reference = %q，期望 %q", req.Reference, "用户问我吃了没")
	}
	if req.Style != "简短表达" {
		t.Errorf("Style = %q，期望 %q", req.Style, "简短表达")
	}
	if len(req.AttachAt) != 2 || req.AttachAt[0] != "m1" || req.AttachAt[1] != "m2" {
		t.Errorf("AttachAt = %v，期望 [m1 m2]", req.AttachAt)
	}
	if len(req.AttachPics) != 2 {
		t.Fatalf("AttachPics 数量 = %d，期望 2", len(req.AttachPics))
	}
	if req.AttachPics[0] != (AttachPic{MsgID: "m1", Index: 0}) {
		t.Errorf("AttachPics[0] = %+v，期望 {m1 0}", req.AttachPics[0])
	}
	if req.AttachPics[1] != (AttachPic{MsgID: "m2", Index: 2}) {
		t.Errorf("AttachPics[1] = %+v，期望 {m2 2}", req.AttachPics[1])
	}

	// 发出去的消息 ID 要回给模型，方便它引用自己刚说的话。
	if !strings.Contains(res.Content, "m-out-1") || !strings.Contains(res.Content, "m-out-2") {
		t.Errorf("结果内容 = %q，期望带上消息编号", res.Content)
	}

	// 回复文本要记进引用计数器。
	if len(rt.rememberCalls) != 1 || rt.rememberCalls[0] != "收到了" {
		t.Errorf("RememberReply 调用 = %v，期望 [收到了]", rt.rememberCalls)
	}
}

// TestReplyToolNoMessageIDs 校验发送成功但没有消息 ID 时的文案。
func TestReplyToolNoMessageIDs(t *testing.T) {
	rt := newFakeRuntime()
	rt.replyFn = func(ReplyRequest) (ReplyOutcome, error) {
		return ReplyOutcome{Text: "嗯"}, nil
	}
	tl := NewReplyTool(false)

	res, err := tl.Execute(context.Background(), invJSON("reply", `{"msg_id":"m1","reply_reference":"随便回"}`), rt)
	if err != nil || res.IsError {
		t.Fatalf("不应失败: %v / %+v", err, res)
	}
	if res.Content != "已发送回复。" {
		t.Errorf("结果内容 = %q，期望 %q", res.Content, "已发送回复。")
	}
}

// TestReplyToolSendError 校验发送失败被转成错误结果（而不是 panic 或 error）。
func TestReplyToolSendError(t *testing.T) {
	rt := newFakeRuntime()
	rt.replyFn = func(ReplyRequest) (ReplyOutcome, error) { return ReplyOutcome{}, errFake }
	tl := NewReplyTool(false)

	res, err := tl.Execute(context.Background(), invJSON("reply", `{"msg_id":"m1","reply_reference":"回应"}`), rt)
	if err != nil {
		t.Fatalf("工具错误应体现在结果里: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Content, "发送失败") {
		t.Errorf("结果 = %+v，期望是发送失败的错误结果", res)
	}
	if len(rt.rememberCalls) != 0 {
		t.Error("发送失败时不应调用 RememberReply")
	}
}

// TestReplyToolBadArgs 校验参数不是合法 JSON 时报错结果。
func TestReplyToolBadArgs(t *testing.T) {
	tl := NewReplyTool(false)
	res, err := tl.Execute(context.Background(), invJSON("reply", `{`), newFakeRuntime())
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Content, "参数解析失败") {
		t.Errorf("结果 = %+v，期望参数解析失败", res)
	}
}

// TestReplyToolSchemaAttachAtGated 防的是「enable_reply_at=false 时仍然告诉模型可以 @」。
//
// 1.4.8 的 required 只有 chat_anlyze 一项（reply.py:285），
// msg_id 已改为可选（省略 = 向当前会话主动发言）。
func TestReplyToolSchemaAttachAtGated(t *testing.T) {
	on := NewReplyTool(true)
	off := NewReplyTool(false)

	propsOf := func(t *testing.T, tl *ReplyTool) map[string]any {
		t.Helper()
		props, ok := tl.Schema()["properties"].(map[string]any)
		if !ok {
			t.Fatal("schema 缺少 properties")
		}
		return props
	}

	if _, ok := propsOf(t, on)["attach_at"]; !ok {
		t.Error("enable_reply_at=true 时 schema 应包含 attach_at")
	}
	if _, ok := propsOf(t, off)["attach_at"]; ok {
		t.Error("enable_reply_at=false 时 schema 不应包含 attach_at")
	}
	for _, key := range []string{
		"msg_id", "chat_anlyze", "reply_style", "attach_pic",
		"after_reply", "wait_seconds",
	} {
		if _, ok := propsOf(t, off)[key]; !ok {
			t.Errorf("schema 缺少 %s", key)
		}
	}

	required, ok := off.Schema()["required"].([]string)
	if !ok || len(required) != 1 || required[0] != "chat_anlyze" {
		t.Fatalf("required = %v，期望只有 chat_anlyze", off.Schema()["required"])
	}
	// msg_id 绝不能回到 required：那会让「主动发言」这条路被 schema 挡住。
	for _, r := range required {
		if r == "msg_id" {
			t.Error("msg_id 不该是 required（1.4.8 允许省略 = 主动发言）")
		}
	}
}

// TestReplyToolSchemaAttachAtHiddenInPrivate 守「私聊不暴露 attach_at」。
//
// 参考实现按 scene 判断：群聊看配置、私聊恒 False
// （scenes/private/behavior.py:43-45）。QQ 私聊没有 @ 概念，
// 暴露它只会让模型多填一个无效参数。
func TestReplyToolSchemaAttachAtHiddenInPrivate(t *testing.T) {
	group := NewReplyToolScoped(func() bool { return true }, func() bool { return true })
	private := NewReplyToolScoped(func() bool { return true }, func() bool { return false })

	propsOf := func(tl *ReplyTool) map[string]any {
		props, _ := tl.Schema()["properties"].(map[string]any)
		return props
	}
	if _, ok := propsOf(group)["attach_at"]; !ok {
		t.Error("群聊 + 开关打开时应暴露 attach_at")
	}
	if _, ok := propsOf(private)["attach_at"]; ok {
		t.Error("私聊不该暴露 attach_at，即使配置开关打开")
	}
}

// TestReplyToolAfterReplyContinue 守「after_reply=continue 继续循环」。
//
// 参考实现 reply.py:453-463 校验后把 after_reply 写进 metadata，
// 由循环层决定继续/等待/结束（reasoning_engine.py:2309-2322）。
func TestReplyToolAfterReplyContinue(t *testing.T) {
	rt := newFakeRuntime()
	tl := NewReplyTool(false)

	args := `{"chat_anlyze":"问吃了没","after_reply":"continue"}`
	res, err := tl.Execute(context.Background(), invJSON("reply", args), rt)
	if err != nil || res.IsError {
		t.Fatalf("不应失败: %v / %+v", err, res)
	}
	if got := res.Metadata[MetaReplyAfterReply]; got != "continue" {
		t.Errorf("MetaReplyAfterReply = %q，期望 continue", got)
	}
	if _, ok := res.Metadata[MetaReplyWaitSeconds]; ok {
		t.Error("continue 不该带 wait_seconds")
	}
}

// TestReplyToolAfterReplyWaitWithSeconds 守「wait + wait_seconds 带出秒数」。
func TestReplyToolAfterReplyWaitWithSeconds(t *testing.T) {
	rt := newFakeRuntime()
	tl := NewReplyTool(false)

	args := `{"chat_anlyze":"问吃了没","after_reply":"wait","wait_seconds":30}`
	res, err := tl.Execute(context.Background(), invJSON("reply", args), rt)
	if err != nil || res.IsError {
		t.Fatalf("不应失败: %v / %+v", err, res)
	}
	if got := res.Metadata[MetaReplyAfterReply]; got != "wait" {
		t.Errorf("MetaReplyAfterReply = %q，期望 wait", got)
	}
	if got := res.Metadata[MetaReplyWaitSeconds]; got != "30" {
		t.Errorf("MetaReplyWaitSeconds = %q，期望 30", got)
	}
}

// TestReplyToolAfterReplyValidation 守三条校验（参考 reply.py:453-463）。
func TestReplyToolAfterReplyValidation(t *testing.T) {
	cases := []struct {
		name    string
		args    string
		wantErr string
	}{
		{
			name:    "continue 不许带等待时间",
			args:    `{"chat_anlyze":"x","after_reply":"continue","wait_seconds":10}`,
			wantErr: "不能填写等待时间",
		},
		{
			name:    "枚举外的值",
			args:    `{"chat_anlyze":"x","after_reply":"later"}`,
			wantErr: "必须为 continue 或 wait",
		},
		{
			name:    "负数秒数",
			args:    `{"chat_anlyze":"x","after_reply":"wait","wait_seconds":-1}`,
			wantErr: "必须是非负整数",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rt := newFakeRuntime()
			res, err := NewReplyTool(false).Execute(context.Background(), invJSON("reply", c.args), rt)
			if err != nil {
				t.Fatalf("不应返回 error: %v", err)
			}
			if !res.IsError || !strings.Contains(res.Content, c.wantErr) {
				t.Errorf("结果 = %+v，期望包含 %q", res, c.wantErr)
			}
			if len(rt.replyCalls) != 0 {
				t.Error("校验失败时不该真的发送")
			}
		})
	}
}

// TestReplyToolWaitSecondsZeroIsNotUnset 守「wait_seconds=0 与不填是两回事」。
//
// 与 wait 工具同一个坑：用指针解析，0 表示「立刻到期再判断」，
// 不填表示「结束本轮」。
func TestReplyToolWaitSecondsZeroIsNotUnset(t *testing.T) {
	rt := newFakeRuntime()
	args := `{"chat_anlyze":"x","after_reply":"wait","wait_seconds":0}`
	res, err := NewReplyTool(false).Execute(context.Background(), invJSON("reply", args), rt)
	if err != nil || res.IsError {
		t.Fatalf("不应失败: %v / %+v", err, res)
	}
	if got := res.Metadata[MetaReplyWaitSeconds]; got != "0" {
		t.Errorf("MetaReplyWaitSeconds = %q，期望 0（与不填区分开）", got)
	}
}

// TestReplyToolTargetNotFoundIsHardFailure 守「msg_id 查不到要硬失败」。
//
// 参考实现 reply.py:559-572 明确报「未找到要回复的目标消息，msg_id=…」，
// 而不是静默改成「向当前会话说话」—— 后者会让回复挂到错误的目标上，
// 且日志里看不出异常。
func TestReplyToolTargetNotFoundIsHardFailure(t *testing.T) {
	rt := newFakeRuntime()
	rt.replyFn = func(ReplyRequest) (ReplyOutcome, error) {
		return ReplyOutcome{}, fmt.Errorf("%w: msg_id=m1", ErrTargetMessageNotFound)
	}

	args := `{"msg_id":"m1","chat_anlyze":"回应"}`
	res, err := NewReplyTool(false).Execute(context.Background(), invJSON("reply", args), rt)
	if err != nil {
		t.Fatalf("工具错误应体现在结果里: %v", err)
	}
	if !res.IsError {
		t.Fatalf("找不到目标消息应返回错误结果，实际 %+v", res)
	}
	if !strings.Contains(res.Content, "未找到要回复的目标消息") {
		t.Errorf("错误内容 = %q，期望明确说明未找到目标", res.Content)
	}
}

// TestWaitTool 覆盖 wait 的正常路径与回执文案。
//
// 「负数归零」那条用例改成「负数报错」（见 TestWaitNegativeSecondsIsError）：
// 参考实现 wait.py:16-17 是 `raise ValueError("seconds 必须是非负整数")`，
// 我们以前静默钳成 0，等于「模型填 -1 → 立刻唤醒自己空转一轮」。
//
// 「连续上限」那条用例已删除：max_consecutive_wait_count 这个配置项
// 按参考实现整项删掉了，`Runtime.Wait` 现在永远返回 nil，
// 于是「达到上限」这个分支在工具里成了死代码，也一并删了。
// 参考实现 runtime.py:1685 的注释写得很清楚：
// 「增加连续等待计数，但绝不强制停止」—— 到 3 次之后靠提示词引导。
func TestWaitTool(t *testing.T) {
	rt := newFakeRuntime()
	rt.consecutiveWaits = 2
	tl := NewWaitTool()

	inv := invJSON("wait", `{"seconds":5}`)
	inv.Reasoning = "还在等对方补充"
	res, err := tl.Execute(context.Background(), inv, rt)
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if res.IsError {
		t.Errorf("应返回成功结果，实际 %+v", res)
	}
	// 文案逐字对齐参考实现 wait.py:69-76。
	wantContains := "本次连续思考已结束，定时等待 5 秒。" +
		"私聊在收到新消息并完成防抖后或倒计时到期时唤醒。" +
		"普通群聊对新消息和到期倒计时均按当前查看概率判定。" +
		"连续 wait 次数：3。"
	if res.Content != wantContains {
		t.Errorf("结果内容 = %q，期望 %q", res.Content, wantContains)
	}
	if len(rt.waitCalls) != 1 {
		t.Fatalf("Wait 应被调用 1 次，实际 %d 次", len(rt.waitCalls))
	}
	if rt.waitCalls[0].seconds != 5 {
		t.Errorf("等待秒数 = %v，期望 5", rt.waitCalls[0].seconds)
	}
	if rt.waitCalls[0].reason != "还在等对方补充" {
		t.Errorf("等待原因 = %q，期望取 Reasoning", rt.waitCalls[0].reason)
	}
	// metadata 要带 consecutive_wait_count（参考 wait.py:73-76）。
	if got := res.Metadata[MetaConsecutiveWaitCount]; got != "3" {
		t.Errorf("MetaConsecutiveWaitCount = %q，期望 3", got)
	}
}

// TestWaitNegativeSecondsIsError 守「负数 seconds 报错，不静默钳成 0」。
//
// 参考实现 wait.py:16-17 是 `raise ValueError("seconds 必须是非负整数")`。
// 钳成 0 的后果是「模型填 -1 → 我们当成 0 → 立刻唤醒自己空转一轮」，
// 而且日志里看不出任何异常。
func TestWaitNegativeSecondsIsError(t *testing.T) {
	rt := newFakeRuntime()
	res, err := NewWaitTool().Execute(context.Background(), invJSON("wait", `{"seconds":-3}`), rt)
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if !res.IsError {
		t.Fatalf("负数 seconds 应返回错误结果，实际 %+v", res)
	}
	if !strings.Contains(res.Content, "必须是非负整数") {
		t.Errorf("错误内容 = %q，期望提到非负整数", res.Content)
	}
	if len(rt.waitCalls) != 0 {
		t.Errorf("负数不该调 Wait，实际调用 %d 次", len(rt.waitCalls))
	}
}

// TestWaitToolIgnoresWaitError 守「工具不再对 Wait 的错误做特殊处理」。
//
// 现在 Runtime.Wait 永远返回 nil，所以这条测的是「即使有人把 Wait 改成
// 会返回错误，工具也不该伪造一个『达到上限』的成功结果」——
// 那种写法会让失败看起来像成功，是最糟的一类错误。
func TestWaitToolIgnoresWaitError(t *testing.T) {
	rt := newFakeRuntime()
	rt.waitFn = func(float64, string) error { return errFake }

	res, err := NewWaitTool().Execute(
		context.Background(), invJSON("wait", `{"seconds":10}`), rt)
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if strings.Contains(res.Content, "连续 wait 已达到上限") {
		t.Errorf("不该再有「连续上限」这套说法，实际 %q", res.Content)
	}
}

// TestWaitToolBadArgs 校验非法参数被拒绝。
func TestWaitToolBadArgs(t *testing.T) {
	tl := NewWaitTool()
	res, err := tl.Execute(context.Background(), invJSON("wait", `{"seconds":"五"}`), newFakeRuntime())
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Content, "参数解析失败") {
		t.Errorf("结果 = %+v，期望参数解析失败", res)
	}
}

// TestWaitToolHasNoCachedLimit 守的是「没有冗余字段」。
//
// 连续 wait 的上限由 runtime 每次读配置比对，WaitTool 里不该再存一份
// 副本 —— 那个字段从来没人读，却会让维护者以为改它就能调上限
// （AGENTS.md 第 56 条）。
func TestWaitToolHasNoCachedLimit(t *testing.T) {
	tl := NewWaitTool()
	if tl.Name() != "wait" {
		t.Errorf("名字 = %q", tl.Name())
	}
	// 结构体里只剩零字段：任何人想加回缓存字段都要先改这条断言。
	if size := unsafe.Sizeof(*tl); size != 0 {
		t.Errorf("WaitTool 大小 = %d，不该再持有字段（缓存上限会与配置脱钩）", size)
	}
}

// TestWaitWithoutSecondsEndsTurn 守「不填 seconds = 结束本轮」。
//
// 这是 1.4.4 把 stop 合并进 wait 的核心语义。
// 必须真的调 Runtime.Stop，否则模型以为结束了、循环却继续转。
//
// 注意默认 cmd 是 stop 工具曾经的行为；现在 wait 不带参数等价于它。
func TestWaitWithoutSecondsEndsTurn(t *testing.T) {
	rt := newFakeRuntime()
	res, err := NewWaitTool().Execute(context.Background(), invJSON("wait", `{}`), rt)
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if res.IsError {
		t.Errorf("wait 应成功，实际 %+v", res)
	}
	if len(rt.stopCalls) != 1 {
		t.Fatalf("不填 seconds 时 Stop 应被调用 1 次，实际 %d 次", len(rt.stopCalls))
	}
	if rt.stopCalls[0] != "tool_wait_without_seconds" {
		t.Errorf("Stop 原因 = %q，期望 %q", rt.stopCalls[0], "tool_wait_without_seconds")
	}
	if !strings.Contains(res.Content, "已结束本轮思考") {
		t.Errorf("结果内容 = %q，期望提示已结束", res.Content)
	}
	// 上层靠这个标记区分「结束本轮」与「定时等待」，不能靠文案。
	if res.Metadata[MetaWaitEndsTurn] != "1" {
		t.Errorf("缺 MetaWaitEndsTurn 标记，Metadata = %v", res.Metadata)
	}
}

// TestWaitWithSecondsDoesNotEndTurn 与上一条成对：
// 填了 seconds 是定时等待，**不能**调 Stop。
//
// 只测「不填会 Stop」不测「填了不 Stop」的话，
// 把两者写成同一个分支也会全绿。
func TestWaitWithSecondsDoesNotEndTurn(t *testing.T) {
	rt := newFakeRuntime()
	res, err := NewWaitTool().Execute(context.Background(), invJSON("wait", `{"seconds":30}`), rt)
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if len(rt.stopCalls) != 0 {
		t.Errorf("填了 seconds 时不该 Stop，实际调用 %d 次", len(rt.stopCalls))
	}
	if len(rt.waitCalls) != 1 {
		t.Fatalf("Wait 应被调用 1 次，实际 %d 次", len(rt.waitCalls))
	}
	if res.Metadata[MetaWaitSeconds] != "30" {
		t.Errorf("MetaWaitSeconds = %q，期望 30", res.Metadata[MetaWaitSeconds])
	}
	// 不该带「结束本轮」标记。
	if res.Metadata[MetaWaitEndsTurn] == "1" {
		t.Error("定时等待不该带 MetaWaitEndsTurn 标记")
	}
}

// TestWaitZeroSecondsIsNotEndTurn 守「seconds: 0 与不填是两回事」。
//
// 这是用指针而不是 int 解析参数的理由：
// 用 int 的话两者都是 0，语义就分不开了 ——
// 表现是「想结束本轮，结果立刻把自己唤醒」，空转一轮。
func TestWaitZeroSecondsIsNotEndTurn(t *testing.T) {
	rt := newFakeRuntime()
	res, err := NewWaitTool().Execute(context.Background(), invJSON("wait", `{"seconds":0}`), rt)
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if len(rt.stopCalls) != 0 {
		t.Errorf("seconds=0 是定时等待，不该 Stop，实际调用 %d 次", len(rt.stopCalls))
	}
	if len(rt.waitCalls) != 1 {
		t.Fatalf("Wait 应被调用 1 次，实际 %d 次", len(rt.waitCalls))
	}
	if res.Metadata[MetaWaitSeconds] != "0" {
		t.Errorf("MetaWaitSeconds = %q，期望 0", res.Metadata[MetaWaitSeconds])
	}
}

// TestWaitSecondsIsOptional 守 schema 里 seconds 不是 required。
//
// 如果只删 stop、不改 schema，「不填 seconds」在模型侧根本不合法，
// 它会以为必须填一个数，于是永远走不到「结束本轮」那条路。
func TestWaitSecondsIsOptional(t *testing.T) {
	schema := NewWaitTool().Schema()
	required, _ := schema["required"].([]string)
	for _, r := range required {
		if r == "seconds" {
			t.Fatal("seconds 不该是 required：不填它 = 结束本轮，是合法的用法")
		}
	}
	// 但属性定义还在（要能填）。
	props, _ := schema["properties"].(map[string]any)
	if _, ok := props["seconds"]; !ok {
		t.Error("seconds 仍应作为可选属性存在")
	}
}

// TestBuiltinToolNames 校验内置工具名稳定，提示词与注册表都依赖这些字符串。
func TestBuiltinToolNames(t *testing.T) {
	cases := []struct {
		tool Tool
		want string
	}{
		{NewReplyTool(false), "reply"},
		{NewWaitTool(), "wait"},
		{NewQueryMemoryTool(), "query_memory"},
		// send_emoji / show_emoji_list 已删除：1.4.8 删掉了
		// builtin_tool/send_emoji.py 与 show_emoji_list.py，
		// 表情包能力并入 reply 的 attach_emoji。
		// 见 AGENTS 与 app.go 的说明。
	}
	for _, c := range cases {
		if got := c.tool.Name(); got != c.want {
			t.Errorf("工具名 = %q，期望 %q", got, c.want)
		}
		if c.tool.Description() == "" {
			t.Errorf("工具 %s 的说明不应为空", c.want)
		}
		if c.tool.Schema()["type"] != "object" {
			t.Errorf("工具 %s 的 schema type 应为 object", c.want)
		}
	}
}
