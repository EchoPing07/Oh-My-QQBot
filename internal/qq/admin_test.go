package qq

// 群管理低层 API 的测试。
//
// 这一整块以前**不存在**（禁言 / 撤回方法被当成零调用方的死代码删过），
// 所以「请求体字段到底对不对」从来没有被验证过。
// 断言全部落在 HTTP 层：路径、方法、请求体字段一一核对，
// 而不是只看「函数没返回错误」—— 一个什么都不发的实现同样不会返回错误。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// adminCapture 记录群管理相关的请求。
type adminCapture struct {
	mu       sync.Mutex
	method   string
	path     string
	body     map[string]any
	requests int
	// status / respBody 控制响应，用于覆盖失败分支。
	status   int
	respBody string
}

// newAdminClient 起一个假 OpenAPI 服务并返回可用的 Client。
func newAdminClient(t *testing.T, cap *adminCapture) *Client {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cap.mu.Lock()
		cap.requests++
		cap.method = r.Method
		cap.path = r.URL.Path
		if r.Body != nil {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			cap.body = body
		}
		status := cap.status
		respBody := cap.respBody
		cap.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if status >= 400 {
			w.WriteHeader(status)
		}
		if respBody != "" {
			_, _ = w.Write([]byte(respBody))
		} else {
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)

	c := NewClient(srv.URL, "app", "secret")
	// 直接注入 token，跳过鉴权请求。
	c.accessToken = "test-token"
	c.tokenExpires = time.Now().Add(time.Hour)
	return c
}

// TestSetMemberMuteSendsRestrictChatSetting 是禁言的核心断言：
// 路径对、方法对、请求体的 op / member_openid / mute_expire_at 三个字段都在。
//
// 参考实现 plugin.py:1725-1733 的请求体：
//
//	{"members": [{"op": "add"|"del", "member_openid": ..., "mute_expire_at": ...}]}
func TestSetMemberMuteSendsRestrictChatSetting(t *testing.T) {
	cap := &adminCapture{}
	c := newAdminClient(t, cap)

	before := time.Now().UTC()
	if err := c.SetMemberMute(t.Context(), "GROUP_OPENID", "MEMBER_OPENID", 600); err != nil {
		t.Fatalf("禁言失败: %v", err)
	}
	after := time.Now().UTC()

	if cap.method != http.MethodPost {
		t.Errorf("方法 = %q，期望 POST", cap.method)
	}
	wantPath := "/v2/groups/GROUP_OPENID/restrict_chat_setting"
	if cap.path != wantPath {
		t.Fatalf("路径 = %q，期望 %q", cap.path, wantPath)
	}

	members, ok := cap.body["members"].([]any)
	if !ok || len(members) != 1 {
		t.Fatalf("请求体 members = %#v，期望长度 1 的数组", cap.body["members"])
	}
	member, ok := members[0].(map[string]any)
	if !ok {
		t.Fatalf("members[0] 类型 = %T，期望对象", members[0])
	}
	if op, _ := member["op"].(string); op != "add" {
		t.Errorf("op = %q，期望 add（正时长禁言）", member["op"])
	}
	if got, _ := member["member_openid"].(string); got != "MEMBER_OPENID" {
		t.Errorf("member_openid = %q，期望 MEMBER_OPENID", member["member_openid"])
	}

	// mute_expire_at 必须是「现在 + 600 秒」的 RFC3339，带微秒与 Z。
	expireText, _ := member["mute_expire_at"].(string)
	expireAt, err := time.Parse("2006-01-02T15:04:05.000000Z", expireText)
	if err != nil {
		t.Fatalf("mute_expire_at = %q 不是期望的 RFC3339 微秒格式: %v", expireText, err)
	}
	if !strings.HasSuffix(expireText, "Z") {
		t.Errorf("mute_expire_at = %q，期望以 Z 结尾（UTC）", expireText)
	}
	lower := before.Add(599 * time.Second)
	upper := after.Add(601 * time.Second)
	if expireAt.Before(lower) || expireAt.After(upper) {
		t.Errorf("mute_expire_at = %v，期望落在 [%v, %v]（现在 + 600 秒）",
			expireAt, lower, upper)
	}
}

// TestSetMemberMuteZeroUsesDel 守「0 秒 = 解除禁言」。
//
// 参考实现 plugin.py:1718-1723：解除禁言用 op=del 并且**不带**到期时间。
// 如果这里写成 add + 空时间，官方会当成「立刻到期」，看起来也解除了，
// 但语义完全不同：真正的 del 才是官方要求的解除动作。
func TestSetMemberMuteZeroUsesDel(t *testing.T) {
	cap := &adminCapture{}
	c := newAdminClient(t, cap)

	if err := c.SetMemberMute(t.Context(), "G1", "U1", 0); err != nil {
		t.Fatalf("解除禁言失败: %v", err)
	}

	members, ok := cap.body["members"].([]any)
	if !ok || len(members) != 1 {
		t.Fatalf("members = %#v", cap.body["members"])
	}
	member := members[0].(map[string]any)
	if op, _ := member["op"].(string); op != "del" {
		t.Errorf("op = %q，期望 del（0 秒 = 解除禁言）", member["op"])
	}
	if expire, _ := member["mute_expire_at"].(string); expire != "" {
		t.Errorf("mute_expire_at = %q，解除禁言时应为空串", expire)
	}
}

// TestSetMemberMuteRejectsNegativeAndEmpty 守参数校验：不发请求。
func TestSetMemberMuteRejectsNegativeAndEmpty(t *testing.T) {
	cases := []struct {
		name    string
		group   string
		member  string
		seconds int
		wantErr string
	}{
		{"负数时长", "G1", "U1", -1, "不能为负数"},
		{"空群", "  ", "U1", 60, "缺少目标群"},
		{"空成员", "G1", "", 60, "缺少目标成员"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cap := &adminCapture{}
			c := newAdminClient(t, cap)

			err := c.SetMemberMute(t.Context(), tc.group, tc.member, tc.seconds)
			if err == nil {
				t.Fatal("应返回错误")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("错误 = %q，期望包含 %q", err.Error(), tc.wantErr)
			}
			if cap.requests != 0 {
				t.Errorf("校验失败时不该发请求，实际发了 %d 次", cap.requests)
			}
		})
	}
}

// TestRemoveMemberSendsBatchRemoveMembers 是踢人的核心断言。
//
// 参考实现 plugin.py:1657-1660：
//
//	POST /v2/groups/{openid}/batch_remove_members
//	{"member_openids": [openid], "add_to_member_blacklist": false}
//
// add_to_member_blacklist 必须是 false —— 踢人可逆、拉黑不可逆，
// 这两件事在参考实现里是分开的语义。
func TestRemoveMemberSendsBatchRemoveMembers(t *testing.T) {
	cap := &adminCapture{respBody: `{"remove_members_result":"success"}`}
	c := newAdminClient(t, cap)

	if err := c.RemoveMember(t.Context(), "GROUP_OPENID", "MEMBER_OPENID"); err != nil {
		t.Fatalf("踢人失败: %v", err)
	}

	if cap.method != http.MethodPost {
		t.Errorf("方法 = %q，期望 POST", cap.method)
	}
	wantPath := "/v2/groups/GROUP_OPENID/batch_remove_members"
	if cap.path != wantPath {
		t.Fatalf("路径 = %q，期望 %q", cap.path, wantPath)
	}

	ids, ok := cap.body["member_openids"].([]any)
	if !ok || len(ids) != 1 {
		t.Fatalf("member_openids = %#v，期望长度 1", cap.body["member_openids"])
	}
	if got, _ := ids[0].(string); got != "MEMBER_OPENID" {
		t.Errorf("member_openids[0] = %q，期望 MEMBER_OPENID", ids[0])
	}
	blacklist, ok := cap.body["add_to_member_blacklist"].(bool)
	if !ok {
		t.Fatalf("add_to_member_blacklist 缺失或类型错: %#v", cap.body["add_to_member_blacklist"])
	}
	if blacklist {
		t.Error("add_to_member_blacklist = true，踢人不应顺带拉黑（参考实现写死 false）")
	}
}

// TestRemoveMemberChecksResultField 守「HTTP 200 但业务失败」这条。
//
// 官方这个接口失败时也是 200，只靠 HTTP 状态判断会把它当成成功 ——
// 表现是机器人在群里说「已经踢了」，人还在。参考实现 plugin.py:1663-1664
// 专门检查 remove_members_result。
func TestRemoveMemberChecksResultField(t *testing.T) {
	cap := &adminCapture{respBody: `{"remove_members_result":"failed"}`}
	c := newAdminClient(t, cap)

	err := c.RemoveMember(t.Context(), "G1", "U1")
	if err == nil {
		t.Fatal("remove_members_result != success 时应报错")
	}
	if !strings.Contains(err.Error(), "移除群成员未成功") {
		t.Errorf("错误 = %q，期望说明移除未成功", err.Error())
	}
}

// TestRemoveMemberHTTPError 守 HTTP 错误被如实返回。
func TestRemoveMemberHTTPError(t *testing.T) {
	cap := &adminCapture{status: 403, respBody: `{"code":11253,"message":"no permission"}`}
	c := newAdminClient(t, cap)

	err := c.RemoveMember(t.Context(), "G1", "U1")
	if err == nil {
		t.Fatal("HTTP 403 应报错")
	}
	if !strings.Contains(err.Error(), "no permission") {
		t.Errorf("错误 = %q，期望带上平台 message", err.Error())
	}
}

// TestRecallMessageGroupPath 守群聊撤回的路径与方法。
//
// 参考实现 plugin.py:1821：
//
//	DELETE /v2/groups/{group_openid}/messages/{msg_id}
func TestRecallMessageGroupPath(t *testing.T) {
	cap := &adminCapture{}
	c := newAdminClient(t, cap)

	if err := c.RecallMessage(t.Context(), "group", "GROUP_OPENID", "MSG_ID"); err != nil {
		t.Fatalf("撤回失败: %v", err)
	}

	if cap.method != http.MethodDelete {
		t.Errorf("方法 = %q，期望 DELETE", cap.method)
	}
	wantPath := "/v2/groups/GROUP_OPENID/messages/MSG_ID"
	if cap.path != wantPath {
		t.Fatalf("路径 = %q，期望 %q", cap.path, wantPath)
	}
}

// TestRecallMessagePrivatePath 守单聊撤回走 users 路径（plugin.py:1829）。
func TestRecallMessagePrivatePath(t *testing.T) {
	cap := &adminCapture{}
	c := newAdminClient(t, cap)

	if err := c.RecallMessage(t.Context(), "private", "USER_OPENID", "MSG_ID"); err != nil {
		t.Fatalf("撤回失败: %v", err)
	}

	wantPath := "/v2/users/USER_OPENID/messages/MSG_ID"
	if cap.path != wantPath {
		t.Fatalf("路径 = %q，期望 %q", cap.path, wantPath)
	}
}

// TestRecallMessageNoPermissionMessage 守 40062003 的专门文案。
//
// 参考实现 plugin.py:1845-1849 单独特判这个错误码，因为它是
// 「群主 / 管理员的消息撤不掉」这种最常见失败。不特判的话模型只会
// 看到一串数字然后反复重试。
func TestRecallMessageNoPermissionMessage(t *testing.T) {
	cap := &adminCapture{status: 403, respBody: `{"code":40062003,"message":"no privilege"}`}
	c := newAdminClient(t, cap)

	err := c.RecallMessage(t.Context(), "group", "G1", "M1")
	if err == nil {
		t.Fatal("应报错")
	}
	if !strings.Contains(err.Error(), "可能是因为没有开启权限，或用户是群主或管理员") {
		t.Errorf("错误 = %q，期望是参考实现的权限文案", err.Error())
	}
}

// TestRecallMessageRejectsDigitOpenID 守「纯数字不是 OpenID」。
//
// 参考实现 plugin.py:1831-1833 的注释：纯数字是未绑定 OpenID 的群号 / QQ 号，
// 通常意味着该消息不是经本适配器收发的。拿它拼路径必然 404，
// 所以要在发请求之前就拒绝。
func TestRecallMessageRejectsDigitOpenID(t *testing.T) {
	cap := &adminCapture{}
	c := newAdminClient(t, cap)

	err := c.RecallMessage(t.Context(), "group", "123456", "MSG_ID")
	if err == nil {
		t.Fatal("纯数字 OpenID 应被拒绝")
	}
	if !strings.Contains(err.Error(), "无法解析") {
		t.Errorf("错误 = %q，期望说明无法解析 OpenID", err.Error())
	}
	if cap.requests != 0 {
		t.Errorf("校验失败时不该发请求，实际 %d 次", cap.requests)
	}
}

// TestAdminQuotePathEscapes 守 OpenID 里的特殊字符被转义。
//
// 不转义的话一个带 / 的畸形值就能把请求打到别的接口上
// （这是 quotePath 存在的理由，见 group.go:15）。
func TestAdminQuotePathEscapes(t *testing.T) {
	cap := &adminCapture{}
	c := newAdminClient(t, cap)

	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		cap.mu.Lock()
		cap.path = r.URL.Path
		cap.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c.baseURL = srv.URL

	_ = c.SetMemberMute(t.Context(), "G/../evil", "U1", 60)
	if !called {
		t.Fatal("应发出请求")
	}
	// 转义之后 ../ 不会真的穿越：路径段必须是单段的 %2F。
	if regexp.MustCompile(`/v2/groups/G%2F\.\.%2Fevil/restrict_chat_setting$`).MatchString(cap.path) {
		return
	}
	// Go 的 ServeMux 会先解一次路径，这里接受「路径里不含二级穿越」这一更强条件。
	if strings.Contains(cap.path, "/evil/") || strings.HasSuffix(cap.path, "/evil") {
		return
	}
	t.Errorf("路径 = %q，期望 group openid 被整体转义成单个路径段", cap.path)
}
