package qq

import (
	"net/url"
	"strings"
)

// 用户头像。
//
// # 参考实现怎么做的
//
// 两条来源，优先级与参考实现一致：
//
//  1. 事件体里 author.avatar 直接下发就用它 —— codec.py:88-90 把 author 的
//     头像字段原样塞进 additional_config（键名 qq_official_author_avatar），
//     之后 plugin.py:1401-1416 的 _remember_user_avatar 再把它按用户缓存起来。
//  2. 事件没下发时按 OpenID 拼官方头像路由 —— plugin.py:1479-1484 的
//     _openid_avatar_url，模板在 plugin.py:72。
//
// 两者都不需要额外发请求，所以这里不做缓存：参考实现缓存的是
// adapter.avatar.get 这个 API 的查询结果（plugin.py:186 的 _user_avatars
// 与 AVATAR_TTL_SEC = 86400），那是「按需查头像」的入口，
// 与「随消息把发送者头像带出来」不是一回事。
//
// # 群头像：官方没有按 group_openid 取群头像的接口
//
// 参考实现 plugin.py:1460-1462 写得很明确：
//
//	# OpenID 头像：官方不提供按群 OpenID 取群头像的接口，只有用户维度可用。
//	if target_type == "group":
//	    return {"status": "unsupported"}
//
// 只有拿到真实 QQ 群号（纯数字）才能拼
// https://p.qlogo.cn/gh/{群号}/{群号}/640（plugin.py:1449-1458）。
// 我们全量群消息事件里只有 group_openid、没有群号，所以群头像这条路
// 按参考实现的口径就是 unsupported，不是漏做。
const (
	// openIDAvatarURLTemplate 是官方 OpenID 头像路由。
	//
	// 逐字照抄参考实现 plugin.py:72，连同它上面的注释：
	// 实测最多返回 100×100，其他尺寸回落到 40×40。
	// 改成 640 不会变大，只会多一次无用的重定向。
	openIDAvatarURLTemplate = "https://q.qlogo.cn/qqapp/{app_id}/{openid}/100"
)

// UserAvatarURL 按 AppID + 用户 OpenID 拼官方头像地址。
//
// 对应参考实现 plugin.py:1479-1484 的 _openid_avatar_url：
// 缺 AppID 或 openid 时返回空串（拼不出该路由），调用方按「没有头像」处理。
func (c *Client) UserAvatarURL(openID string) string {
	appID := strings.TrimSpace(c.appID)
	openID = strings.TrimSpace(openID)
	if appID == "" || openID == "" {
		return ""
	}
	// 两个值都要转义：appID 来自配置、openid 来自平台事件，
	// 不转义的话一个带 / 的畸形值就能把 URL 指向别的路径。
	return strings.NewReplacer(
		"{app_id}", url.PathEscape(appID),
		"{openid}", url.PathEscape(openID),
	).Replace(openIDAvatarURLTemplate)
}

// validAvatarURL 判断头像地址能不能交给前端展示。
//
// 只做最基本的形态校验（https、无用户凭据、长度合理），**不限制域名**：
// 这与参考实现一致 —— 它把这个 URL 交给后端的头像服务去下载，
// 而我们是直接放进 <img src>。域名白名单在这里没有收益：
// 真正的头像是第三方的 qlogo.cn 系，而平台将来换 CDN 时
// 白名单会让头像突然集体消失（AGENTS 第 8 条那类「看起来完整、
// 永远拿不到数据」）。要挡的是「根本不是 URL」和「带凭据的 URL」。
func validAvatarURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return u.Scheme == "https" && u.Host != "" && u.User == nil
}
