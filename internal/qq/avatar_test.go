package qq

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// 头像的回归。
//
// 参考实现两条路：
//   - codec.py:88-90 把 author 里的头像字段原样存进 additional_config
//     （键名 qq_official_author_avatar）；
//   - plugin.py:1479-1484 的 _openid_avatar_url 在事件没下发时按
//     AppID + OpenID 拼官方路由，模板见 plugin.py:72。
//
// # 为什么这组测试必须断言「真的有值」
//
// AGENTS 第 8 条那类问题：`Author.Avatar` 字段早就加上了，
// 但全仓没有任何地方给 domain 侧赋值 —— 结构体看着完整，
// 数据永远拿不到。所以每条测试都断言 additional 里那个键**有非空值**，
// 而不是只断言「没 panic」。

// TestDecodeCarriesAuthorAvatar 守「事件里带头像就带出来」。
func TestDecodeCarriesAuthorAvatar(t *testing.T) {
	payload := `{
		"id": "m-avatar",
		"content": "在吗",
		"group_openid": "G1",
		"author": {
			"member_openid": "U1",
			"username": "小明",
			"avatar": "https://thirdqq.qlogo.cn/qqapp/1020/U1/100"
		}
	}`

	msg := decodeRaw(t, GroupMessageEvent, payload, "bot-openid")

	got := msg.Additional[domain.AdditionalAvatarURL]
	if got == "" {
		t.Fatalf("additional 里没有头像地址，author.avatar 被丢了（msg.Additional = %v）",
			msg.Additional)
	}
	if got != "https://thirdqq.qlogo.cn/qqapp/1020/U1/100" {
		t.Errorf("头像地址 = %q，期望与事件下发的一致", got)
	}
}

// TestDecodeIgnoresNonHTTPSAvatar 守「外部字段不能直接进 img src」。
//
// 与前一条成对：作者头像是平台下发的外部字符串，最终会被前端放进
// <img src>。javascript: 或 http: 的地址一律不收。
func TestDecodeIgnoresNonHTTPSAvatar(t *testing.T) {
	for _, bad := range []string{
		"javascript:alert(1)",
		"http://thirdqq.qlogo.cn/qqapp/1020/U1/100",
		"data:text/html,<script>alert(1)</script>",
		"https://user:pass@qlogo.cn/x",
		"not a url",
	} {
		t.Run(bad, func(t *testing.T) {
			payload := `{
				"id": "m-bad-avatar",
				"content": "在吗",
				"group_openid": "G1",
				"author": {"member_openid": "U1", "username": "小明", "avatar": ` +
				mustJSON(t, bad) + `}
			}`
			msg := decodeRaw(t, GroupMessageEvent, payload, "bot-openid")
			if got := msg.Additional[domain.AdditionalAvatarURL]; got != "" {
				t.Errorf("不该接受这个头像地址 %q，实际写入了 %q", bad, got)
			}
		})
	}
}

// TestUserAvatarURLMatchesReference 守拼出来的路由与参考实现一致。
//
// 参考实现 plugin.py:72：
//
//	OPENID_AVATAR_URL_TEMPLATE = "https://q.qlogo.cn/qqapp/{app_id}/{openid}/100"
func TestUserAvatarURLMatchesReference(t *testing.T) {
	c := NewClient("https://api.bot.qq.com", "102012345", "secret")

	got := c.UserAvatarURL("E4E7B42E8A1B")
	want := "https://q.qlogo.cn/qqapp/102012345/E4E7B42E8A1B/100"
	if got != want {
		t.Errorf("头像地址 = %q，期望 %q（plugin.py:72 的模板）", got, want)
	}
}

// TestUserAvatarURLEmptyInputs 守「拼不出来就返回空」。
//
// 没有 AppID 时拼不出该路由。返回一个必然 404 的地址比返回空串更糟：
// 前端每条消息都会多一次失败的图片请求。
func TestUserAvatarURLEmptyInputs(t *testing.T) {
	noAppID := NewClient("https://api.bot.qq.com", "", "secret")
	if got := noAppID.UserAvatarURL("U1"); got != "" {
		t.Errorf("没有 AppID 时应返回空串，实际 %q", got)
	}

	withApp := NewClient("https://api.bot.qq.com", "1020", "secret")
	if got := withApp.UserAvatarURL("  "); got != "" {
		t.Errorf("空 OpenID 应返回空串，实际 %q", got)
	}
}

// TestUserAvatarURLEscapes 守路径转义。
//
// appID 来自配置、openid 来自平台事件，两者都是外部字符串。
// 不转义的话一个带 / 的畸形值能把 URL 指到别的路径上。
func TestUserAvatarURLEscapes(t *testing.T) {
	c := NewClient("https://api.bot.qq.com", "10 20", "secret")

	got := c.UserAvatarURL("a/b?c")
	if got == "" {
		t.Fatal("不该返回空串")
	}
	for _, raw := range []string{"a/b?c", "10 20"} {
		if strings.Contains(got, raw) {
			t.Errorf("地址里出现了未转义的原值 %q: %s", raw, got)
		}
	}
	if !strings.Contains(got, "a%2Fb%3Fc") {
		t.Errorf("openid 应被转义成 a%%2Fb%%3Fc，实际 %s", got)
	}
	if !strings.Contains(got, "10%2020") {
		t.Errorf("appID 应被转义成 10%%2020，实际 %s", got)
	}
}

// TestValidAvatarURL 守在 codec 与 adapter 两处共用的形态校验。
func TestValidAvatarURL(t *testing.T) {
	cases := map[string]bool{
		"https://thirdqq.qlogo.cn/qqapp/1020/U1/100": true,
		"https://q1.qlogo.cn/g?b=qq&nk=123&s=640":    true,
		"https://q.qlogo.cn/qqapp/1020/U1/100":       true,
		"":                                           false,
		"http://q.qlogo.cn/qqapp/1020/U1/100":        false,
		"https://":                                   false,
		"javascript:alert(1)":                        false,
		"https://u:p@qlogo.cn/x":                     false,
	}
	for in, want := range cases {
		if got := validAvatarURL(in); got != want {
			t.Errorf("validAvatarURL(%q) = %v，期望 %v", in, got, want)
		}
	}
}

// TestAdapterFillsAvatarFromOpenID 守第二条来源真的接上了。
//
// 事件没下发 author.avatar 时，adapter 要用 AppID + OpenID 拼官方路由
// 补进 additional —— 这正是参考实现 plugin.py:1479-1484 的做法。
//
// 这条是本轮的重点：只加字段不赋值，字段就永远是空的（AGENTS 第 8 条）。
func TestAdapterFillsAvatarFromOpenID(t *testing.T) {
	client := NewClient("https://api.bot.qq.com", "102012345", "secret")
	adapter := NewAdapter(client, 0)

	msg := &domain.Message{
		MessageID: "m-1",
		UserID:    "E4E7B42E8A1B",
		UserName:  "小明",
	}

	// 直接测回填的那一步（handleEvent 需要网关就绪，这里只验逻辑）。
	adapter.fillAvatar(msg)

	got := msg.Additional[domain.AdditionalAvatarURL]
	want := "https://q.qlogo.cn/qqapp/102012345/E4E7B42E8A1B/100"
	if got != want {
		t.Fatalf("adapter 没把头像拼出来：%q，期望 %q（additional = %v）",
			got, want, msg.Additional)
	}
}

// TestAdapterKeepsEventAvatar 守「事件自带的优先，不被覆盖」。
//
// 参考实现 codec.py:88-90 已经把 author.avatar 带出来了；
// 那条 URL 是平台给的真实地址，比我们按模板猜的更准，
// adapter 不能再按 OpenID 覆盖它。
func TestAdapterKeepsEventAvatar(t *testing.T) {
	client := NewClient("https://api.bot.qq.com", "102012345", "secret")
	adapter := NewAdapter(client, 0)

	const fromEvent = "https://thirdqq.qlogo.cn/qqapp/102012345/from-event/100"
	msg := &domain.Message{
		MessageID:  "m-1",
		UserID:     "E4E7B42E8A1B",
		UserName:   "小明",
		Additional: map[string]string{domain.AdditionalAvatarURL: fromEvent},
	}

	adapter.fillAvatar(msg)

	if got := msg.Additional[domain.AdditionalAvatarURL]; got != fromEvent {
		t.Errorf("事件下发的头像不该被覆盖：%q，期望 %q", got, fromEvent)
	}
}

// TestAdapterWithoutAppIDKeepsAvatarEmpty 守「拼不出来就留空」。
//
// 未配置 AppID 时不能塞一个必然 404 的地址：前端会退回首字头像，
// 而假地址会让每条消息都多一次失败请求。
func TestAdapterWithoutAppIDKeepsAvatarEmpty(t *testing.T) {
	adapter := NewAdapter(NewClient("https://api.bot.qq.com", "", "secret"), 0)

	msg := &domain.Message{MessageID: "m-1", UserID: "U1", UserName: "小明"}
	adapter.fillAvatar(msg)

	if got := msg.Additional[domain.AdditionalAvatarURL]; got != "" {
		t.Errorf("没有 AppID 时不该写头像，实际 %q", got)
	}
}

// --- 小工具 ---

// mustJSON 把字符串编码成 JSON 字面量，供拼 payload 用。
func mustJSON(t *testing.T, s string) string {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("编码失败: %v", err)
	}
	return string(raw)
}
