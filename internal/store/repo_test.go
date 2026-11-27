package store

import (
	"context"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// TestQuotedImagesNotPersisted 守「引用图片二进制不落库」。
//
// 第 24 条的既有约束：图片二进制不能进数据库（base64 会让 200KB 变 267KB
// 文本，而每次恢复上下文都要读回来）。
//
// MessageRepo.Save 用的是显式列清单，QuotedImages 不在其中，所以天然不落库。
// 但「天然」不等于「不会变」—— 将来有人把它加进列清单就会静默膨胀。
// 这条测试直接断言落库后读回来是空的。
func TestQuotedImagesNotPersisted(t *testing.T) {
	db := openTestDB(t)

	msg := &domain.Message{
		ID:        "q1",
		SessionID: "qq:G1:group",
		Platform:  "qq",
		MessageID: "q1",
		UserID:    "U1",
		Segments:  []domain.Segment{domain.Text("看看这张")},
		PlainText: "看看这张",
		QuotedImages: []domain.Segment{{
			Type:   domain.SegmentImage,
			Binary: []byte{0x89, 0x50, 0x4E, 0x47, 1, 2, 3, 4},
			Hash:   "deadbeef",
		}},
	}

	if err := db.Messages().Save(context.Background(), msg); err != nil {
		t.Fatalf("落库失败: %v", err)
	}

	got, err := db.Messages().ByMessageID(context.Background(), "q1")
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if got == nil {
		t.Fatal("读不回刚存的消息")
	}
	if len(got.QuotedImages) != 0 {
		t.Fatalf("引用图片不该落库，读回 %d 段", len(got.QuotedImages))
	}
	// 正文不受影响。
	if got.PlainText != "看看这张" {
		t.Errorf("正文 = %q", got.PlainText)
	}
}
