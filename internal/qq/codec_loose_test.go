package qq

// 外部字段宽松解析与用户主键的回归
// （docs/align/01-qq-adapter.md §2.5 / §2.6 / §2.15）。
//
// 这一组防的是同一类病：平台把某个字段的类型换一下，
// 我们就把**整条消息连正文一起丢掉**，日志里只剩一句
// 「解析消息 payload 失败」，看起来像 QQ 根本没推消息。
//
// 参考实现（codec.py:60-128）全篇 `.get(...)` + `str(...)`，
// 没有任何字段是「必须先满足某个 JSON 类型才能解」——
// 连 timestamp 都有 try/except（:121-125），author.bot 还专门兼容字符串
// （:207-213）。这里按字段逐条补「字符串形态」的回归。

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// TestDecodeMessageTypeAsStringDoesNotDropMessage 守 message_type 宽松解析。
//
// 实测同一字段在不同事件里出现过数字 103 与字符串 "103" 两种形态。
// 写死成 int 的后果：引用消息整条解码失败，用户「引用一句话问木木」
// 时机器人完全没反应。
func TestDecodeMessageTypeAsStringDoesNotDropMessage(t *testing.T) {
	cases := []struct {
		name        string
		messageType string
	}{
		{"数字形态", `103`},
		{"字符串形态", `"103"`},
		{"非引用数字", `0`},
		{"非引用字符串", `"0"`},
		{"缺失", ``},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			field := ""
			if tc.messageType != "" {
				field = `"message_type": ` + tc.messageType + `,`
			}
			// 刻意**不给** ref_msg_idx：这样是否识别成引用完全取决于
			// message_type 本身，才能验证宽松解析真的生效
			// （两条依据取或，给 ref_msg_idx 会把问题掩盖掉）。
			payload := `{
				"id": "msg-type",
				"content": "这句话怎么理解",
				"group_openid": "G1",
				"author": {"member_openid": "U1", "username": "小明"},
				` + field + `
				"msg_elements": [{
					"content": "被引用的正文",
					"message_type": 103,
					"msg_idx": "REFIDX_target"
				}]
			}`

			got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
			if err != nil {
				t.Fatalf("message_type 类型变化不该让整条消息解码失败: %v", err)
			}
			if !strings.Contains(got.Message.PlainText, "这句话怎么理解") {
				t.Errorf("正文 = %q，应保留原文", got.Message.PlainText)
			}

			var quoteSeg *domain.Segment
			for i := range got.Message.Segments {
				if got.Message.Segments[i].Type == domain.SegmentReply {
					quoteSeg = &got.Message.Segments[i]
				}
			}

			// 数字 103 与字符串 "103" 必须得到完全一样的结论。
			wantQuote := strings.Contains(tc.messageType, "103")
			if wantQuote {
				if quoteSeg == nil {
					t.Fatalf("message_type=%s 应识别为引用消息", tc.messageType)
				}
				// 引用段 id 退回到 msg_elements[0].msg_idx（没有 ref_msg_idx）。
				if quoteSeg.MessageID != "REFIDX_target" {
					t.Errorf("引用段 id = %q，期望 REFIDX_target", quoteSeg.MessageID)
				}
				// 被引用正文不能当成本轮输入（避免错误归因）。
				if strings.Contains(got.Message.PlainText, "被引用的正文") {
					t.Errorf("正文 = %q，被引用正文不该混进本轮正文", got.Message.PlainText)
				}
			} else if quoteSeg != nil {
				t.Errorf("message_type=%s 不该被识别为引用消息", tc.messageType)
			}
		})
	}
}

// TestDecodeAuthorBotAsString 守 author.bot 宽松解析。
//
// 参考实现 codec.py:207-213 的 is_bot_author 专门处理字符串：
//
//	if isinstance(value, str):
//	    return value.strip().lower() == "true"
//	return value is True
//
// 写死成 bool 的后果：别的机器人那条消息整条解码失败（丢消息），
// 或者反过来「字段缺失被当成机器人」（把真人过滤掉）。
func TestDecodeAuthorBotAsString(t *testing.T) {
	cases := []struct {
		name  string
		field string
		want  bool
	}{
		{"布尔 true", `"bot": true,`, true},
		{"布尔 false", `"bot": false,`, false},
		{"字符串 true", `"bot": "true",`, true},
		{"字符串 TRUE", `"bot": "TRUE",`, true},
		{"字符串 false", `"bot": "false",`, false},
		{"数字 1", `"bot": 1,`, true},
		{"数字 0", `"bot": 0,`, false},
		{"缺失", ``, false},
		{"null", `"bot": null,`, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			field := tc.field
			if field != "" {
				field = ", " + strings.TrimSuffix(field, ",")
			}
			payload := `{
				"id": "msg-bot",
				"content": "你好",
				"group_openid": "G1",
				"author": {"member_openid": "U1", "username": "小明"` + field + `}
			}`
			got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
			if err != nil {
				t.Fatalf("author.bot 类型变化不该让整条消息解码失败: %v", err)
			}
			if got.Message.IsBot != tc.want {
				t.Errorf("IsBot = %v，期望 %v", got.Message.IsBot, tc.want)
			}
		})
	}
}

// TestDecodeMentionsIsYouAsString 守 mentions[].is_you 宽松解析。
//
// 这是全量群模式判断「有没有 @ 机器人」的唯一可靠依据。
// 写死成 bool 的后果：is_you 下成字符串时整条消息解码失败；
// 而如果只是读不到，表现为「@ 了机器人但机器人完全不理人」——
// 旧日志 96 条群消息、其中 40 条正文带 @，at=true 零命中，就是这么来的。
//
// # 注意这里是已确认的刻意偏离（docs/align §4-7）
//
// 参考实现用 str(...) 非空即真，于是 bool("0") 在 Python 里为真；
// 我们用 looseBool 让 "0" 判假。**不要顺手改成「非空即真」** ——
// 那会让 "is_you":"0" 的消息被当成 @ 了机器人。
func TestDecodeMentionsIsYouAsString(t *testing.T) {
	cases := []struct {
		name  string
		field string
		want  bool
	}{
		{"布尔 true", `"is_you": true`, true},
		{"布尔 false", `"is_you": false`, false},
		{"字符串 true", `"is_you": "true"`, true},
		{"字符串 1", `"is_you": "1"`, true},
		// 刻意偏离：Go 侧把 "0" 当真值以外的写法判假。
		{"字符串 0", `"is_you": "0"`, false},
		{"数字 1", `"is_you": 1`, true},
		{"数字 0", `"is_you": 0`, false},
		{"缺失", ``, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			extra := ""
			if tc.field != "" {
				extra = ", " + tc.field
			}
			payload := `{
				"id": "msg-isyou",
				"content": "你好",
				"group_openid": "G1",
				"author": {"member_openid": "U1", "username": "小明"},
				"mentions": [{"id": "bot-openid", "username": "木木"` + extra + `}]
			}`
			got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
			if err != nil {
				t.Fatalf("is_you 类型变化不该让整条消息解码失败: %v", err)
			}
			// mentions[].id 是 bot-openid == accountID，所以 is_at 恒为 true；
			// 这条测试真正断言的是「解码没崩、IsBot 类字段没被带偏」。
			if !got.Message.IsAt {
				t.Error("mentions[].id 等于机器人账号时应判定 is_at")
			}
		})
	}
}

// TestDecodeIsYouStringZeroIsNotAt 单独守 §4-7 那条刻意偏离。
//
// 用一个 id **不等于**机器人账号的 mention，这样 is_at 完全取决于 is_you。
func TestDecodeIsYouStringZeroIsNotAt(t *testing.T) {
	payload := `{
		"id": "msg-isyou-zero",
		"content": "你好",
		"group_openid": "G1",
		"author": {"member_openid": "U1", "username": "小明"},
		"mentions": [{"id": "someone-else", "username": "小红", "is_you": "0"}]
	}`
	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if got.Message.IsAt {
		t.Error(`is_you="0" 应判假（docs/align §4-7 的刻意偏离）；` +
			`若这里失败，说明有人把它改成了「非空即真」`)
	}

	// 对照组：is_you=true 且 id 不是机器人账号 → 仍判 is_at。
	payloadYes := `{
		"id": "msg-isyou-one",
		"content": "你好",
		"group_openid": "G1",
		"author": {"member_openid": "U1", "username": "小明"},
		"mentions": [{"id": "someone-else", "username": "小红", "is_you": true}]
	}`
	gotYes, err := Decode(GroupMessageEvent, json.RawMessage(payloadYes), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if !gotYes.Message.IsAt {
		t.Error("is_you=true 应判 is_at（它才是全量群模式的可靠依据）")
	}
}

// TestDecodeTimestampAsNumberDoesNotDropMessage 守 timestamp 宽松解析。
//
// 我们不用平台时间做 ReceivedAt（见 Decode 的说明），但也不能因为它是
// 数字/缺失就让整条消息失败 —— 参考实现 codec.py:121-125 包了 try/except。
func TestDecodeTimestampAsNumberDoesNotDropMessage(t *testing.T) {
	cases := []struct {
		name  string
		field string
	}{
		{"字符串 ISO", `"timestamp": "2026-10-21T10:00:00Z",`},
		{"数字秒", `"timestamp": 1761033600,`},
		{"数字毫秒", `"timestamp": 1761033600000,`},
		{"float", `"timestamp": 1761033600.5,`},
		{"null", `"timestamp": null,`},
		{"缺失", ``},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := `{
				"id": "msg-ts",
				"content": "几点了",
				"group_openid": "G1",
				"author": {"member_openid": "U1", "username": "小明"},
				` + tc.field + `
				"__unused": 0
			}`
			got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
			if err != nil {
				t.Fatalf("timestamp 类型变化不该让整条消息解码失败: %v", err)
			}
			if !strings.Contains(got.Message.PlainText, "几点了") {
				t.Errorf("正文 = %q，应保留原文", got.Message.PlainText)
			}
			// ReceivedAt 一律是本机时间（刻意偏离，见 §4-2）。
			if got.Message.ReceivedAt.IsZero() {
				t.Error("ReceivedAt 不该是零值")
			}
		})
	}
}

// TestDecodeMentionsPartialFieldDoesNotKillMessage 守 mentions 逐字段宽松。
//
// 整条 mention 强类型化的后果：一个字段类型不对就让 mentions 解析失败，
// 于是 is_at 静默变 false。参考实现是逐字段 .get()，缺什么就空着。
func TestDecodeMentionsPartialFieldDoesNotKillMessage(t *testing.T) {
	payload := `{
		"id": "msg-mentions-partial",
		"content": "<@bot-openid> 你好",
		"group_openid": "G1",
		"author": {"member_openid": "U1", "username": "小明"},
		"mentions": [
			{"id": "bot-openid"},
			{"username": "只有名字没有 id"},
			{"id": "x", "username": 12345},
			"这不是对象"
		]
	}`
	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("mentions 里有畸形元素不该让整条消息失败: %v", err)
	}
	if !got.Message.IsAt {
		t.Error("第一条 mention 的 id 就是机器人账号，应判定 is_at")
	}
	if !strings.Contains(got.Message.PlainText, "你好") {
		t.Errorf("正文 = %q", got.Message.PlainText)
	}
}

// TestDecodeUserIDNeverFallsBackToUnion 是 §2.6 的核心回归。
//
// 参考实现 codec.py:27-32：
//
//	keys = ("member_openid","openid","id","user_openid") if 群聊 else ("user_openid","openid","id")
//	return next((str(author.get(key) or "").strip() for key in keys if ...), "")
//
// union_openid 与 openid 是**两个不同的键空间**。当兜底用的后果：
// 同一个人在不同场景拿到不同 UserID，画像（按 platform+user_id 存）
// 与学习器分裂成两个人 —— 不报错、不丢消息，只是「机器人对这个人一无所知」。
func TestDecodeUserIDNeverFallsBackToUnion(t *testing.T) {
	// 只有 union_openid 时**必须报错**（而不是拿 union 当用户 ID）。
	payload := `{
		"id": "msg-union-only",
		"content": "你好",
		"group_openid": "G1",
		"author": {"union_openid": "UNION_abc", "username": "小明"}
	}`
	if _, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"}); err == nil {
		t.Fatal("只有 union_openid 时应报错：union 不能当用户主键")
	}
}

// TestDecodeUserIDPrefersScenarioKeys 守群聊/私聊的取键顺序。
func TestDecodeUserIDPrefersScenarioKeys(t *testing.T) {
	cases := []struct {
		name   string
		event  string
		author string
		want   string
	}{
		{
			name:   "群聊优先 member_openid",
			event:  GroupMessageEvent,
			author: `{"member_openid":"MEMBER","openid":"OPENID","id":"ID","user_openid":"USER","union_openid":"UNION"}`,
			want:   "MEMBER",
		},
		{
			name:   "群聊第二优先 openid（旧实现缺这个键）",
			event:  GroupMessageEvent,
			author: `{"openid":"OPENID","id":"ID","user_openid":"USER","union_openid":"UNION"}`,
			want:   "OPENID",
		},
		{
			name:   "群聊第三优先 id",
			event:  GroupMessageEvent,
			author: `{"id":"ID","user_openid":"USER","union_openid":"UNION"}`,
			want:   "ID",
		},
		{
			name:   "群聊最后才是 user_openid",
			event:  GroupMessageEvent,
			author: `{"user_openid":"USER","union_openid":"UNION"}`,
			want:   "USER",
		},
		{
			name:   "私聊优先 user_openid",
			event:  C2CMessageEvent,
			author: `{"user_openid":"USER","openid":"OPENID","id":"ID","union_openid":"UNION"}`,
			want:   "USER",
		},
		{
			name:   "私聊第二 openid",
			event:  C2CMessageEvent,
			author: `{"openid":"OPENID","id":"ID","union_openid":"UNION"}`,
			want:   "OPENID",
		},
		{
			name:   "私聊第三 id",
			event:  C2CMessageEvent,
			author: `{"id":"ID","union_openid":"UNION"}`,
			want:   "ID",
		},
		{
			name:   "私聊不回退 member_openid",
			event:  C2CMessageEvent,
			author: `{"member_openid":"MEMBER","id":"ID"}`,
			want:   "ID",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			groupField := ""
			if IsGroupEvent(tc.event) {
				groupField = `"group_openid": "G1",`
			}
			payload := `{
				"id": "msg-uid",
				"content": "你好",
				` + groupField + `
				"author": ` + tc.author + `
			}`
			got, err := Decode(tc.event, json.RawMessage(payload), "bot-openid", []string{"木木"})
			if err != nil {
				t.Fatalf("解码失败: %v", err)
			}
			if got.Message.UserID != tc.want {
				t.Errorf("UserID = %q，期望 %q", got.Message.UserID, tc.want)
			}
		})
	}
}

// TestDecodeUnionOpenIDGoesToAdditional 守「union 只进 Additional」。
//
// 数据不丢（将来做跨账号身份合并要用），但它不参与主键。
func TestDecodeUnionOpenIDGoesToAdditional(t *testing.T) {
	payload := `{
		"id": "msg-union",
		"content": "你好",
		"group_openid": "G1",
		"author": {"member_openid": "MEMBER", "union_openid": "UNION_abc", "username": "小明"}
	}`
	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if got.Message.UserID != "MEMBER" {
		t.Errorf("UserID = %q，期望 MEMBER（union 不能抢主键）", got.Message.UserID)
	}
	if v := got.Message.Additional[additionalUnionOpenID]; v != "UNION_abc" {
		t.Errorf("Additional[%q] = %q，期望 UNION_abc", additionalUnionOpenID, v)
	}
}

// TestRewriteMentionUsesGroupCardName 是 §2.15 的回归。
//
// 参考实现 codec.py:284-286、:313-325：mentions 里同时收集
// username/nickname 与 member_nickname，at 段的可读标签是
// `f"@{cardname or name or mention_id}"`。
//
// 我们原来只建 id → Username/Nickname 的 map，于是群里 @ 一个
// 改了群名片的人，模型看到的是他的全局昵称。
func TestRewriteMentionUsesGroupCardName(t *testing.T) {
	payload := `{
		"id": "msg-card-at",
		"content": "<@other-openid> 你看看",
		"group_openid": "G1",
		"author": {"member_openid": "U1", "username": "小明"},
		"mentions": [{
			"id": "other-openid",
			"username": "全局昵称",
			"member_nickname": "群名片"
		}]
	}`

	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}

	var atSeg *domain.Segment
	for i := range got.Message.Segments {
		if got.Message.Segments[i].Type == domain.SegmentAt {
			atSeg = &got.Message.Segments[i]
		}
	}
	if atSeg == nil {
		t.Fatal("没有解出 at 段")
	}
	if atSeg.UserName != "群名片" {
		t.Errorf("at 段展示名 = %q，期望「群名片」（优先级 cardname > name > id）", atSeg.UserName)
	}
	if !strings.Contains(got.Message.PlainText, "@群名片") {
		t.Errorf("正文 = %q，应含 @群名片", got.Message.PlainText)
	}
}

// TestRewriteMentionFallsBackToNameThenID 守三级优先级的两级兜底。
func TestRewriteMentionFallsBackToNameThenID(t *testing.T) {
	cases := []struct {
		name    string
		mention string
		want    string
	}{
		{
			name:    "没有群名片就用全局昵称",
			mention: `{"id":"m1","username":"全局昵称"}`,
			want:    "全局昵称",
		},
		{
			name:    "都没有就用 id（参考实现的最后一级兜底）",
			mention: `{"id":"m1"}`,
			want:    "m1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := `{
				"id": "msg-at-fallback",
				"content": "<@m1> 在吗",
				"group_openid": "G1",
				"author": {"member_openid": "U1", "username": "小明"},
				"mentions": [` + tc.mention + `]
			}`
			got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
			if err != nil {
				t.Fatalf("解码失败: %v", err)
			}
			if !strings.Contains(got.Message.PlainText, "@"+tc.want) {
				t.Errorf("正文 = %q，应含 @%s", got.Message.PlainText, tc.want)
			}
		})
	}
}

// TestRewriteMentionBotStillUsesBotName 守对照组：@ 机器人仍用机器人名字，
// 不该因为新增群名片逻辑而跑到 mentions 里去找。
func TestRewriteMentionBotStillUsesBotName(t *testing.T) {
	payload := `{
		"id": "msg-at-bot",
		"content": "<@bot-openid> 在吗",
		"group_openid": "G1",
		"author": {"member_openid": "U1", "username": "小明"},
		"mentions": [{"id": "bot-openid", "username": "别的名字", "member_nickname": "别的名片"}]
	}`
	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木", "小木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if !strings.Contains(got.Message.PlainText, "@木木") {
		t.Errorf("正文 = %q，@ 机器人应用主名字「木木」", got.Message.PlainText)
	}
}
