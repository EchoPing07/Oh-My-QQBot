package web

// 头像从 QQ 适配器流到 WebUI 的回归。
//
// 链路：internal/qq 写 additional["avatar_url"]（见 qq/avatar_test.go）
// → 落库（additional 是已有列） → /api/messages 透出 messageRow.Avatar
// → app.js 的 renderAvatar(name, isBot, src) 显示图片。
//
// 这一层必须单独测：additional 里的键名是跨包的字符串契约
// （domain.AdditionalAvatarURL），任何一侧笔误都表现为
// 「头像永远是首字」，不报错、不影响任何逻辑分支。

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// TestMessagesReturnsAvatar 守 /api/messages 把头透出来。
func TestMessagesReturnsAvatar(t *testing.T) {
	env := newTestEnv(t, envOptions{})
	seedData(t, env.db)
	env.loginOK()

	const avatar = "https://q.qlogo.cn/qqapp/102012345/E4E7B42E8A1B/100"
	ctx := context.Background()
	m := &domain.Message{
		ID:         "avatar-msg",
		SessionID:  groupSessionID,
		MessageID:  "pm-avatar-1",
		Platform:   "qq",
		UserID:     "u1",
		UserName:   "小明",
		IsGroup:    true,
		Segments:   []domain.Segment{domain.Text("你好")},
		PlainText:  "你好",
		ReceivedAt: time.Now(),
		Additional: map[string]string{domain.AdditionalAvatarURL: avatar},
	}
	if err := env.db.Messages().Save(ctx, m); err != nil {
		t.Fatalf("播种失败: %v", err)
	}

	resp, body := env.do(http.MethodGet, "/api/messages?session_id="+groupSessionID+"&limit=50", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，响应: %s", resp.StatusCode, body)
	}

	var out struct {
		Messages []messageRow `json:"messages"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("解析失败: %v", err)
	}

	var found *messageRow
	for i := range out.Messages {
		if out.Messages[i].ID == "pm-avatar-1" {
			found = &out.Messages[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("没找到刚写入的消息，响应: %s", body)
	}
	if found.Avatar != avatar {
		t.Errorf("avatar = %q，期望 %q（additional 里的头像没透出来）", found.Avatar, avatar)
	}

	// JSON 里必须真的有这个字段名：前端读的是 m.avatar。
	if !strings.Contains(string(body), `"avatar":"`+avatar+`"`) {
		t.Errorf("响应里缺 avatar 字段（前端读 m.avatar 会恒 undefined）：%s", body)
	}
}

// TestMessagesOmitsAvatarWhenAbsent 守对照组：没有头像时不留垃圾值。
//
// 返回空串而不是 null 或占位地址：前端 `if (!src)` 直接退回首字，
// 而假地址会让每条消息都多一次失败的图片请求。
func TestMessagesOmitsAvatarWhenAbsent(t *testing.T) {
	env := newTestEnv(t, envOptions{})
	seedData(t, env.db)
	env.loginOK()

	ctx := context.Background()
	m := &domain.Message{
		ID:         "no-avatar-msg",
		SessionID:  groupSessionID,
		MessageID:  "pm-no-avatar",
		Platform:   "qq",
		UserID:     "u1",
		UserName:   "小明",
		IsGroup:    true,
		Segments:   []domain.Segment{domain.Text("你好")},
		PlainText:  "你好",
		ReceivedAt: time.Now(),
	}
	if err := env.db.Messages().Save(ctx, m); err != nil {
		t.Fatalf("播种失败: %v", err)
	}

	_, body := env.do(http.MethodGet, "/api/messages?session_id="+groupSessionID+"&limit=50", "")

	var out struct {
		Messages []messageRow `json:"messages"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	for i := range out.Messages {
		if out.Messages[i].ID != "pm-no-avatar" {
			continue
		}
		if out.Messages[i].Avatar != "" {
			t.Errorf("没有头像时不该有值，实际 %q", out.Messages[i].Avatar)
		}
		return
	}
	t.Fatalf("没找到刚写入的消息，响应: %s", body)
}

// TestAvatarSurvivesDatabaseRoundTrip 守「重启后头像还在」。
//
// additional 是落库 JSON 列。如果它没被写进 messageColumns 的查询清单，
// 读回来就是 nil，表现是「重启后头像全没了」——
// 这正是 AGENTS 第 74 条那类「扫描一个结构体时某字段永远不被赋值」。
func TestAvatarSurvivesDatabaseRoundTrip(t *testing.T) {
	env := newTestEnv(t, envOptions{})

	const avatar = "https://q.qlogo.cn/qqapp/102012345/E4E7B42E8A1B/100"
	ctx := context.Background()
	m := &domain.Message{
		ID:         "roundtrip-avatar",
		SessionID:  groupSessionID,
		MessageID:  "pm-roundtrip",
		Platform:   "qq",
		UserID:     "u1",
		UserName:   "小明",
		IsGroup:    true,
		Segments:   []domain.Segment{domain.Text("你好")},
		PlainText:  "你好",
		ReceivedAt: time.Now(),
		Additional: map[string]string{domain.AdditionalAvatarURL: avatar},
	}
	if err := env.db.Messages().Save(ctx, m); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	got, err := env.db.Messages().Recent(ctx, groupSessionID, 10)
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	for _, one := range got {
		if one.ID != "roundtrip-avatar" {
			continue
		}
		if v := one.Additional[domain.AdditionalAvatarURL]; v != avatar {
			t.Fatalf("读回的 avatar = %q，期望 %q（additional 没落库或没扫描）", v, avatar)
		}
		return
	}
	t.Fatalf("没读回刚写入的消息，实际 %d 条", len(got))
}
