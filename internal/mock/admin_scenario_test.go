package mock_test

// 群管理工具（set_mute / kick_member / recall_message）的端到端场景测试。
//
// # 这一层测的是什么
//
// 单测（internal/tool/admin_test.go）用的是假 Lookup，
// 证明不了「真实的 msg_id 真的能在库里查到、并且解析出正确的群与成员」——
// 那正是这三个工具唯一的输入来源。这里走完整链路：
//
//	入站消息 → Hub 落库 → Planner 看到 msg_id → 调工具
//	→ 工具按 msg_id 反查库 → 调平台接口 → 结果写回上下文
//
// 断言落在平台接口的调用记录上（Harness.Admin），不是「没报错」。
//
// # 这里的两个防竞态约定（踩过，别再踩）
//
// 1. **动作只能发生一次**。断言「接口被调用了几次」时，绝不能让 Planner
//    在每一轮都返回同一个工具调用 —— 那一轮的轮数就变成了调用次数，
//    断言随即变成移动靶。所以用 adminPlan 的步骤队列：每个动作只在
//    一次请求上返回，用完之后一律返回不带参数的 wait（结束本轮）。
//
// 2. **等「这一轮停下来」，而不是「等第 N 次请求发出」**。
//    `WaitForLLMCalls(N)` 只等到第 N 次 Planner **请求**发出，此时这一轮
//    可能还在跑，紧接着读 Admin.Calls() 读到的可能是半截。所以断言前
//    一律走 waitAdminTurn：步骤队列已清空 + 请求数与调用数连续安静 quietMs。
//    负向断言（「一次都没调」）尤其只能靠这个判据，否则「还没轮到」会被
//    当成「正确地拒绝了」。

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/mock"
)

// errFakeAdmin 是注入给 RecordingAdmin 的假失败。
var errFakeAdmin = errors.New("接口不可用")

// adminQuiet 是「这一轮停下来了」的安静窗口。
//
// 取 400ms：一轮里的相邻 Planner 请求间隔通常在几十毫秒内，
// 而工具执行（禁言/撤回都是纯 HTTP 打桩，不发网络）也不会超过这个量级。
// 太小会把「工具还在跑」误判成「结束了」；太大会让每个用例多等。
const adminQuiet = 400 * time.Millisecond

// adminPlan 按顺序消费预设步骤，用完后一律返回「结束本轮」。
//
// 用步骤队列而不是「第一次调用做动作」的 bool，是因为有的场景需要
// 分两次投递消息、在两个时间点各做一个动作（见私聊撤回那条）。
// 队列天然支持「随时再 push 一步」，且每个步骤只被消费一次，
// 所以无论 Planner 这一轮跑了多少次请求，动作次数都确定。
type adminPlan struct {
	mu    sync.Mutex
	steps []func(req *mock.RecordedRequest) *mock.Reply
}

// push 追加一个步骤。
func (p *adminPlan) push(fn func(req *mock.RecordedRequest) *mock.Reply) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.steps = append(p.steps, fn)
}

// exhausted 报告步骤是否已全部消费。
func (p *adminPlan) exhausted() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.steps) == 0
}

// reply 实现 mock.HarnessOptions.Planner。
func (p *adminPlan) reply(req *mock.RecordedRequest) *mock.Reply {
	p.mu.Lock()
	defer p.mu.Unlock()

	if len(p.steps) == 0 {
		// 不带参数的 wait = 结束本轮（1.4.8 删掉 stop 后的语义）。
		// 用 stop 会调一个不存在的工具，工具结果是错误，
		// 后续断言就都建立在错误路径上了（AGENTS 第 207 条）。
		return mock.ToolReply("wait", `{}`)
	}
	fn := p.steps[0]
	p.steps = p.steps[1:]
	return fn(req)
}

// waitAdminTurn 等到「这一轮真的停下来」，再允许断言。
//
// 判据是两条同时成立：
//  1. 预设步骤已全部消费 —— 不会再有新的动作被触发；
//  2. Planner 请求数与 Admin 调用数连续 adminQuiet 都没有变化 ——
//     这一轮既没有新的思考请求，也没有正在收尾的工具调用。
//
// 为什么不能只用 WaitForLLMCalls(N)：那等的是「第 N 次请求发出」，
// 之后这一轮仍在跑（还会再来请求、还会再调工具），
// 紧跟其后的 Admin.Calls() 读到的是半截。实测断言点读到 4、
// 两秒后变成 16，全程只有「读的时机」不同，没有「调用次数」不同。
func waitAdminTurn(t *testing.T, h *mock.Harness, plan *adminPlan) {
	t.Helper()

	const timeout = 30 * time.Second
	deadline := time.Now().Add(timeout)

	lastRequests, lastCalls := -1, -1
	lastChange := time.Now()

	for {
		requests := len(h.PlannerRequests())
		calls := len(h.Admin.Calls())

		if requests != lastRequests || calls != lastCalls {
			lastRequests, lastCalls = requests, calls
			lastChange = time.Now()
		} else if plan.exhausted() && time.Since(lastChange) >= adminQuiet {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("等待本轮结束超时（%v）：Planner %d 次、群管理调用 %d 次、剩余步骤 %d",
				timeout, requests, calls, len(plan.steps))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// newAdminHarness 构造一个用 adminPlan 驱动的 harness。
func newAdminHarness(t *testing.T, setup func(*config.Config)) (*mock.Harness, *adminPlan) {
	t.Helper()

	plan := &adminPlan{}
	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: setup,
		Planner: func(req *mock.RecordedRequest, _ int) *mock.Reply {
			return plan.reply(req)
		},
		Replyer: func(_ *mock.RecordedRequest, _ int) *mock.Reply {
			return mock.TextReply("好")
		},
	})
	return h, plan
}

// enableKick 打开踢人开关。
//
// 参考实现默认 kick=False（settings.py:136，需要额外申请移除群成员接口权限），
// 我们的 [qq.admin] 默认值照抄了这一点，所以踢人用例必须显式打开 ——
// 否则工具根本没注册，模型调到的是「工具不存在」。
func enableKick(cfg *config.Config) { cfg.QQ.Admin.Kick = true }

// TestSetMuteEndToEnd 是禁言的端到端正向场景。
//
// 关键断言：
//   - 工具真的调了平台接口（Admin.Calls 恰好 1 条）
//   - 群与成员 OpenID 是从**库里那条入站消息**解析出来的，不是硬编码
//   - 秒数原样传递（200 秒在默认上下限 60..30天 之间，不被钳制）
//   - 工具结果写回了上下文，模型第二轮能看到
func TestSetMuteEndToEnd(t *testing.T) {
	h, plan := newAdminHarness(t, nil)

	plan.push(func(req *mock.RecordedRequest) *mock.Reply {
		return mock.ToolReply("set_mute",
			`{"msg_id":"`+extractMsgID(t, req)+`","duration":200,"reason":"刷屏"}`)
	})

	h.SendMessageIn("group-openid-1", "user-openid-1", "小明", "我刷屏了", true)
	waitAdminTurn(t, h, plan)

	calls := h.Admin.Calls()
	if len(calls) != 1 {
		t.Fatalf("群管理接口调用 %d 次，期望 1 次；这说明工具没真正调平台接口", len(calls))
	}
	call := calls[0]
	if call.Kind != "mute" {
		t.Fatalf("调用类型 = %q，期望 mute", call.Kind)
	}
	if call.GroupOpenID != "group-openid-1" {
		t.Errorf("群 OpenID = %q，期望 group-openid-1（应从 msg_id 反查库）", call.GroupOpenID)
	}
	if call.MemberOpenID != "user-openid-1" {
		t.Errorf("成员 OpenID = %q，期望 user-openid-1", call.MemberOpenID)
	}
	if call.Seconds != 200 {
		t.Errorf("时长 = %d，期望 200（在默认 60..2592000 之间，不该被钳制）", call.Seconds)
	}

	// 工具结果必须回到上下文 —— 否则模型以为自己没调成功，会反复重试。
	if !plannerSaw(t, h, "已禁言 小明，时长 200 秒") {
		t.Error("工具结果没有写回上下文：模型看不到禁言是否成功")
	}
}

// TestSetMuteClampsInEndToEnd 端到端守「5 秒被钳到 60 秒」。
//
// 单测已覆盖钳制算法，这里额外确认**真实配置路径**下下限确实是 60：
// 钳制值来自 qq.admin.min_mute_seconds，装配层若没接线就会走工具内默认，
// 这条断言盯的就是那次装配。
func TestSetMuteClampsInEndToEnd(t *testing.T) {
	h, plan := newAdminHarness(t, nil)

	plan.push(func(req *mock.RecordedRequest) *mock.Reply {
		return mock.ToolReply("set_mute", `{"msg_id":"`+extractMsgID(t, req)+`","duration":5}`)
	})

	h.SendMessageIn("group-openid-1", "user-openid-1", "小明", "我刷屏了", true)
	waitAdminTurn(t, h, plan)

	calls := h.Admin.Calls()
	if len(calls) != 1 {
		t.Fatalf("接口调用 %d 次，期望 1 次", len(calls))
	}
	if calls[0].Seconds != 60 {
		t.Errorf("时长 = %d，期望被钳到默认下限 60 秒", calls[0].Seconds)
	}
}

// TestSetMuteUnmuteEndToEnd 端到端守「duration=0 = 解除禁言」。
func TestSetMuteUnmuteEndToEnd(t *testing.T) {
	h, plan := newAdminHarness(t, nil)

	plan.push(func(req *mock.RecordedRequest) *mock.Reply {
		return mock.ToolReply("set_mute", `{"msg_id":"`+extractMsgID(t, req)+`","duration":0}`)
	})

	h.SendMessageIn("group-openid-1", "user-openid-1", "小明", "解禁我吧", true)
	waitAdminTurn(t, h, plan)

	calls := h.Admin.Calls()
	if len(calls) != 1 {
		t.Fatalf("接口调用 %d 次，期望 1 次", len(calls))
	}
	if calls[0].Seconds != 0 {
		t.Errorf("时长 = %d，期望 0（解除禁言，不该被钳到下限）", calls[0].Seconds)
	}

	if !plannerSaw(t, h, "已解除 小明 的禁言") {
		t.Error("解除禁言的工具结果没有写回上下文")
	}
}

// TestKickMemberEndToEnd 是踢人的端到端正向场景。
//
// 踢人默认关闭，所以必须 SetupConfig 打开 —— 这同时也守着
// 「开关真的接到了注册上」（关着的时候工具压根不在工具表里）。
func TestKickMemberEndToEnd(t *testing.T) {
	h, plan := newAdminHarness(t, enableKick)

	plan.push(func(req *mock.RecordedRequest) *mock.Reply {
		return mock.ToolReply("kick_member",
			`{"msg_id":"`+extractMsgID(t, req)+`","reason":"广告"}`)
	})

	h.SendMessageIn("group-openid-1", "user-openid-1", "小明", "买个茶叶吧", true)
	waitAdminTurn(t, h, plan)

	calls := h.Admin.Calls()
	if len(calls) != 1 {
		t.Fatalf("群管理接口调用 %d 次，期望 1 次", len(calls))
	}
	call := calls[0]
	if call.Kind != "kick" {
		t.Fatalf("调用类型 = %q，期望 kick", call.Kind)
	}
	if call.GroupOpenID != "group-openid-1" || call.MemberOpenID != "user-openid-1" {
		t.Errorf("调用 = %+v，期望群 group-openid-1 / 成员 user-openid-1", call)
	}

	if !plannerSaw(t, h, "已将 user-openid-1 移出群 group-openid-1") {
		t.Error("踢人的工具结果没有写回上下文")
	}
}

// TestKickMemberRefusesBotSelfEndToEnd 端到端守「不能踢机器人自己」。
//
// harness 用 bot-openid 作为机器人身份（与 app.go 的 filter.SetBotIDs 一致），
// 所以让「机器人自己」在群里发过言，再对它调 kick_member。
func TestKickMemberRefusesBotSelfEndToEnd(t *testing.T) {
	// 先播种一条「机器人自己」的消息进库（不经 Hub，避开自身消息过滤：
	// 过滤掉的是「不让它进 Planner」，但这条消息本身必须能从库里查到，
	// 因为 kick_member 的输入就是 msg_id）。
	const botMsgID = "msg-from-bot"
	seed := &domain.Message{
		ID:         botMsgID,
		Platform:   "qq",
		MessageID:  botMsgID,
		UserID:     "bot-openid",
		UserName:   "木木",
		GroupID:    "group-openid-1",
		IsGroup:    true,
		IsSelf:     true,
		PlainText:  "我自己说的话",
		Segments:   []domain.Segment{domain.Text("我自己说的话")},
		ReceivedAt: time.Now(),
		AccountID:  "bot-openid",
	}

	h, plan := newAdminHarness(t, enableKick)
	plan.push(func(*mock.RecordedRequest) *mock.Reply {
		return mock.ToolReply("kick_member", `{"msg_id":"`+botMsgID+`"}`)
	})

	if err := h.DB.Messages().Save(t.Context(), seed); err != nil {
		t.Fatalf("播种机器人自身消息失败: %v", err)
	}

	h.SendMessageIn("group-openid-1", "user-openid-1", "小明", "踢你自己试试", true)
	waitAdminTurn(t, h, plan)

	// 负向断言：只能在本轮**确实结束**之后做。先等完再读，
	// 否则「还没轮到」会被误当成「正确地拒绝了」。
	if calls := h.Admin.Calls(); len(calls) != 0 {
		t.Fatalf("应拒绝踢机器人自己，实际调了接口: %+v", calls)
	}
	if !plannerSaw(t, h, "不能通过踢人工具移除机器人自身") {
		t.Error("机器人自身的保护结果没有写回上下文")
	}
}

// TestRecallMessageEndToEnd 是撤回的端到端正向场景（群聊）。
//
// 用固定的 msg_id 投递，这样能断言「传给平台的消息 ID 就是用户那条」，
// 而不是「某个非空字符串」。
func TestRecallMessageEndToEnd(t *testing.T) {
	const wantMsgID = "msg-recall-target"

	h, plan := newAdminHarness(t, nil)
	plan.push(func(*mock.RecordedRequest) *mock.Reply {
		return mock.ToolReply("recall_message", `{"msg_id":"`+wantMsgID+`"}`)
	})

	h.DispatchMessage(&domain.Message{
		ID:         wantMsgID,
		Platform:   "qq",
		MessageID:  wantMsgID,
		UserID:     "user-openid-1",
		UserName:   "小明",
		GroupID:    "group-openid-1",
		GroupName:  "测试群",
		IsGroup:    true,
		IsAt:       true,
		Segments:   []domain.Segment{domain.At("bot-openid", "木木"), domain.Text("说错话了")},
		PlainText:  "说错话了",
		ReceivedAt: time.Now(),
	}, domain.ScopeGroup, "group-openid-1", "bot-openid")

	waitAdminTurn(t, h, plan)

	calls := h.Admin.Calls()
	if len(calls) != 1 {
		t.Fatalf("群管理接口调用 %d 次，期望 1 次", len(calls))
	}
	call := calls[0]
	if call.Kind != "recall" {
		t.Fatalf("调用类型 = %q，期望 recall", call.Kind)
	}
	if call.Scene != "group" {
		t.Errorf("scene = %q，期望 group", call.Scene)
	}
	if call.TargetOpenID != "group-openid-1" {
		t.Errorf("目标 OpenID = %q，期望 group-openid-1", call.TargetOpenID)
	}
	if call.MessageID != wantMsgID {
		t.Errorf("消息 ID = %q，期望 %q", call.MessageID, wantMsgID)
	}
}

// TestRecallPrivateSelfMessageEndToEnd 是「撤回单聊里机器人自己那句」的端到端场景。
//
// # 它守的是一个真实 bug
//
// 出站消息落库时 UserID 填的是机器人自己的 accountID（私聊也一样）。
// 所以如果不从 SessionID 反查对话对方，撤回路径会打到
// /v2/users/<机器人自己>/messages/... —— 而官方要的是对话对方的 OpenID。
//
// 单聊里唯一允许的撤回场景就是「撤自己说的」，这条路径错了等于私聊撤回全废。
//
// 这里走完整链路：真实的出站落库（recordOutbound）+ 真实的
// SessionRepo 反查，证明修复在装配层也生效，而不只是工具单测里生效。
//
// 分两段投递：第一段让机器人正常回一句并落库，第二段才撤它。
// 两段各自只有一个步骤，所以整条用例的接口调用次数确定是 1。
func TestRecallPrivateSelfMessageEndToEnd(t *testing.T) {
	const peerOpenID = "user-openid-1"

	h, plan := newAdminHarness(t, nil)

	// 第一段：正常回复一次，让出站消息落库。
	//
	// msg_id 必须取自请求里真实存在的消息：1.4.8 起 reply 对查不到的
	// msg_id 硬失败（参考 reply.py:559-572），硬编码一个假 ID 会让这一轮
	// 直接失败、不发出、不落库 —— 后面的断言就全都没法做了。
	plan.push(func(req *mock.RecordedRequest) *mock.Reply {
		return mock.ToolReply("reply", `{"msg_id":"`+extractMsgID(t, req)+`","chat_anlyze":"回应"}`)
	})

	h.SendPrivateMessage("你好")
	waitAdminTurn(t, h, plan)

	// 从库里捞出刚落的出站私聊消息 —— 它的 UserID 是机器人自己，
	// SessionID 指向与对话对方的会话。这正是要复现的真实数据形态。
	sessionID := domain.SessionKey{
		Platform:  "qq",
		AccountID: "bot-openid",
		Scope:     domain.ScopePrivate,
		TargetID:  peerOpenID,
	}.ID()
	recent, err := h.DB.Messages().Recent(t.Context(), sessionID, 10)
	if err != nil {
		t.Fatalf("查消息失败: %v", err)
	}
	selfMsgID := ""
	for _, m := range recent {
		if m.IsSelf {
			selfMsgID = m.MessageID
			break
		}
	}
	if selfMsgID == "" {
		t.Fatal("没有找到机器人自己的出站私聊消息：出站落库这条链路没通")
	}

	// 第二段：撤回上一段机器人自己发的那条。
	plan.push(func(*mock.RecordedRequest) *mock.Reply {
		return mock.ToolReply("recall_message", `{"msg_id":"`+selfMsgID+`"}`)
	})

	h.SendPrivateMessage("撤回你刚才那句")
	waitAdminTurn(t, h, plan)

	calls := h.Admin.Calls()
	if len(calls) != 1 {
		t.Fatalf("群管理接口调用 %d 次，期望 1 次", len(calls))
	}
	call := calls[0]
	if call.Kind != "recall" {
		t.Fatalf("调用类型 = %q，期望 recall", call.Kind)
	}
	if call.Scene != "private" {
		t.Errorf("scene = %q，期望 private", call.Scene)
	}
	// 关键断言：目标是对话对方，不是机器人自己（bot-openid）。
	if call.TargetOpenID == "bot-openid" {
		t.Fatal("撤回目标解析成了机器人自己：出站私聊消息的 UserID 不能直接当会话 OpenID")
	}
	if call.TargetOpenID != peerOpenID {
		t.Errorf("目标 OpenID = %q，期望对话对方 %q", call.TargetOpenID, peerOpenID)
	}
}

// TestAdminToolFailureReportedToModel 端到端守「平台失败被如实报告」。
//
// 这是三个工具共同的底线：接口失败时模型必须看到失败，
// 不能把「假装成功」写回上下文。否则机器人会在群里宣布
// 一件根本没发生的事。
func TestAdminToolFailureReportedToModel(t *testing.T) {
	h, plan := newAdminHarness(t, nil)
	h.Admin.Err = errFakeAdmin

	plan.push(func(req *mock.RecordedRequest) *mock.Reply {
		return mock.ToolReply("set_mute", `{"msg_id":"`+extractMsgID(t, req)+`","duration":60}`)
	})

	h.SendMessageIn("group-openid-1", "user-openid-1", "小明", "我刷屏了", true)
	waitAdminTurn(t, h, plan)

	if !plannerSaw(t, h, "接口不可用") {
		t.Error("平台失败没有写回上下文：模型会以为禁言成功了")
	}
	// 成功文案必须不出现。
	if plannerSaw(t, h, "已禁言") {
		t.Error("平台失败时上下文里出现了成功文案")
	}
}

// plannerSaw 报告 Planner 收到的上下文里是否出现过某段文字。
//
// 调用前必须已经 waitAdminTurn：否则读的是「到目前为止发过的请求」，
// 而后续请求可能还没发出，负向断言会假绿。
func plannerSaw(t *testing.T, h *mock.Harness, needle string) bool {
	t.Helper()
	for _, req := range h.PlannerRequests() {
		if strings.Contains(req.FullText(), needle) {
			return true
		}
	}
	return false
}
