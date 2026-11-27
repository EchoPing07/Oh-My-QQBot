package mock

// 群管理接口的记录替身。
//
// # 为什么需要它
//
// harness 不连真 QQ，但群管理工具的端到端测试必须能证明
// 「工具真的调了平台接口，而且请求字段是对的」。
// 只断言「工具没报错」是不够的 —— 一个什么都不做就返回成功的实现
// 同样不报错（AGENTS 第 49 条的教训：构建通过、测试通过都不构成证据，
// 必须找到真正的调用点）。

import (
	"context"
	"sync"
)

// AdminCall 是一次群管理接口调用记录。
//
// 字段刻意与 platform 侧参数一一对应，而不是存一个 map：
// 存 map 的话「字段名写错」在断言处也看不出来（两边都是字符串）。
type AdminCall struct {
	// Kind 是调用类型：mute / kick / recall。
	Kind string
	// GroupOpenID 是群 OpenID（kick / mute 必填；recall 群聊时填）。
	GroupOpenID string
	// MemberOpenID 是目标成员 OpenID（mute / kick）。
	MemberOpenID string
	// Seconds 是禁言秒数，0 表示解除禁言。
	Seconds int
	// Scene 是撤回时的会话类型：group / private。
	Scene string
	// TargetOpenID 是撤回时的会话目标 OpenID。
	TargetOpenID string
	// MessageID 是撤回的消息 ID。
	MessageID string
}

// RecordingAdmin 记录每一次群管理调用。
//
// 零值可直接使用。Err 注入后所有调用都返回它，
// 用于验证「平台失败被如实转成错误结果，而不是假装成功」。
type RecordingAdmin struct {
	mu    sync.Mutex
	calls []AdminCall
	// Err 非 nil 时所有调用返回它。
	Err error
}

// SetMemberMute 实现 tool.GroupAdminAPI。
func (r *RecordingAdmin) SetMemberMute(_ context.Context, groupOpenID, memberOpenID string, seconds int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, AdminCall{
		Kind:         "mute",
		GroupOpenID:  groupOpenID,
		MemberOpenID: memberOpenID,
		Seconds:      seconds,
	})
	return r.Err
}

// RemoveMember 实现 tool.GroupAdminAPI。
func (r *RecordingAdmin) RemoveMember(_ context.Context, groupOpenID, memberOpenID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, AdminCall{
		Kind:         "kick",
		GroupOpenID:  groupOpenID,
		MemberOpenID: memberOpenID,
	})
	return r.Err
}

// RecallMessage 实现 tool.GroupAdminAPI。
func (r *RecordingAdmin) RecallMessage(_ context.Context, scene, targetOpenID, messageID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, AdminCall{
		Kind:         "recall",
		Scene:        scene,
		TargetOpenID: targetOpenID,
		MessageID:    messageID,
	})
	return r.Err
}

// Calls 返回全部调用记录（副本）。
func (r *RecordingAdmin) Calls() []AdminCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]AdminCall(nil), r.calls...)
}

// Reset 清空记录与注入的错误。
func (r *RecordingAdmin) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = nil
	r.Err = nil
}
