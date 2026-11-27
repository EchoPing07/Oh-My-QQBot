package qq

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// TestDecodeGroupAtMessage 验证群 @ 消息解码。
func TestDecodeGroupAtMessage(t *testing.T) {
	payload := `{
		"id": "msg-1",
		"content": " 木木 你好呀 ",
		"group_openid": "group-abc",
		"author": {"member_openid": "user-1", "username": "小明"},
		"timestamp": "2026-10-21T10:00:00Z"
	}`

	got, err := Decode(GroupAtMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}

	if got.Scene != "group" {
		t.Errorf("场景 = %q，期望 group", got.Scene)
	}
	if got.TargetID != "group-abc" {
		t.Errorf("目标 = %q，期望 group-abc", got.TargetID)
	}
	if got.Message.MessageID != "msg-1" {
		t.Errorf("消息 ID = %q", got.Message.MessageID)
	}
	// 群 @ 消息天然 is_at。
	if !got.Message.IsAt {
		t.Error("群 @ 消息应标记 is_at")
	}
	if got.Message.GroupID != "group-abc" {
		t.Errorf("群 ID = %q", got.Message.GroupID)
	}
	if got.Message.UserID != "user-1" {
		t.Errorf("用户 ID = %q", got.Message.UserID)
	}
	if got.Message.UserName != "小明" {
		t.Errorf("用户名 = %q", got.Message.UserName)
	}
}

// TestDecodePrivateMessage 验证单聊消息解码。
func TestDecodePrivateMessage(t *testing.T) {
	payload := `{
		"id": "msg-2",
		"content": "在吗",
		"author": {"user_openid": "user-open-2"},
		"timestamp": "2026-10-21T10:00:00Z"
	}`

	got, err := Decode(C2CMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}

	if got.Scene != "private" {
		t.Errorf("场景 = %q，期望 private", got.Scene)
	}
	if got.TargetID != "user-open-2" {
		t.Errorf("目标 = %q，期望 user-open-2", got.TargetID)
	}
	if got.Message.IsAt {
		t.Error("单聊消息不应标记 is_at")
	}
	if got.Message.IsGroup {
		t.Error("单聊 is_group 应为 false")
	}
}

// TestDecodeGroupMessageWithoutAt 验证全量群消息未 @ 机器人。
func TestDecodeGroupMessageWithoutAt(t *testing.T) {
	payload := `{
		"id": "msg-3",
		"content": "今天天气不错",
		"group_openid": "group-abc",
		"author": {"member_openid": "user-1", "username": "小明"},
		"timestamp": "2026-10-21T10:00:00Z"
	}`

	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}

	if got.Message.IsAt {
		t.Error("全量群消息未 @ 时不应标记 is_at")
	}
}

// TestDecodeGroupMessageWithMention 验证全量群消息通过 mentions 检测 @。
func TestDecodeGroupMessageWithMention(t *testing.T) {
	payload := `{
		"id": "msg-4",
		"content": "你好",
		"group_openid": "group-abc",
		"author": {"member_openid": "user-1", "username": "小明"},
		"mentions": [{"id": "bot-openid", "username": "木木"}],
		"timestamp": "2026-10-21T10:00:00Z"
	}`

	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}

	if !got.Message.IsAt {
		t.Error("mentions 里有机器人时应标记 is_at")
	}
}

// TestDecodeMentionToken 验证 <@id> 协议标记转写。
//
// 这是原版一个关键处理：OpenID 原文不能进入聊天流，要转成可读文本。
func TestDecodeMentionToken(t *testing.T) {
	payload := `{
		"id": "msg-5",
		"content": "<@!bot-openid> 你好 <@other-openid>",
		"group_openid": "group-abc",
		"author": {"member_openid": "user-1", "username": "小明"},
		"mentions": [
			{"id": "bot-openid", "username": "木木"},
			{"id": "other-openid", "username": "小红"}
		],
		"timestamp": "2026-10-21T10:00:00Z"
	}`

	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}

	// OpenID 原文不应出现在纯文本里。
	if strings.Contains(got.Message.PlainText, "bot-openid") {
		t.Errorf("纯文本里残留 OpenID: %q", got.Message.PlainText)
	}
	if strings.Contains(got.Message.PlainText, "other-openid") {
		t.Errorf("纯文本里残留 OpenID: %q", got.Message.PlainText)
	}
	// 应转成可读的 @名字。
	if !strings.Contains(got.Message.PlainText, "@木木") {
		t.Errorf("纯文本 = %q，应含 @木木", got.Message.PlainText)
	}
	if !strings.Contains(got.Message.PlainText, "@小红") {
		t.Errorf("纯文本 = %q，应含 @小红", got.Message.PlainText)
	}
	// 应有对应的 at 段。
	var atCount int
	for _, seg := range got.Message.Segments {
		if seg.Type == domain.SegmentAt {
			atCount++
		}
	}
	if atCount != 2 {
		t.Errorf("at 段数量 = %d，期望 2", atCount)
	}
}

// TestDecodeFaceTag 验证表情标签转写。
func TestDecodeFaceTag(t *testing.T) {
	payload := `{
		"id": "msg-6",
		"content": "哈哈<faceType=1,faceId=\"0\",ext=\"\">",
		"group_openid": "group-abc",
		"author": {"member_openid": "user-1"},
		"timestamp": "2026-10-21T10:00:00Z"
	}`

	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}

	if strings.Contains(got.Message.PlainText, "faceType") {
		t.Errorf("纯文本里残留表情协议标签: %q", got.Message.PlainText)
	}
	if !strings.Contains(got.Message.PlainText, "[表情]") {
		t.Errorf("纯文本 = %q，应含 [表情]", got.Message.PlainText)
	}
}

// TestDecodeMissingID 验证缺 id 报错。
func TestDecodeMissingID(t *testing.T) {
	payload := `{"content":"hi","group_openid":"g","author":{"member_openid":"u"}}`
	if _, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot", []string{"木木"}); err == nil {
		t.Error("缺 id 应报错")
	}
}

// TestDecodeMissingGroup 验证群消息缺 group_openid 报错。
func TestDecodeMissingGroup(t *testing.T) {
	payload := `{"id":"m","content":"hi","author":{"member_openid":"u"}}`
	if _, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot", []string{"木木"}); err == nil {
		t.Error("群消息缺 group_openid 应报错")
	}
}

// TestSplitOutboundText 验证出站纯文本。
func TestSplitOutboundText(t *testing.T) {
	parts, err := splitOutbound([]domain.Segment{domain.Text("你好")})
	if err != nil {
		t.Fatalf("拆分失败: %v", err)
	}
	if len(parts) != 1 {
		t.Fatalf("应为 1 部分，实际 %d", len(parts))
	}
	if parts[0].isMedia {
		t.Error("不应是媒体")
	}
	if parts[0].body["msg_type"] != 0 {
		t.Errorf("msg_type = %v，期望 0（纯文本）", parts[0].body["msg_type"])
	}
	if parts[0].body["content"] != "你好" {
		t.Errorf("content = %v", parts[0].body["content"])
	}
}

// TestSplitOutboundAtUsesMarkdown 验证 @ 走 markdown。
//
// 实测：纯文本消息里的 <@openid> 显示成代码原文，
// 只有 markdown 的 <qqbot-at-user id="..." /> 能渲染成真正的 @。
func TestSplitOutboundAtUsesMarkdown(t *testing.T) {
	parts, err := splitOutbound([]domain.Segment{
		domain.Text("你好 "),
		domain.At("openid-abc", "小明"),
	})
	if err != nil {
		t.Fatalf("拆分失败: %v", err)
	}
	if len(parts) != 1 {
		t.Fatalf("应为 1 部分，实际 %d", len(parts))
	}
	if parts[0].body["msg_type"] != 2 {
		t.Errorf("含 @ 时 msg_type = %v，期望 2（markdown）", parts[0].body["msg_type"])
	}
	md, ok := parts[0].body["markdown"].(map[string]any)
	if !ok {
		t.Fatal("应使用 markdown 结构")
	}
	content, _ := md["content"].(string)
	if !strings.Contains(content, `<qqbot-at-user id="openid-abc" />`) {
		t.Errorf("markdown 内容 = %q，应含 qqbot-at-user 标签", content)
	}
}

// TestSplitOutboundNumericAtDegrades 验证纯数字 ID 无法 @，退化为昵称。
func TestSplitOutboundNumericAtDegrades(t *testing.T) {
	parts, err := splitOutbound([]domain.Segment{
		domain.Text("你好 "),
		domain.At("123456", "小明"),
	})
	if err != nil {
		t.Fatalf("拆分失败: %v", err)
	}
	content, _ := parts[0].body["content"].(string)
	if !strings.Contains(content, "@小明") {
		t.Errorf("内容 = %q，纯数字 ID 应退化为 @昵称", content)
	}
	if parts[0].body["msg_type"] != 0 {
		t.Errorf("纯数字 @ 应保持纯文本，msg_type = %v", parts[0].body["msg_type"])
	}
}

// TestSplitOutboundMixed 验证混合消息按顺序拆条。
//
// 官方限制：一条消息只能承载一种内容。
func TestSplitOutboundMixed(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("x", 20))
	parts, err := splitOutbound([]domain.Segment{
		domain.Text("看这个"),
		{Type: domain.SegmentImage, Binary: png},
		domain.Text("怎么样"),
	})
	if err != nil {
		t.Fatalf("拆分失败: %v", err)
	}

	if len(parts) != 3 {
		t.Fatalf("应拆成 3 部分，实际 %d", len(parts))
	}
	if parts[0].isMedia || parts[1].isMedia != true || parts[2].isMedia {
		t.Error("中间部分应是媒体，两侧是文本")
	}
	if !strings.HasSuffix(parts[1].fileName, ".png") {
		t.Errorf("文件名 = %q，应以 .png 结尾", parts[1].fileName)
	}
}

// TestSplitOutboundReplySkipped 验证 reply 段被跳过。
func TestSplitOutboundReplySkipped(t *testing.T) {
	parts, err := splitOutbound([]domain.Segment{
		domain.Reply("msg-old"),
		domain.Text("回复内容"),
	})
	if err != nil {
		t.Fatalf("拆分失败: %v", err)
	}
	if len(parts) != 1 {
		t.Fatalf("reply 段应被跳过，实际 %d 部分", len(parts))
	}
	if parts[0].body["content"] != "回复内容" {
		t.Errorf("content = %v", parts[0].body["content"])
	}
}

// TestSplitOutboundEmpty 验证空消息。
func TestSplitOutboundEmpty(t *testing.T) {
	parts, err := splitOutbound(nil)
	if err != nil {
		t.Fatalf("空消息不该报错: %v", err)
	}
	if len(parts) != 0 {
		t.Errorf("空消息应返回 0 部分，实际 %d", len(parts))
	}
}

// TestSplitOutboundUnsupportedSegmentsError 守 §2.13：
// 不支持的出站段必须报错，不能静默跳过。
//
// 参考实现 codec.py:511-512 对不认识的段是 raise：
//
//	raise ValueError(f"出站暂不支持 {segment.get('type')} 消息段，...")
//
// 图片段缺二进制/格式认不出也是 raise（codec.py:601-609）。
//
// 我们原来是 continue，后果是「回复里说要发图，然后什么都没发」，
// 而调用方拿到的是发送成功 —— 日志里一行异常都没有。
func TestSplitOutboundUnsupportedSegmentsError(t *testing.T) {
	cases := []struct {
		name     string
		segments []domain.Segment
		wantWord string
	}{
		{
			name:     "图片段缺二进制",
			segments: []domain.Segment{{Type: domain.SegmentImage}},
			wantWord: "缺少二进制数据",
		},
		{
			name: "图片段格式认不出",
			segments: []domain.Segment{{
				Type:   domain.SegmentImage,
				Binary: []byte("这不是任何已知图片格式"),
			}},
			wantWord: "不是可识别的图片格式",
		},
		{
			name:     "表情段缺二进制",
			segments: []domain.Segment{{Type: domain.SegmentEmoji}},
			wantWord: "emoji",
		},
		{
			name:     "语音段不支持",
			segments: []domain.Segment{{Type: domain.SegmentVoice}},
			wantWord: "voice",
		},
		{
			name:     "文件段不支持",
			segments: []domain.Segment{{Type: domain.SegmentFile}},
			wantWord: "file",
		},
		{
			name:     "转发段不支持",
			segments: []domain.Segment{{Type: domain.SegmentForward}},
			wantWord: "forward",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parts, err := splitOutbound(tc.segments)
			if err == nil {
				t.Fatalf("应报错，实际成功返回 %d 部分", len(parts))
			}
			if !strings.Contains(err.Error(), tc.wantWord) {
				t.Errorf("错误信息 = %q，应包含 %q", err.Error(), tc.wantWord)
			}
		})
	}
}

// TestSendPropagatesSplitError 守错误一路冒到 Send 的返回值上。
//
// 只在 splitOutbound 内报错是不够的：Send 若吞掉它，agent 层
// 仍然会认为「发送成功」并把这条回复写进库。
func TestSendPropagatesSplitError(t *testing.T) {
	sender, cap := newSenderForTest(t)

	_, err := sender.Send(context.Background(), "group", "group-1",
		[]domain.Segment{domain.Text("正文"), {Type: domain.SegmentVoice}},
		"", domain.Reference{})
	if err == nil {
		t.Fatal("含不支持段的发送应报错")
	}
	// 报错发生在拆分阶段，一条请求也不该发出去。
	if bodies := cap.snapshot(); len(bodies) != 0 {
		t.Errorf("拆分失败时不该发出任何请求，实际 %d 条", len(bodies))
	}
}

// TestDetectImageExt 验证图片格式识别。
func TestDetectImageExt(t *testing.T) {
	cases := []struct {
		data []byte
		want string
	}{
		{[]byte{0xFF, 0xD8, 0xFF, 0xE0}, "jpg"},
		{[]byte("\x89PNG\r\n\x1a\n"), "png"},
		{[]byte("GIF89a"), "gif"},
		{[]byte("RIFF0000WEBP"), "webp"},
		{[]byte("BM1234"), "bmp"},
		{[]byte("not-an-image"), ""},
	}

	for _, c := range cases {
		if got := detectImageExt(c.data); got != c.want {
			t.Errorf("detectImageExt(%q) = %q，期望 %q", c.data, got, c.want)
		}
	}
}

// TestPassiveWindowGroup 验证群聊被动窗口。
func TestPassiveWindowGroup(t *testing.T) {
	pt := newPassiveTracker()
	now := timeNow()
	pt.RecordInbound("group", "g1", "msg-1", now)

	// 群聊最多 5 条。
	for i := 1; i <= 5; i++ {
		msgID, seq, ok := pt.Claim("group", "g1", "msg-1")
		if !ok {
			t.Fatalf("第 %d 次应能占用", i)
		}
		if msgID != "msg-1" {
			t.Errorf("msgID = %q", msgID)
		}
		if seq != i {
			t.Errorf("seq = %d，期望 %d", seq, i)
		}
	}

	// 第 6 次应失败。
	if _, _, ok := pt.Claim("group", "g1", "msg-1"); ok {
		t.Error("群聊第 6 次应超出限制")
	}
}

// TestPassiveWindowExpired 验证窗口过期。
func TestPassiveWindowExpired(t *testing.T) {
	pt := newPassiveTracker()
	// 记录一个 10 分钟前的入站消息，群聊窗口是 5 分钟。
	pt.RecordInbound("group", "g1", "old-msg", timeNow().Add(-10*60*1e9))

	if _, _, ok := pt.Claim("group", "g1", "old-msg"); ok {
		t.Error("过期消息不应能占用被动窗口")
	}
}

// TestPassiveWindowNoInbound 验证无入站记录时失败。
func TestPassiveWindowNoInbound(t *testing.T) {
	pt := newPassiveTracker()
	if _, _, ok := pt.Claim("group", "unknown", ""); ok {
		t.Error("没有入站记录时不应能占用")
	}
}

// TestIsAllDigits 验证数字判断。
func TestIsAllDigits(t *testing.T) {
	cases := map[string]bool{
		"123456": true,
		"abc123": false,
		"":       false,
		"12a":    false,
		"000":    true,
	}
	for in, want := range cases {
		if got := isAllDigits(in); got != want {
			t.Errorf("isAllDigits(%q) = %v，期望 %v", in, got, want)
		}
	}
}

// TestLooseIntHandlesStringAndNumber 防：block_size / index 被下发成
// 字符串时整条上传链路失败。
//
// 真实现象（logs/oh-my-qqbot.log）：
//
//	发送表情包失败: 图片预上传失败: 解析 QQ 接口响应失败
//	  /v2/users/xxx/upload_prepare: json: cannot unmarshal string
//	  into Go struct field .block_size of type int
//
// 后果是表情包与图片根本发不出去，而日志里只有一句「预上传失败」。
func TestLooseIntHandlesStringAndNumber(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want int
	}{
		{"数字", float64(1024), 1024},
		{"字符串", "1024", 1024},
		{"带空白的字符串", " 1024 ", 1024},
		{"int", 512, 512},
		{"nil", nil, 0},
		{"空串", "", 0},
		{"非数字串", "abc", 0},
		{"布尔true", true, 1},
		{"布尔false", false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := looseInt(c.in); got != c.want {
				t.Errorf("looseInt(%v) = %d，期望 %d", c.in, got, c.want)
			}
		})
	}
}

// TestLooseStringHandlesNumber 是上一条的对称情形（attachments[].size）。
func TestLooseStringHandlesNumber(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{float64(4321), "4321"},
		{"4321", "4321"},
		{nil, ""},
		{true, "true"},
	}
	for _, c := range cases {
		if got := looseString(c.in); got != c.want {
			t.Errorf("looseString(%v) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestDecodeUsesLocalTimeNotPlatformTimestamp 防：时间线倒挂。
//
// 库里数据 + 日志对比（真实证据）：
//
//	日志收到 14:47:42  库里记录 14:49:19  偏差 +97s
//	日志收到 16:50:50  库里记录 16:52:26  偏差 +96s
//
// 原因是入站用了平台 timestamp（比本机晚 96 秒），而出站用本机 time.Now()。
// 两者混在一起排序，用户先发的表情包会排在机器人后发的回复**后面**。
// 现在统一用本机接收时间。
func TestDecodeUsesLocalTimeNotPlatformTimestamp(t *testing.T) {
	// 平台时间戳刻意给一个明显的过去时间，如果代码还在读它就会暴露。
	payload := `{
		"id": "msg-time",
		"content": "你好",
		"group_openid": "group-abc",
		"author": {"member_openid": "user-1", "username": "小明"},
		"timestamp": "2020-01-01T00:00:00Z"
	}`

	before := time.Now()
	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	after := time.Now()
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}

	ts := got.Message.ReceivedAt
	if ts.Before(before.Add(-time.Second)) || ts.After(after.Add(time.Second)) {
		t.Errorf("ReceivedAt = %v，应为本机当前时间（%v ~ %v），不是平台时间戳",
			ts, before, after)
	}
}

// decodeRaw 是引用相关测试的公共辅助：把一段 JSON 当成事件 payload 解码。
func decodeRaw(t *testing.T, eventType, payload, accountID string) *domain.Message {
	t.Helper()
	res, err := Decode(eventType, json.RawMessage(payload), accountID, []string{"木木"})
	if err != nil {
		t.Fatalf("Decode 失败: %v", err)
	}
	return res.Message
}

// TestDecodeQuoteWithText 验证「带字引用」解析出引用段与被引用正文。
//
// 报文取自真实抓包（bot/qq-probe/captures/run-20261001-214147），
// 只把中文乱码还原、去掉了脱敏的 auth_token。
func TestDecodeQuoteWithText(t *testing.T) {
	payload := `{
		"id": "ROBOT1.0_quote",
		"content": " 这条信息引用了上一条消息",
		"group_openid": "G1",
		"author": {"id": "U1", "member_openid": "U1", "username": "犭者"},
		"message_scene": {"ext": [
			"ref_msg_idx=REFIDX_target",
			"msg_idx=REFIDX_self",
			"auth_token=t"
		], "source": "default"},
		"message_type": 103,
		"msg_elements": [
			{"content": "这是一条即将被引用的信息", "message_type": 103, "msg_idx": "REFIDX_target"}
		],
		"parallel_message": {"msg_nodes": [{"content": "这是一条即将被引用的信息", "message_type": 0}]}
	}`

	msg := decodeRaw(t, GroupMessageEvent, payload, "7246569821734997014")

	// 正文只该是用户本轮输入，不能混进被引用内容。
	if msg.PlainText != "这条信息引用了上一条消息" {
		t.Errorf("PlainText = %q，不该包含被引用内容", msg.PlainText)
	}
	// 引用段必须排在首位（对齐 uni_message_sender.py:301 的 insert(0, …)）。
	if len(msg.Segments) == 0 || msg.Segments[0].Type != domain.SegmentReply {
		t.Fatalf("首段应为 reply，实际 %+v", msg.Segments)
	}
	if got := msg.Segments[0].MessageID; got != "REFIDX_target" {
		t.Errorf("引用段 MessageID = %q，期望 REFIDX_target", got)
	}
	if got := msg.Additional[domain.AdditionalQuotedText]; got != "这是一条即将被引用的信息" {
		t.Errorf("quoted_text = %q", got)
	}
	if got := msg.Additional[domain.AdditionalRefMsgIdx]; got != "REFIDX_target" {
		t.Errorf("ref_msg_idx = %q", got)
	}
	if got := msg.RefMsgIdx; got != "REFIDX_self" {
		t.Errorf("RefMsgIdx = %q，期望 REFIDX_self", got)
	}
}

// TestDecodeQuoteWithoutText 守最严重的那条回归：
// 只引用、不打字时，被引用的旧消息**不能**被当成用户这轮说的话。
//
// 旧实现的 extractContent 在顶层 content 为空时回落到 msg_elements，
// 于是别人历史上说的那句直接变成「当前用户说的」。错误归因不报任何错。
func TestDecodeQuoteWithoutText(t *testing.T) {
	payload := `{
		"id": "ROBOT1.0_quote_only",
		"content": "",
		"group_openid": "G1",
		"author": {"id": "U1", "username": "犭者"},
		"message_scene": {"ext": ["ref_msg_idx=REFIDX_target", "msg_idx=REFIDX_self"]},
		"message_type": 103,
		"msg_elements": [{"content": "别人以前说的话", "message_type": 103, "msg_idx": "REFIDX_target"}]
	}`

	msg := decodeRaw(t, GroupMessageEvent, payload, "7246569821734997014")

	if msg.PlainText != "" {
		t.Errorf("PlainText = %q，被引用内容绝不能变成用户发言", msg.PlainText)
	}
	if got := msg.Additional[domain.AdditionalQuotedText]; got != "别人以前说的话" {
		t.Errorf("被引正文应进 quoted_text，实际 %q", got)
	}
	// 整条消息不能因为「正文为空」被丢弃。
	if len(msg.Segments) != 1 || msg.Segments[0].Type != domain.SegmentReply {
		t.Fatalf("应只剩一个 reply 段，实际 %+v", msg.Segments)
	}
}

// TestDecodeQuoteMediaUsesParallelMessage 验证媒体类引用靠 parallel_message 取正文。
//
// 实测：引用图片/语音/文件时 msg_elements[].content 是空串，
// 可读占位只在 parallel_message.msg_nodes 里。
func TestDecodeQuoteMediaUsesParallelMessage(t *testing.T) {
	payload := `{
		"id": "ROBOT1.0_quote_media",
		"content": "这个图好看",
		"group_openid": "G1",
		"author": {"id": "U1", "username": "犭者"},
		"message_scene": {"ext": ["ref_msg_idx=REFIDX_img", "msg_idx=REFIDX_self"]},
		"message_type": 103,
		"msg_elements": [{
			"content": "", "message_type": 103, "msg_idx": "REFIDX_img",
			"attachments": [{"content_type": "image/jpeg", "filename": "a.jpg", "size": "86029", "url": "https://x/a.jpg"}]
		}],
		"parallel_message": {"msg_nodes": [{"content": "[图片]", "message_type": 7}]}
	}`

	msg := decodeRaw(t, GroupMessageEvent, payload, "7246569821734997014")

	if got := msg.Additional[domain.AdditionalQuotedText]; got != "[图片]" {
		t.Errorf("quoted_text = %q，期望从 parallel_message 取到 [图片]", got)
	}
	if msg.PlainText != "这个图好看" {
		t.Errorf("PlainText = %q", msg.PlainText)
	}
}

// TestDecodeQuoteChatRecord 验证引用聊天记录（TMP_ 键空间）。
//
// 这类引用的 msg_elements[0].msg_idx 为 null，只能靠 ref_msg_idx 认出这是引用。
func TestDecodeQuoteChatRecord(t *testing.T) {
	payload := `{
		"id": "ROBOT1.0_quote_fwd",
		"content": "看这个",
		"group_openid": "G1",
		"author": {"id": "U1", "username": "犭者"},
		"message_scene": {"ext": ["ref_msg_idx=TMP_f01d7008-df53-42f0-840e-7d9a6ffc60b4", "msg_idx=REFIDX_self"]},
		"message_type": 103,
		"msg_elements": [{"content": "=== 消息 1 ===\n[消息内容] 合并信息测试"}]
	}`

	msg := decodeRaw(t, GroupMessageEvent, payload, "7246569821734997014")

	if len(msg.Segments) == 0 || msg.Segments[0].Type != domain.SegmentReply {
		t.Fatalf("聊天记录引用同样要产出 reply 段，实际 %+v", msg.Segments)
	}
	if got := msg.Segments[0].MessageID; got != "TMP_f01d7008-df53-42f0-840e-7d9a6ffc60b4" {
		t.Errorf("引用段 MessageID = %q", got)
	}
}

// TestDecodeNonQuoteKeepsMsgElementsFallback 守「修 bug 不能过头」：
// 非引用消息（message_type=0）仍然要走 msg_elements 正文兜底。
func TestDecodeNonQuoteKeepsMsgElementsFallback(t *testing.T) {
	payload := `{
		"id": "ROBOT1.0_plain",
		"content": "",
		"group_openid": "G1",
		"author": {"id": "U1", "username": "犭者"},
		"message_type": 0,
		"msg_elements": [{"content": "文本在元素里"}]
	}`

	msg := decodeRaw(t, GroupMessageEvent, payload, "7246569821734997014")
	if msg.PlainText != "文本在元素里" {
		t.Errorf("PlainText = %q，非引用消息仍应吃 msg_elements 兜底", msg.PlainText)
	}
	if len(msg.Segments) != 1 || msg.Segments[0].Type != domain.SegmentText {
		t.Errorf("不该产出 reply 段，实际 %+v", msg.Segments)
	}
}

// TestDecodeMentionIsYou 守全量群模式下 @ 判定失效的回归。
//
// 实测 mentions[].id 是 openid 形态（E4E7B42E…），与 READY 下发的
// 19 位纯数字 self_id 永远不相等。只比 id 的实现在全量群消息模式下
// is_at 恒为 false（旧日志：96 条群消息、40 条带 @、at=true 零命中）。
func TestDecodeMentionIsYou(t *testing.T) {
	payload := `{
		"id": "ROBOT1.0_at",
		"content": " 在吗",
		"group_openid": "G1",
		"author": {"id": "U1", "member_openid": "U1", "username": "犭者"},
		"mentions": [{"bot": true, "id": "E4E7B42EBF5C7495156FC910340C576B", "is_you": true, "username": "木木"}]
	}`

	msg := decodeRaw(t, GroupMessageEvent, payload, "7246569821734997014")
	if !msg.IsAt {
		t.Error("is_you=true 时应判定为 @ 了机器人")
	}

	// is_you=false 的其他机器人不能被误判成 @ 自己。
	payload = strings.Replace(payload, `"is_you": true`, `"is_you": false`, 1)
	msg = decodeRaw(t, GroupMessageEvent, payload, "7246569821734997014")
	if msg.IsAt {
		t.Error("is_you=false 不该判定为 @ 了机器人")
	}
}

// TestMessageSceneExtValue 验证 ext 是 "key=value" 数组、value 里可能带 '='。
func TestMessageSceneExtValue(t *testing.T) {
	ext := []string{"msg_idx=REFIDX_a+b/c==", "ref_msg_idx=TMP_x", "auth_token=t"}
	if got := messageSceneExtValue(ext, "msg_idx"); got != "REFIDX_a+b/c==" {
		t.Errorf("msg_idx = %q，value 里的 '=' 不能被截断", got)
	}
	if got := messageSceneExtValue(ext, "ref_msg_idx"); got != "TMP_x" {
		t.Errorf("ref_msg_idx = %q", got)
	}
	if got := messageSceneExtValue(ext, "没有这个键"); got != "" {
		t.Errorf("不存在的键应返回空串，实际 %q", got)
	}
	if got := messageSceneExtValue(nil, "msg_idx"); got != "" {
		t.Errorf("nil 应返回空串，实际 %q", got)
	}
	// 键名必须整段匹配，不能是前缀匹配（msg_idx 不该命中 ref_msg_idx 的后缀）。
	if got := messageSceneExtValue([]string{"ref_msg_idx=X"}, "msg_idx"); got != "" {
		t.Errorf("不该前缀/后缀误匹配，实际 %q", got)
	}
}

// TestQuotedImageSegments 验证从引用预览里收集图片。
//
// 对应参考实现 quoted_media.py 的核心行为。用户引用一张图问「这是谁」时，
// 只有把图真的下载给模型看才答得出来 —— 光有 [图片] 占位是不够的。
func TestQuotedImageSegments(t *testing.T) {
	segments := quotedImageSegments(&messagePayload{
		MsgElements: []json.RawMessage{
			json.RawMessage(`{
				"message_type": 103,
				"content": "",
				"attachments": [{"content_type": "image/jpeg", "url": "https://x/a.jpg"}]
			}`),
		},
	}, maxQuotedImages)

	if len(segments) != 1 {
		t.Fatalf("收集到 %d 个图片段, 期望 1", len(segments))
	}
	if segments[0].Type != domain.SegmentImage {
		t.Errorf("段类型 = %q, 期望 image", segments[0].Type)
	}
	if segments[0].URL != "https://x/a.jpg" {
		t.Errorf("URL = %q", segments[0].URL)
	}
}

// TestQuotedImageSkipsForwardRecord 验证 102（合并转发的聊天记录）不展开。
//
// 这条防的是一次入站把几十条历史消息的附件全拉下来。
// 参考实现 quoted_media.py:32 明确 `if kind == "102": continue`。
func TestQuotedImageSkipsForwardRecord(t *testing.T) {
	segments := quotedImageSegments(&messagePayload{
		MsgElements: []json.RawMessage{
			json.RawMessage(`{
				"message_type": 102,
				"attachments": [{"content_type": "image/jpeg", "url": "https://x/forward.jpg"}],
				"msg_elements": [{
					"message_type": 103,
					"attachments": [{"content_type": "image/jpeg", "url": "https://x/nested.jpg"}]
				}]
			}`),
		},
	}, maxQuotedImages)

	if len(segments) != 0 {
		t.Fatalf("合并转发不该展开，却收集到 %d 个：%+v", len(segments), segments)
	}
}

// TestQuotedImageOnlyInsideQuote 验证只认 103 及其子孙。
//
// 普通元素（非引用）带图时不该被抓 —— 那些图本来就是当前消息自己的，
// 已经由 buildAttachmentSegments 处理过，重复收集会让模型看到两张一样的图。
func TestQuotedImageOnlyInsideQuote(t *testing.T) {
	segments := quotedImageSegments(&messagePayload{
		MessageType: json.RawMessage(`0`),
		MsgElements: []json.RawMessage{
			json.RawMessage(`{
				"message_type": 0,
				"attachments": [{"content_type": "image/jpeg", "url": "https://x/own.jpg"}]
			}`),
		},
	}, maxQuotedImages)

	if len(segments) != 0 {
		t.Fatalf("非引用元素的图不该被收集，却收到 %d 个：%+v", len(segments), segments)
	}
}

// TestQuotedImageDeduplicatesByURL 验证同一 URL 只收一次。
func TestQuotedImageDeduplicatesByURL(t *testing.T) {
	same := `{"content_type": "image/jpeg", "url": "https://x/same.jpg"}`
	segments := quotedImageSegments(&messagePayload{
		MsgElements: []json.RawMessage{
			json.RawMessage(`{"message_type": 103, "attachments": [` + same + `,` + same + `]}`),
		},
	}, maxQuotedImages)

	if len(segments) != 1 {
		t.Fatalf("同一 URL 应去重成 1 个，实际 %d 个", len(segments))
	}
}

// TestQuotedImageRespectsLimit 验证图片数量上限。
func TestQuotedImageRespectsLimit(t *testing.T) {
	var atts []string
	for i := 0; i < 10; i++ {
		atts = append(atts, `{"content_type": "image/jpeg", "url": "https://x/`+string(rune('a'+i))+`.jpg"}`)
	}
	payload := `{"message_type": 103, "attachments": [` + strings.Join(atts, ",") + `]}`

	segments := quotedImageSegments(&messagePayload{
		MsgElements: []json.RawMessage{json.RawMessage(payload)},
	}, maxQuotedImages)

	if len(segments) > maxQuotedImages {
		t.Fatalf("收集了 %d 个，超过上限 %d", len(segments), maxQuotedImages)
	}
	if len(segments) != maxQuotedImages {
		t.Errorf("收集了 %d 个，期望正好 %d", len(segments), maxQuotedImages)
	}
}

// TestQuotedImageSkipsNonImage 验证只收图片，语音/文件不收。
func TestQuotedImageSkipsNonImage(t *testing.T) {
	segments := quotedImageSegments(&messagePayload{
		MsgElements: []json.RawMessage{
			json.RawMessage(`{
				"message_type": 103,
				"attachments": [
					{"content_type": "voice", "voice_wav_url": "https://x/v.wav"},
					{"content_type": "file", "filename": "a.pdf", "url": "https://x/a.pdf"},
					{"content_type": "image/png", "url": "https://x/ok.png"}
				]
			}`),
		},
	}, maxQuotedImages)

	if len(segments) != 1 {
		t.Fatalf("只该收到 1 张图，实际 %d 个：%+v", len(segments), segments)
	}
	if segments[0].URL != "https://x/ok.png" {
		t.Errorf("URL = %q", segments[0].URL)
	}
}

// TestQuotedImagesDoNotPollutePlainText 守「引用图不进正文」。
//
// 我们第一版把引用图片段 append 进 msg.Segments，结果 BuildPlainText
// 把它们渲染成占位，正文变成：
//
//	"这个图好看 [以下图片来自引用消息] [图片] [引用图片结束]"
//
// 后果不只是难看：模型会把「引用消息里的图」当成「当前消息里的图」，
// 下游多模态判定也会误判当前消息带图。
func TestQuotedImagesDoNotPollutePlainText(t *testing.T) {
	payload := `{
		"id": "ROBOT1.0_q",
		"content": "这个图好看",
		"group_openid": "G1",
		"author": {"id": "U1", "username": "犭者"},
		"message_scene": {"ext": ["ref_msg_idx=REFIDX_img", "msg_idx=REFIDX_self"]},
		"message_type": 103,
		"msg_elements": [{
			"content": "", "message_type": 103, "msg_idx": "REFIDX_img",
			"attachments": [{"content_type": "image/jpeg", "url": "https://grouppro.grouppro.qq.com/a.jpg"}]
		}],
		"parallel_message": {"msg_nodes": [{"content": "[图片]", "message_type": 7}]}
	}`

	raw := json.RawMessage(payload)
	result, err := Decode(GroupMessageEvent, raw, "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}

	if result.Message.PlainText != "这个图好看" {
		t.Errorf("正文被引用图污染了：%q", result.Message.PlainText)
	}
	// 但引用图要收集到，供上层下载。
	if len(result.QuotedImages) != 1 {
		t.Fatalf("应收集到 1 张引用图，实际 %d 张", len(result.QuotedImages))
	}
	if result.QuotedImages[0].URL != "https://grouppro.grouppro.qq.com/a.jpg" {
		t.Errorf("引用图 URL = %q", result.QuotedImages[0].URL)
	}
}

// TestDecodeGroupMemberNickname 守「群名片终于有值了」。
//
// 1.4.6 之前 QQ 官方不下发群内昵称，AGENTS 第 8 条因此写着
// 「user_cardname 恒为空，group_card 属性会缺失」—— 现在已经不成立。
// 参考实现 codec.py:133-135 在群聊时读 author.member_nickname。
//
// 为什么重要：群里大家改群名片很常见，用全局昵称称呼人会显得格格不入。
// 这个字段曾经在 internal/qq 里零赋值（全仓 grep 只命中 domain/store/web），
// 也就是说渲染侧早就写好了 group_card，但永远拿不到数据。
func TestDecodeGroupMemberNickname(t *testing.T) {
	payload := `{
		"id": "m-card",
		"content": "在吗",
		"group_openid": "G1",
		"author": {
			"member_openid": "U1",
			"username": "小明",
			"member_nickname": "被窝里的土豆"
		}
	}`

	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}

	if got.Message.UserCardName != "被窝里的土豆" {
		t.Errorf("UserCardName = %q, 期望「被窝里的土豆」（群名片）",
			got.Message.UserCardName)
	}
	// UserName 仍是全局昵称，两者不能混。
	if got.Message.UserName != "小明" {
		t.Errorf("UserName = %q, 期望「小明」（全局昵称不该被群名片覆盖）",
			got.Message.UserName)
	}
}

// TestDecodePrivateHasNoCardName 守「私聊不写群名片」。
//
// 对齐参考实现：只在 is_group 时取 member_nickname。
// 私聊硬塞会让 Planner 消息里出现语义错误的 group_card 属性。
func TestDecodePrivateHasNoCardName(t *testing.T) {
	payload := `{
		"id": "m-card-p",
		"content": "在吗",
		"author": {
			"user_openid": "U1",
			"username": "小明",
			"member_nickname": "不该出现在私聊"
		}
	}`

	got, err := Decode(C2CMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}

	if got.Message.UserCardName != "" {
		t.Errorf("私聊不该有群名片，实际 = %q", got.Message.UserCardName)
	}
}

// TestDecodeGroupWithoutCardName 守「没有 member_nickname 时留空」。
//
// 不能退回到全局昵称：那样渲染侧会输出 group_card="小明"，
// 而它和 user="小明" 重复，模型会以为是两个人。
func TestDecodeGroupWithoutCardName(t *testing.T) {
	payload := `{
		"id": "m-card2",
		"content": "在吗",
		"group_openid": "G1",
		"author": {"member_openid": "U1", "username": "小明"}
	}`

	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}

	if got.Message.UserCardName != "" {
		t.Errorf("没有 member_nickname 时应留空，实际 = %q", got.Message.UserCardName)
	}
}

// TestDecodeMentionByAlias 守「别名参与提及判定」。
//
// 参考实现 scenes/mentions.py:26 是 `keywords = [nickname] + alias_names`。
// 只比 nickname 的后果很隐蔽：配置里 bot.alias_names 能填、界面上能改、
// cfgaudit 也查不出问题（字段确实被读了），但别人用小名叫机器人时
// 它完全没反应 —— 属于「代码看起来完整，只是永远用不上」那一类。
func TestDecodeMentionByAlias(t *testing.T) {
	payload := `{
		"id": "m-alias",
		"content": "小木你在干嘛",
		"group_openid": "G1",
		"author": {"member_openid": "U1", "username": "小明"}
	}`

	// 只有别名命中，主名字「木木」不在文本里。
	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木", "小木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if !got.Message.IsMentioned {
		t.Errorf("文本含别名「小木」时应判定为提及")
	}

	// 对照组：不给别名时不能命中，证明判定真的读了别名列表。
	plain, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if plain.Message.IsMentioned {
		t.Errorf("没配别名时不该凭空命中：IsMentioned 实际 = true")
	}
}

// TestDecodeMentionMatchesPrimaryName 守主名字仍然有效（别改坏了）。
func TestDecodeMentionMatchesPrimaryName(t *testing.T) {
	payload := `{
		"id": "m-name",
		"content": "木木在吗",
		"group_openid": "G1",
		"author": {"member_openid": "U1", "username": "小明"}
	}`

	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木", "小木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if !got.Message.IsMentioned {
		t.Errorf("文本含主名字时应判定为提及")
	}
}

// TestDecodeMarksOtherBot 守「别的机器人消息要标记出来」。
//
// 1.4.6 起事件里下发 author.bot。不过滤的后果不是「偶尔多回一句」，
// 而是两个机器人互相回下去 —— 双方都看见对方的消息、都判断该回、
// 都不知道对方是机器人。
func TestDecodeMarksOtherBot(t *testing.T) {
	payload := `{
		"id": "m-bot",
		"content": "我是另一个机器人",
		"group_openid": "G1",
		"author": {"member_openid": "B2", "username": "别的机器人", "bot": true}
	}`

	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if !got.Message.IsBot {
		t.Error("author.bot=true 的消息应标记 IsBot")
	}
	// 它不是自己。
	if got.Message.IsSelf {
		t.Error("别的机器人不该被标成 IsSelf")
	}
}

// TestDecodeHumanNotMarkedAsBot 守「真人不被误标」。
//
// 字段缺失时留 false：宁可与别的机器人对话，
// 也不要因为字段缺失把真人当机器人过滤掉。
func TestDecodeHumanNotMarkedAsBot(t *testing.T) {
	payload := `{
		"id": "m-human",
		"content": "我是真人",
		"group_openid": "G1",
		"author": {"member_openid": "U1", "username": "小明"}
	}`

	got, err := Decode(GroupMessageEvent, json.RawMessage(payload), "bot-openid", []string{"木木"})
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if got.Message.IsBot {
		t.Error("没有 author.bot 时不该标记 IsBot")
	}
}
