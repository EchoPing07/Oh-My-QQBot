package tool

// 群管理工具（set_mute / kick_member / recall_message）的单元测试。
//
// 断言的落点全部在「工具真的调了接口 + 传了什么参数」：
// 只断言「没报错」的测试证明不了一件事发生了没有 ——
// 一个什么都不做直接返回成功的实现同样不报错。

import (
	"context"
	"strings"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// fakeAdminAPI 记录群管理接口调用。
type fakeAdminAPI struct {
	muteCalls   []fakeMuteCall
	kickCalls   []fakeKickCall
	recallCalls []fakeRecallCall

	muteErr   error
	kickErr   error
	recallErr error
}

type fakeMuteCall struct {
	group  string
	member string
	secs   int
}

type fakeKickCall struct {
	group  string
	member string
}

type fakeRecallCall struct {
	scene  string
	target string
	msgID  string
}

func (f *fakeAdminAPI) SetMemberMute(_ context.Context, group, member string, secs int) error {
	f.muteCalls = append(f.muteCalls, fakeMuteCall{group: group, member: member, secs: secs})
	return f.muteErr
}

func (f *fakeAdminAPI) RemoveMember(_ context.Context, group, member string) error {
	f.kickCalls = append(f.kickCalls, fakeKickCall{group: group, member: member})
	return f.kickErr
}

func (f *fakeAdminAPI) RecallMessage(_ context.Context, scene, target, msgID string) error {
	f.recallCalls = append(f.recallCalls, fakeRecallCall{scene: scene, target: target, msgID: msgID})
	return f.recallErr
}

// fakeLookup 按 messageID 返回预置消息。
type fakeLookup struct {
	msgs map[string]*domain.Message
	err  error
}

func (l *fakeLookup) ByMessageID(_ context.Context, messageID string) (*domain.Message, error) {
	if l.err != nil {
		return nil, l.err
	}
	return l.msgs[messageID], nil
}

// newAdminToolFixture 构造一套「群聊里小明发了一条消息」的环境。
func newAdminToolFixture() (*fakeAdminAPI, *fakeLookup, AdminOptions) {
	api := &fakeAdminAPI{}
	lookup := &fakeLookup{msgs: map[string]*domain.Message{
		"msg-group-1": {
			MessageID: "msg-group-1",
			UserID:    "U_OPENID",
			UserName:  "小明",
			IsGroup:   true,
			GroupID:   "G_OPENID",
		},
	}}
	opts := AdminOptions{
		API:    api,
		Lookup: lookup,
		BotIDs: func() []string { return []string{"BOT_OPENID"} },
	}
	return api, lookup, opts
}

// TestSetMuteToolSendsRequest 是禁言的核心正向断言：
// 参数从 msg_id 解析出群与成员，并以秒数打到平台接口。
func TestSetMuteToolSendsRequest(t *testing.T) {
	api, lookup, opts := newAdminToolFixture()
	lookup.msgs["msg-group-1"] = &domain.Message{
		MessageID: "msg-group-1",
		UserID:    "U_OPENID",
		UserName:  "小明",
		IsGroup:   true,
		GroupID:   "G_OPENID",
	}

	res, err := NewSetMuteTool(opts).Execute(context.Background(),
		invJSON("set_mute", `{"msg_id":"msg-group-1","duration":600,"reason":"刷屏"}`), newFakeRuntime())
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if res.IsError {
		t.Fatalf("不应是错误结果: %+v", res)
	}

	if len(api.muteCalls) != 1 {
		t.Fatalf("接口调用 %d 次，期望 1 次", len(api.muteCalls))
	}
	call := api.muteCalls[0]
	if call.group != "G_OPENID" {
		t.Errorf("群 OpenID = %q，期望 G_OPENID（应从 msg_id 的消息解析）", call.group)
	}
	if call.member != "U_OPENID" {
		t.Errorf("成员 OpenID = %q，期望 U_OPENID", call.member)
	}
	if call.secs != 600 {
		t.Errorf("时长 = %d，期望 600", call.secs)
	}
	if !strings.Contains(res.Content, "已禁言 小明，时长 600 秒") {
		t.Errorf("结果内容 = %q，期望按参考实现文案回执", res.Content)
	}
}

// TestSetMuteToolZeroMeansUnmute 守「duration=0 = 解除禁言」这条语义。
//
// 这是 set_mute 最容易抄错的一条：0 必须是**解除**，不能被当成
// 「没有时长」而去钳到 min_duration=60。
func TestSetMuteToolZeroMeansUnmute(t *testing.T) {
	api, _, opts := newAdminToolFixture()

	res, err := NewSetMuteTool(opts).Execute(context.Background(),
		invJSON("set_mute", `{"msg_id":"msg-group-1","duration":0}`), newFakeRuntime())
	if err != nil || res.IsError {
		t.Fatalf("不应失败: %v / %+v", err, res)
	}
	if len(api.muteCalls) != 1 || api.muteCalls[0].secs != 0 {
		t.Fatalf("调用 = %+v，期望以 0 秒调用（解除禁言）", api.muteCalls)
	}
	if !strings.Contains(res.Content, "已解除 小明 的禁言") {
		t.Errorf("结果内容 = %q，期望是解除禁言的文案", res.Content)
	}
}

// TestSetMuteToolClampsDuration 守时长上下限钳制。
//
// 参考实现 plugin.py:1699-1700 的顺序：
//
//	duration = max(min_duration, min(duration, max_duration))
func TestSetMuteToolClampsDuration(t *testing.T) {
	cases := []struct {
		name     string
		args     string
		opts     func(*AdminOptions)
		wantSecs int
	}{
		{"低于下限钳到 60", `{"msg_id":"msg-group-1","duration":5}`, nil, 60},
		{"高于默认上限钳到 30 天", `{"msg_id":"msg-group-1","duration":99999999}`,
			func(o *AdminOptions) { o.MaxDuration = defaultMuteMaxDuration }, defaultMuteMaxDuration},
		{"自定义上限", `{"msg_id":"msg-group-1","duration":900}`, func(o *AdminOptions) { o.MaxDuration = 300 }, 300},
		{"自定义下限", `{"msg_id":"msg-group-1","duration":10}`, func(o *AdminOptions) { o.MinDuration = 120 }, 120},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api, _, opts := newAdminToolFixture()
			if tc.opts != nil {
				tc.opts(&opts)
			}
			res, err := NewSetMuteTool(opts).Execute(context.Background(),
				invJSON("set_mute", tc.args), newFakeRuntime())
			if err != nil || res.IsError {
				t.Fatalf("不应失败: %v / %+v", err, res)
			}
			if len(api.muteCalls) != 1 {
				t.Fatalf("接口调用 %d 次", len(api.muteCalls))
			}
			if got := api.muteCalls[0].secs; got != tc.wantSecs {
				t.Errorf("时长 = %d，期望 %d", got, tc.wantSecs)
			}
		})
	}
}

// TestSetMuteToolAcceptsStringDuration 守「模型把整数写成字符串」这条。
//
// 参考实现 plugin.py:1549 是 int(str(duration).strip()) —— 它容忍字符串。
// 我们如果只用 int 接，模型写成 "60" 时整次调用失败，
// 而表现是「机器人说了要禁言却什么都没做」。
func TestSetMuteToolAcceptsStringDuration(t *testing.T) {
	api, _, opts := newAdminToolFixture()

	res, err := NewSetMuteTool(opts).Execute(context.Background(),
		invJSON("set_mute", `{"msg_id":"msg-group-1","duration":"600"}`), newFakeRuntime())
	if err != nil || res.IsError {
		t.Fatalf("字符串时长应被接受: %v / %+v", err, res)
	}
	if len(api.muteCalls) != 1 || api.muteCalls[0].secs != 600 {
		t.Fatalf("调用 = %+v，期望 600 秒", api.muteCalls)
	}
}

// TestSetMuteToolValidation 覆盖参数与前置条件校验。
//
// 每一条都必须：返回错误结果、且**不调用接口**。
func TestSetMuteToolValidation(t *testing.T) {
	cases := []struct {
		name         string
		args         string
		setup        func(*AdminOptions, *fakeLookup)
		wantContains string
	}{
		{"缺 msg_id", `{"duration":60}`, nil, "缺少目标消息 ID"},
		{"负数时长", `{"msg_id":"msg-group-1","duration":-1}`, nil, "禁言时长不能为负数"},
		{"非法时长", `{"msg_id":"msg-group-1","duration":"abc"}`, nil, "必须为非负整数"},
		{"小数时长", `{"msg_id":"msg-group-1","duration":60.5}`, nil, "必须为非负整数"},
		{"布尔时长", `{"msg_id":"msg-group-1","duration":true}`, nil, "必须为非负整数"},
		{"参数非法 JSON", `{`, nil, "参数解析失败"},
		{"消息不存在", `{"msg_id":"nope","duration":60}`, nil, "未找到消息 nope"},
		{"私聊消息", `{"msg_id":"msg-group-1","duration":60}`, func(_ *AdminOptions, l *fakeLookup) {
			l.msgs["msg-group-1"] = &domain.Message{MessageID: "msg-group-1", UserID: "U1", IsGroup: false}
		}, "禁言仅支持群聊"},
		{"群不在白名单", `{"msg_id":"msg-group-1","duration":60}`, func(o *AdminOptions, _ *fakeLookup) {
			o.AllowedGroups = []string{"OTHER_GROUP"}
		}, "不在禁言白名单内"},
		{"成员在保护名单", `{"msg_id":"msg-group-1","duration":60}`, func(o *AdminOptions, _ *fakeLookup) {
			o.ProtectedUsers = []string{"U_OPENID"}
		}, "在禁言保护名单中"},
		{"纯数字 OpenID", `{"msg_id":"msg-group-1","duration":60}`, func(_ *AdminOptions, l *fakeLookup) {
			l.msgs["msg-group-1"] = &domain.Message{MessageID: "msg-group-1", UserID: "12345", IsGroup: true, GroupID: "G1"}
		}, "无法解析"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api, lookup, opts := newAdminToolFixture()
			if tc.setup != nil {
				tc.setup(&opts, lookup)
			}
			res, err := NewSetMuteTool(opts).Execute(context.Background(),
				invJSON("set_mute", tc.args), newFakeRuntime())
			if err != nil {
				t.Fatalf("不应返回 error: %v", err)
			}
			if !res.IsError {
				t.Fatalf("应是错误结果: %+v", res)
			}
			if !strings.Contains(res.Content, tc.wantContains) {
				t.Errorf("错误内容 = %q，期望包含 %q", res.Content, tc.wantContains)
			}
			if len(api.muteCalls) != 0 {
				t.Errorf("校验失败时不该调用接口，实际 %d 次", len(api.muteCalls))
			}
		})
	}
}

// TestSetMuteToolUnprotectedCanUnmute 守「保护名单只在禁言时生效」。
//
// 参考实现 plugin.py:1710 的判定带 `duration > 0` 前置条件：
// 名单内的人不能被禁言，但**可以被解除禁言** ——
// 否则误禁之后就再也解不开了。
func TestSetMuteToolUnprotectedCanUnmute(t *testing.T) {
	api, _, opts := newAdminToolFixture()
	opts.ProtectedUsers = []string{"U_OPENID"}

	res, err := NewSetMuteTool(opts).Execute(context.Background(),
		invJSON("set_mute", `{"msg_id":"msg-group-1","duration":0}`), newFakeRuntime())
	if err != nil || res.IsError {
		t.Fatalf("保护名单内的用户应可被解除禁言: %v / %+v", err, res)
	}
	if len(api.muteCalls) != 1 || api.muteCalls[0].secs != 0 {
		t.Fatalf("调用 = %+v，期望以 0 秒调用", api.muteCalls)
	}
}

// TestSetMuteToolAPIError 守平台失败被如实转成错误结果。
func TestSetMuteToolAPIError(t *testing.T) {
	api, _, opts := newAdminToolFixture()
	api.muteErr = errFake

	res, err := NewSetMuteTool(opts).Execute(context.Background(),
		invJSON("set_mute", `{"msg_id":"msg-group-1","duration":60}`), newFakeRuntime())
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Content, "假错误") {
		t.Errorf("结果 = %+v，期望带上平台错误", res)
	}
}

// TestAdminToolsNotWired 守「依赖没接线时明确报错，不假装成功」。
func TestAdminToolsNotWired(t *testing.T) {
	tools := func() []Tool {
		opts := AdminOptions{} // API / Lookup 都是 nil
		return []Tool{
			NewSetMuteTool(opts),
			NewKickMemberTool(opts),
			NewRecallMessageTool(opts),
		}
	}
	for _, tl := range tools() {
		t.Run(tl.Name(), func(t *testing.T) {
			res, err := tl.Execute(context.Background(), invJSON(tl.Name(), `{"msg_id":"m","duration":60}`), newFakeRuntime())
			if err != nil {
				t.Fatalf("不应返回 error: %v", err)
			}
			if !res.IsError || !strings.Contains(res.Content, "未接线") {
				t.Errorf("结果 = %+v，期望明确的未接线错误", res)
			}
		})
	}
}

// TestKickMemberToolSendsRequest 是踢人的核心正向断言。
func TestKickMemberToolSendsRequest(t *testing.T) {
	api, _, opts := newAdminToolFixture()

	res, err := NewKickMemberTool(opts).Execute(context.Background(),
		invJSON("kick_member", `{"msg_id":"msg-group-1","reason":"广告"}`), newFakeRuntime())
	if err != nil || res.IsError {
		t.Fatalf("不应失败: %v / %+v", err, res)
	}

	if len(api.kickCalls) != 1 {
		t.Fatalf("接口调用 %d 次，期望 1 次", len(api.kickCalls))
	}
	call := api.kickCalls[0]
	if call.group != "G_OPENID" || call.member != "U_OPENID" {
		t.Errorf("调用 = %+v，期望群 G_OPENID / 成员 U_OPENID", call)
	}
	if !strings.Contains(res.Content, "已将 U_OPENID 移出群 G_OPENID") {
		t.Errorf("结果内容 = %q，期望参考实现文案", res.Content)
	}
}

// TestKickMemberToolGuards 覆盖踢人的各条拒绝分支。
func TestKickMemberToolGuards(t *testing.T) {
	cases := []struct {
		name         string
		args         string
		setup        func(*AdminOptions, *fakeLookup)
		wantContains string
	}{
		{"缺 msg_id", `{}`, nil, "缺少目标消息 ID"},
		{"消息不存在", `{"msg_id":"nope"}`, nil, "未找到消息 nope"},
		{"私聊消息", `{"msg_id":"msg-group-1"}`, func(_ *AdminOptions, l *fakeLookup) {
			l.msgs["msg-group-1"] = &domain.Message{MessageID: "msg-group-1", UserID: "U1", IsGroup: false}
		}, "踢人仅支持群聊"},
		{"群不在白名单", `{"msg_id":"msg-group-1"}`, func(o *AdminOptions, _ *fakeLookup) {
			o.AllowedGroups = []string{"OTHER"}
		}, "不在踢人白名单内"},
		{"成员在保护名单", `{"msg_id":"msg-group-1"}`, func(o *AdminOptions, _ *fakeLookup) {
			o.ProtectedUsers = []string{"U_OPENID"}
		}, "在踢人保护名单中"},
		{"不能踢机器人自己", `{"msg_id":"msg-group-1"}`, func(_ *AdminOptions, l *fakeLookup) {
			l.msgs["msg-group-1"] = &domain.Message{MessageID: "msg-group-1", UserID: "BOT_OPENID", IsGroup: true, GroupID: "G1"}
		}, "不能通过踢人工具移除机器人自身"},
		{"纯数字 OpenID", `{"msg_id":"msg-group-1"}`, func(_ *AdminOptions, l *fakeLookup) {
			l.msgs["msg-group-1"] = &domain.Message{MessageID: "msg-group-1", UserID: "12345", IsGroup: true, GroupID: "G1"}
		}, "无法解析目标群或成员的官方 OpenID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api, lookup, opts := newAdminToolFixture()
			if tc.setup != nil {
				tc.setup(&opts, lookup)
			}
			res, err := NewKickMemberTool(opts).Execute(context.Background(),
				invJSON("kick_member", tc.args), newFakeRuntime())
			if err != nil {
				t.Fatalf("不应返回 error: %v", err)
			}
			if !res.IsError {
				t.Fatalf("应是错误结果: %+v", res)
			}
			if !strings.Contains(res.Content, tc.wantContains) {
				t.Errorf("错误内容 = %q，期望包含 %q", res.Content, tc.wantContains)
			}
			if len(api.kickCalls) != 0 {
				t.Errorf("校验失败时不该调用接口，实际 %d 次", len(api.kickCalls))
			}
		})
	}
}

// TestKickMemberToolBotSelfGuard 单独强调「保护机器人自己」这条：
// 网关 READY 之后才拿到自己的 openid，所以 BotIDs 必须是取值函数，
// 装配时是空切片也不能让保护失效。
func TestKickMemberToolBotSelfGuard(t *testing.T) {
	api, lookup, opts := newAdminToolFixture()
	lookup.msgs["msg-group-1"] = &domain.Message{
		MessageID: "msg-group-1", UserID: "LATE_BOT_ID", IsGroup: true, GroupID: "G1",
	}
	// 装配时还不知道自己的 ID，运行期才拿到。
	opts.BotIDs = func() []string { return []string{"LATE_BOT_ID"} }

	res, err := NewKickMemberTool(opts).Execute(context.Background(),
		invJSON("kick_member", `{"msg_id":"msg-group-1"}`), newFakeRuntime())
	if err != nil || !res.IsError {
		t.Fatalf("应拒绝踢自己: %v / %+v", err, res)
	}
	if len(api.kickCalls) != 0 {
		t.Error("拒绝时不该调用接口")
	}
}

// TestKickMemberToolAPIError 守平台失败被如实转成错误结果。
func TestKickMemberToolAPIError(t *testing.T) {
	api, _, opts := newAdminToolFixture()
	api.kickErr = errFake

	res, _ := NewKickMemberTool(opts).Execute(context.Background(),
		invJSON("kick_member", `{"msg_id":"msg-group-1"}`), newFakeRuntime())
	if !res.IsError || !strings.Contains(res.Content, "假错误") {
		t.Errorf("结果 = %+v，期望带上平台错误", res)
	}
}

// TestRecallMessageToolGroupAndPrivate 是撤回的核心正向断言。
//
// 会话目标必须从**消息本身**解析：调用方只给 msg_id。
func TestRecallMessageToolGroupAndPrivate(t *testing.T) {
	t.Run("群聊", func(t *testing.T) {
		api, _, opts := newAdminToolFixture()

		res, err := NewRecallMessageTool(opts).Execute(context.Background(),
			invJSON("recall_message", `{"msg_id":"msg-group-1"}`), newFakeRuntime())
		if err != nil || res.IsError {
			t.Fatalf("不应失败: %v / %+v", err, res)
		}
		if len(api.recallCalls) != 1 {
			t.Fatalf("接口调用 %d 次", len(api.recallCalls))
		}
		call := api.recallCalls[0]
		if call.scene != domain.ScopeGroup {
			t.Errorf("scene = %q，期望 group", call.scene)
		}
		if call.target != "G_OPENID" {
			t.Errorf("target = %q，期望 G_OPENID", call.target)
		}
		if call.msgID != "msg-group-1" {
			t.Errorf("msgID = %q", call.msgID)
		}
		if !strings.Contains(res.Content, "已撤回消息 msg-group-1") {
			t.Errorf("结果内容 = %q", res.Content)
		}
	})

	t.Run("单聊", func(t *testing.T) {
		api, lookup, opts := newAdminToolFixture()
		lookup.msgs["msg-private-1"] = &domain.Message{
			MessageID: "msg-private-1", UserID: "U_OPENID", IsGroup: false,
		}

		res, err := NewRecallMessageTool(opts).Execute(context.Background(),
			invJSON("recall_message", `{"msg_id":"msg-private-1"}`), newFakeRuntime())
		if err != nil || res.IsError {
			t.Fatalf("不应失败: %v / %+v", err, res)
		}
		call := api.recallCalls[0]
		if call.scene != domain.ScopePrivate {
			t.Errorf("scene = %q，期望 private", call.scene)
		}
		if call.target != "U_OPENID" {
			t.Errorf("target = %q，期望发送者 OpenID", call.target)
		}
	})
}

// TestRecallMessageToolGuards 覆盖撤回的拒绝分支。
func TestRecallMessageToolGuards(t *testing.T) {
	cases := []struct {
		name         string
		args         string
		setup        func(*AdminOptions, *fakeLookup)
		wantContains string
	}{
		{"缺 msg_id", `{}`, nil, "缺少目标消息 ID"},
		{"消息不存在", `{"msg_id":"nope"}`, nil, "未找到消息 nope"},
		{"群不在白名单", `{"msg_id":"msg-group-1"}`, func(o *AdminOptions, _ *fakeLookup) {
			o.AllowedGroups = []string{"OTHER"}
		}, "不在撤回白名单内"},
		{"纯数字 OpenID", `{"msg_id":"msg-group-1"}`, func(_ *AdminOptions, l *fakeLookup) {
			l.msgs["msg-group-1"] = &domain.Message{MessageID: "msg-group-1", IsGroup: true, GroupID: "12345"}
		}, "无法解析消息 msg-group-1 所在会话的 OpenID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api, lookup, opts := newAdminToolFixture()
			if tc.setup != nil {
				tc.setup(&opts, lookup)
			}
			res, err := NewRecallMessageTool(opts).Execute(context.Background(),
				invJSON("recall_message", tc.args), newFakeRuntime())
			if err != nil {
				t.Fatalf("不应返回 error: %v", err)
			}
			if !res.IsError {
				t.Fatalf("应是错误结果: %+v", res)
			}
			if !strings.Contains(res.Content, tc.wantContains) {
				t.Errorf("错误内容 = %q，期望包含 %q", res.Content, tc.wantContains)
			}
			if len(api.recallCalls) != 0 {
				t.Errorf("校验失败时不该调用接口，实际 %d 次", len(api.recallCalls))
			}
		})
	}
}

// TestRecallMessageWhitelistDoesNotBlockPrivate 守「白名单只约束群聊」。
//
// 参考实现 settings.py:128 明写「单聊不受此限制」。把单聊也拦下来
// 会让私聊里永远撤不回自己发的消息。
func TestRecallMessageWhitelistDoesNotBlockPrivate(t *testing.T) {
	api, lookup, opts := newAdminToolFixture()
	opts.AllowedGroups = []string{"SOME_GROUP"}
	lookup.msgs["msg-private-1"] = &domain.Message{
		MessageID: "msg-private-1", UserID: "U_OPENID", IsGroup: false,
	}

	res, err := NewRecallMessageTool(opts).Execute(context.Background(),
		invJSON("recall_message", `{"msg_id":"msg-private-1"}`), newFakeRuntime())
	if err != nil || res.IsError {
		t.Fatalf("单聊不该受群白名单限制: %v / %+v", err, res)
	}
	if len(api.recallCalls) != 1 {
		t.Fatalf("接口调用 %d 次，期望 1 次", len(api.recallCalls))
	}
}

// TestRecallMessageToolAPIError 守平台失败被如实转成错误结果。
//
// 特别针对「没有权限」这条：它是撤回最常见的失败，
// 文案必须让模型看懂「不是参数写错了」。
func TestRecallMessageToolAPIError(t *testing.T) {
	api, _, opts := newAdminToolFixture()
	api.recallErr = errFake

	res, _ := NewRecallMessageTool(opts).Execute(context.Background(),
		invJSON("recall_message", `{"msg_id":"msg-group-1"}`), newFakeRuntime())
	if !res.IsError || !strings.Contains(res.Content, "假错误") {
		t.Errorf("结果 = %+v，期望带上平台错误", res)
	}
}

// fakeSessionLookup 返回预置会话。
type fakeSessionLookup struct {
	sessions map[string]*domain.Session
	err      error
}

func (l *fakeSessionLookup) Get(_ context.Context, id string) (*domain.Session, error) {
	if l.err != nil {
		return nil, l.err
	}
	return l.sessions[id], nil
}

// TestRecallMessagePrivateSelfUsesPeerOpenID 是一条真实 bug 的回归。
//
// # 它守的是什么
//
// 出站消息入库时（agent/outbound.go）UserID 填的是**机器人自己的 accountID**，
// 私聊也不例外。所以「撤回单聊里机器人自己说的那句」如果直接用 msg.UserID，
// 路径会变成 /v2/users/<机器人自己>/messages/...，而官方要求的是
// **对话对方**的 OpenID。
//
// 后果很具体：单聊里唯一允许的撤回场景就是「撤自己说的」，
// 这条路径错了等于私聊撤回全废 —— 而且不报错，只会 404 或撤错人。
//
// 修法是从消息的 SessionID 反查会话的 TargetID（就是对话对方 OpenID）。
func TestRecallMessagePrivateSelfUsesPeerOpenID(t *testing.T) {
	api, lookup, opts := newAdminToolFixture()
	opts.Sessions = &fakeSessionLookup{sessions: map[string]*domain.Session{
		"sess-1": {ID: "sess-1", Scope: domain.ScopePrivate, TargetID: "PEER_OPENID"},
	}}
	lookup.msgs["msg-self"] = &domain.Message{
		MessageID: "msg-self",
		SessionID: "sess-1",
		// 关键：自发言的 UserID 是机器人自己。
		UserID:  "BOT_OPENID",
		IsSelf:  true,
		IsGroup: false,
	}

	res, err := NewRecallMessageTool(opts).Execute(context.Background(),
		invJSON("recall_message", `{"msg_id":"msg-self"}`), newFakeRuntime())
	if err != nil || res.IsError {
		t.Fatalf("不应失败: %v / %+v", err, res)
	}
	if len(api.recallCalls) != 1 {
		t.Fatalf("接口调用 %d 次", len(api.recallCalls))
	}
	call := api.recallCalls[0]
	if call.target != "PEER_OPENID" {
		t.Errorf("target = %q，期望对话对方 PEER_OPENID（不能是机器人自己 %q）",
			call.target, "BOT_OPENID")
	}
	if call.scene != domain.ScopePrivate {
		t.Errorf("scene = %q，期望 private", call.scene)
	}
}

// TestRecallMessagePrivateSelfWithoutSession 守反查失败时明确报错。
//
// 宁可报「无法解析」也不能拿机器人自己的 ID 去撤 ——
// 那会打到错误的会话上，而且看起来像成功。
func TestRecallMessagePrivateSelfWithoutSession(t *testing.T) {
	api, lookup, opts := newAdminToolFixture()
	// 不给 Sessions：退化为「无法解析」。
	lookup.msgs["msg-self"] = &domain.Message{
		MessageID: "msg-self",
		SessionID: "sess-1",
		UserID:    "BOT_OPENID",
		IsSelf:    true,
		IsGroup:   false,
	}

	res, err := NewRecallMessageTool(opts).Execute(context.Background(),
		invJSON("recall_message", `{"msg_id":"msg-self"}`), newFakeRuntime())
	if err != nil {
		t.Fatalf("不应返回 error: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Content, "无法解析") {
		t.Errorf("结果 = %+v，期望明确的「无法解析」错误", res)
	}
	if len(api.recallCalls) != 0 {
		t.Errorf("解析失败时不该调用接口，实际 %d 次", len(api.recallCalls))
	}
}

// TestAdminToolSchemas 逐字核对三个工具的名字 / schema。
//
// 这条是为了防「改文案时顺手把参数删了」和「required 漏写」：
// schema 是模型唯一的合同，它错了模型就永远填不对参数。
func TestAdminToolSchemas(t *testing.T) {
	opts := AdminOptions{}
	tools := []Tool{
		NewSetMuteTool(opts),
		NewKickMemberTool(opts),
		NewRecallMessageTool(opts),
	}

	wantNames := []string{"set_mute", "kick_member", "recall_message"}
	wantRequired := map[string][]string{
		"set_mute":       {"msg_id", "duration"},
		"kick_member":    {"msg_id"},
		"recall_message": {"msg_id"},
	}

	for i, tl := range tools {
		if tl.Name() != wantNames[i] {
			t.Errorf("工具名 = %q，期望 %q", tl.Name(), wantNames[i])
		}
		if strings.TrimSpace(tl.Description()) == "" {
			t.Errorf("工具 %q 的描述不能为空", tl.Name())
		}

		schema := tl.Schema()
		if schema["type"] != "object" {
			t.Errorf("工具 %q schema type = %v，期望 object", tl.Name(), schema["type"])
		}
		required, ok := schema["required"].([]string)
		if !ok {
			t.Fatalf("工具 %q schema required 类型 = %T", tl.Name(), schema["required"])
		}
		if len(required) != len(wantRequired[tl.Name()]) {
			t.Fatalf("工具 %q required = %v，期望 %v", tl.Name(), required, wantRequired[tl.Name()])
		}
		for j, want := range wantRequired[tl.Name()] {
			if required[j] != want {
				t.Errorf("工具 %q required[%d] = %q，期望 %q", tl.Name(), j, required[j], want)
			}
		}

		props, ok := schema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("工具 %q properties 类型 = %T", tl.Name(), schema["properties"])
		}
		for _, name := range required {
			if _, ok := props[name]; !ok {
				t.Errorf("工具 %q 的 required 里有 %q，但 properties 里没有", tl.Name(), name)
			}
		}
	}

	// set_mute 的 reason 是可选参数，不能进 required。
	muteProps := NewSetMuteTool(opts).Schema()["properties"].(map[string]any)
	if _, ok := muteProps["reason"]; !ok {
		t.Error("set_mute 应带可选参数 reason")
	}
	// duration 的描述必须写明 0 的含义。
	durDesc, _ := muteProps["duration"].(map[string]any)["description"].(string)
	if !strings.Contains(durDesc, "0 解除禁言") {
		t.Errorf("duration 描述 = %q，期望写明 0 表示解除禁言", durDesc)
	}
}

// TestParseMuteDuration 表驱动覆盖时长解析。
func TestParseMuteDuration(t *testing.T) {
	cases := []struct {
		name    string
		raw     any
		want    int
		wantErr bool
	}{
		{"整数", float64(60), 60, false},
		{"零", float64(0), 0, false},
		{"字符串", "600", 600, false},
		{"带空白字符串", "  60  ", 60, false},
		{"nil", nil, 0, true},
		{"布尔", true, 0, true},
		{"小数", 60.5, 0, true},
		{"非数字字符串", "abc", 0, true},
		{"负数", float64(-1), 0, true},
		{"负数字符串", "-1", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseMuteDuration(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("期望报错，实际得到 %d", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("不应报错: %v", err)
			}
			if got != tc.want {
				t.Errorf("= %d，期望 %d", got, tc.want)
			}
		})
	}
}
