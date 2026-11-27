package qq

// 群管理低层 API：禁言 / 踢人 / 撤回。
//
// 对应参考实现 refs/MaiBot/src/plugins/built_in/qq_official_adapter/plugin.py：
//   - 禁言   plugin.py:1718-1735（_api_post /v2/groups/{openid}/restrict_chat_setting）
//   - 踢人   plugin.py:1656-1664（_api_post /v2/groups/{openid}/batch_remove_members）
//   - 撤回   plugin.py:1835-1852（session.delete /v2/groups|users/{openid}/messages/{msg_id}）
//
// # 为什么这一版加回来
//
// AGENTS.md 早期记过「禁言 / 撤回 API 已删除」，理由是当时那两个低层方法
// 零调用方（第 56 条）。1.4.8 的参考实现明确了它们是**给模型用的工具**
// （set_mute / recall_message / kick_member），所以正确形态是
// 「工具 + 低层方法」，这一版就是按工具形态补回来的。
//
// # 分工
//
// 这里只做「参数 → 官方请求 → 结果判定」，不做任何策略：
// 白名单、保护名单、时长上下限、机器人自身保护都在 internal/tool/admin.go，
// 与参考实现的 tool_set_mute / tool_kick_member 分层一致。
//
// 参数刻意只用字符串与整数（openid / 秒数），不出现 internal/tool 的类型 ——
// 否则 qq 包要反向依赖 tool 包，形成循环。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// muteExpireLayout 是官方要求的禁言到期时间格式。
//
// 参考实现 plugin.py:1720-1723 用
//
//	(datetime.now(timezone.utc) + timedelta(seconds=duration)).isoformat().replace("+00:00", "Z")
//
// 即带微秒的 RFC3339 + Z。这里逐字对齐，不改精度：官方文档写的是 RFC3339，
// 微秒不是必须的，但参考实现下发什么我们就下发什么。
const muteExpireLayout = "2006-01-02T15:04:05.000000Z"

// SetMemberMute 设置群成员禁言状态，seconds == 0 表示解除禁言。
//
// 官方接口按「到期时间」设置禁言，最长 30 天，所以正时长要先换算成
// 绝对时间再下发；解除禁言用 op=del 并带空到期时间，
// 不受任何最短时长限制（参考实现 plugin.py:1718-1723 的注释）。
func (c *Client) SetMemberMute(ctx context.Context, groupOpenID, memberOpenID string, seconds int) error {
	groupOpenID = strings.TrimSpace(groupOpenID)
	memberOpenID = strings.TrimSpace(memberOpenID)

	if groupOpenID == "" {
		return fmt.Errorf("缺少目标群 OpenID")
	}
	if memberOpenID == "" {
		return fmt.Errorf("缺少目标成员 OpenID")
	}
	if seconds < 0 {
		return fmt.Errorf("禁言时长不能为负数")
	}

	op := "add"
	expireAt := ""
	if seconds == 0 {
		op = "del"
	} else {
		expireAt = time.Now().UTC().
			Add(time.Duration(seconds) * time.Second).
			Format(muteExpireLayout)
	}

	payload := map[string]any{
		"members": []map[string]any{{
			"op":             op,
			"member_openid":  memberOpenID,
			"mute_expire_at": expireAt,
		}},
	}
	return c.do(ctx, http.MethodPost,
		"/v2/groups/"+quotePath(groupOpenID)+"/restrict_chat_setting", payload, nil)
}

// RemoveMember 把单个成员移出群，不加入群黑名单。
//
// 参考实现用的是批量移除接口、一次传一个 openid（plugin.py:1657-1660），
// 并显式写 add_to_member_blacklist=false —— 踢人不该顺带拉黑，
// 这两件事在参考实现里是分开的语义，不要「顺手」改成 true。
//
// 官方对这个接口的返回是 200 + remove_members_result，**失败也是 200**，
// 所以必须检查这个字段，不能只看 HTTP 状态（plugin.py:1663-1664）。
func (c *Client) RemoveMember(ctx context.Context, groupOpenID, memberOpenID string) error {
	groupOpenID = strings.TrimSpace(groupOpenID)
	memberOpenID = strings.TrimSpace(memberOpenID)

	if groupOpenID == "" {
		return fmt.Errorf("缺少目标群 OpenID")
	}
	if memberOpenID == "" {
		return fmt.Errorf("缺少目标成员 OpenID")
	}

	var resp struct {
		RemoveMembersResult string `json:"remove_members_result"`
		Code                any    `json:"code"`
		Message             string `json:"message"`
	}
	payload := map[string]any{
		"member_openids":          []string{memberOpenID},
		"add_to_member_blacklist": false,
	}
	path := "/v2/groups/" + quotePath(groupOpenID) + "/batch_remove_members"
	if err := c.do(ctx, http.MethodPost, path, payload, &resp); err != nil {
		return err
	}
	if resp.RemoveMembersResult != "success" {
		// 参考实现把整个响应体塞进错误文案（f"QQ 移除群成员未成功: {result}"）；
		// 这里取对排查有用的三项，避免把内部结构原样吐给模型。
		return fmt.Errorf("QQ 移除群成员未成功: remove_members_result=%q code=%v message=%s",
			resp.RemoveMembersResult, resp.Code, resp.Message)
	}
	return nil
}

// recallNoPermissionCode 是「没有撤回权限」时官方返回的业务错误码。
//
// 参考实现 plugin.py:1845-1849 单独特判它，因为这是最常见的一种失败：
// 群主 / 管理员发的消息，普通群管理员机器人撤不掉。
// 不特判的话模型只会看到一串数字，然后反复重试。
const recallNoPermissionCode = 40062003

// RecallMessage 撤回一条消息。
//
// scene 取 group / private：群聊走 /v2/groups/{group_openid}/messages/{msg_id}，
// 单聊走 /v2/users/{user_openid}/messages/{msg_id}（参考实现 plugin.py:1814-1830）。
// 两处 openid 都必须是官方 OpenID —— 纯数字是没绑定的群号 / QQ 号，
// 拿它拼路径必然 404（plugin.py:1831-1833 的注释）。
func (c *Client) RecallMessage(ctx context.Context, scene, targetOpenID, messageID string) error {
	messageID = strings.TrimSpace(messageID)
	targetOpenID = strings.TrimSpace(targetOpenID)

	if messageID == "" {
		return fmt.Errorf("缺少目标消息 ID")
	}
	if targetOpenID == "" || isAllDigits(targetOpenID) {
		return fmt.Errorf("无法解析消息 %s 所在会话的 OpenID", messageID)
	}

	path := "/v2/users/" + quotePath(targetOpenID) + "/messages/" + quotePath(messageID)
	if scene == domain.ScopeGroup {
		path = "/v2/groups/" + quotePath(targetOpenID) + "/messages/" + quotePath(messageID)
	}

	err := c.do(ctx, http.MethodDelete, path, nil, nil)
	if err == nil {
		return nil
	}

	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if looseInt(apiErr.Code) == recallNoPermissionCode {
			// 逐字对齐参考实现 plugin.py:1849 的文案：模型看到的必须是
			// 「大概是什么原因」，而不是一个错误码。
			return fmt.Errorf("无法撤回此消息，可能是因为没有开启权限，或用户是群主或管理员")
		}
		return fmt.Errorf("QQ 撤回失败: HTTP %d %s", apiErr.StatusCode, apiErr.Raw)
	}
	return err
}

// Client 返回 OpenAPI 客户端，供 app 层给群管理工具接线。
//
// 单独开一个访问器而不是在 Adapter 上再包一层转发方法：
// 群管理只有一个使用者（internal/tool 的三个工具），
// 多一层转发就是多一份要同步维护的签名。
func (a *Adapter) Client() *Client { return a.client }
