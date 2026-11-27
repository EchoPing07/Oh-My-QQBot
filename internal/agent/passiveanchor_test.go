package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/tool"
)

// TestAttachedImagesCarryPassiveAnchor 守「附加图片沿用本轮入站消息的被动额度」。
//
// 参考实现 reply.py:879 给附加图片传 `reply_message=target_message`，
// 并在 :878 的注释里写明理由：「引用上一段只改变显示目标；所有分段
// 仍回复原始入站消息，沿用其被动额度」。
//
// 我们早期这里传的是空串（按 1.3.x 旧语义写的）。后果**不会报错**：
// 消息照样发出去，但那条附件被当成主动消息，白烧一套配额。
// 这类「配额口径悄悄错了」只有断言请求参数才能抓到。
func TestAttachedImagesCarryPassiveAnchor(t *testing.T) {
	db, cfg := openAgentTestDB(t)
	sender := &testSender{nextIDs: []string{"img-msg"}}
	r := newTestRuntime(t, cfg, db)
	r.sender = sender

	img := testPNG(t)
	r.history = []*domain.Message{{
		MessageID:  "anchor-msg",
		UserID:     "u1",
		PlainText:  "[图片]",
		IsGroup:    true,
		ReceivedAt: time.Now(),
		Segments: []domain.Segment{{
			Type:   domain.SegmentImage,
			Binary: img,
		}},
	}}

	ids, err := r.sendAttachedImages(context.Background(), "anchor-msg", []tool.AttachPic{
		{MsgID: "anchor-msg", Index: 0},
	})
	if err != nil {
		t.Fatalf("发送失败: %v", err)
	}
	if len(ids) != 1 {
		t.Fatalf("返回 ID = %v，期望 1 个", ids)
	}
	if len(sender.passiveTos) != 1 {
		t.Fatalf("被动锚点记录 = %v，期望 1 条", sender.passiveTos)
	}
	if sender.passiveTos[0] != "anchor-msg" {
		t.Errorf("附加图片的被动锚点 = %q，期望 %q（传空串会降级成主动消息）",
			sender.passiveTos[0], "anchor-msg")
	}
}

// TestEmojiWithAnchorCarriesPassiveAnchor 守「attach_emoji 表情包也带被动锚点」。
//
// 与上一条同理：表情包也是分段之一，参考实现没有给它开例外。
func TestEmojiWithAnchorCarriesPassiveAnchor(t *testing.T) {
	db, cfg := openAgentTestDB(t)
	sender := &testSender{nextIDs: []string{"emoji-msg"}}
	r := newTestRuntime(t, cfg, db)
	r.sender = sender

	dir := t.TempDir()
	file := filepath.Join(dir, "e.png")
	if err := os.WriteFile(file, testPNG(t), 0o644); err != nil {
		t.Fatalf("写测试文件失败: %v", err)
	}
	if _, err := db.Emojis().Save(context.Background(), &store.Emoji{
		FileHash: "h-anchor", FilePath: file, Description: "开心", CreatedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("写入表情包失败: %v", err)
	}

	if _, err := r.sendEmojiWithAnchor(
		tool.EmojiRef{Hash: "h-anchor", Path: file}, "anchor-msg"); err != nil {
		t.Fatalf("发送失败: %v", err)
	}
	if len(sender.passiveTos) != 1 || sender.passiveTos[0] != "anchor-msg" {
		t.Errorf("表情包被动锚点 = %v，期望 [anchor-msg]", sender.passiveTos)
	}
}

// TestSendEmojiToolsPathHasNoAnchor 守「工具路径仍可用，只是没有锚点」。
//
// send_emoji 工具拿不到本轮入站消息，所以它的锚点必然为空。
// 这不是 bug 而是形态限制 —— 参考实现 1.4.8 已把这个独立工具删掉、
// 能力并入 reply 的 attach_emoji。这里兜住「工具路径别因为
// 加锚点参数而整条挂掉」。
func TestSendEmojiToolsPathHasNoAnchor(t *testing.T) {
	db, cfg := openAgentTestDB(t)
	sender := &testSender{nextIDs: []string{"tool-emoji"}}
	r := newTestRuntime(t, cfg, db)
	r.sender = sender

	dir := t.TempDir()
	file := filepath.Join(dir, "e.png")
	if err := os.WriteFile(file, testPNG(t), 0o644); err != nil {
		t.Fatalf("写测试文件失败: %v", err)
	}
	if _, err := db.Emojis().Save(context.Background(), &store.Emoji{
		FileHash: "h-tool", FilePath: file, Description: "开心", CreatedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("写入表情包失败: %v", err)
	}

	ids, err := r.SendEmoji(tool.EmojiRef{Hash: "h-tool", Path: file})
	if err != nil {
		t.Fatalf("工具路径发送失败: %v", err)
	}
	if len(ids) != 1 {
		t.Errorf("返回 ID = %v", ids)
	}
	if len(sender.passiveTos) != 1 || sender.passiveTos[0] != "" {
		t.Errorf("工具路径的锚点应为空串，实际 %v", sender.passiveTos)
	}
}
