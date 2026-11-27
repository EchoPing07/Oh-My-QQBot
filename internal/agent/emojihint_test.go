package agent

import (
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/prompt"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/tool"
)

func TestEmojiHintProbability(t *testing.T) {
	cfg := config.Default()
	cfg.Bot.Nickname = "木木"

	pm, err := prompt.New("", "zh-CN")
	if err != nil {
		t.Fatal(err)
	}
	b := NewPromptBuilder(config.Wrap(cfg), pm)

	reg := tool.NewRegistry()
	// 注册 reply：它的 schema 带 attach_emoji，emojiHintRule 靠这个判断
	// 「当前有没有表情包发得出去」。
	//
	// 以前这里注册的是 NewSendEmojiTool()。那个工具已按 1.4.8 删除
	// （表情包能力并入 reply 的 attach_emoji），所以能力探测的锚点
	// 也跟着换到 reply 上。
	reg.MustRegister(tool.NewReplyTool(true))

	// 概率 0：永远不出现
	cfg.Emoji.SendProbability = 0
	for i := 0; i < 50; i++ {
		if got := b.emojiHintRule(reg); got != "" {
			t.Fatalf("概率 0 时应始终为空，第 %d 次得到 %q", i, got)
		}
	}

	// 概率 1：每次都出现
	cfg.Emoji.SendProbability = 1
	for i := 0; i < 20; i++ {
		if got := b.emojiHintRule(reg); got == "" {
			t.Fatalf("概率 1 时应始终有内容")
		}
	}

	// 概率 0.5：大致一半（宽松区间，避免偶发失败）
	cfg.Emoji.SendProbability = 0.5
	hits := 0
	const n = 400
	for i := 0; i < n; i++ {
		if b.emojiHintRule(reg) != "" {
			hits++
		}
	}
	if hits < n*3/10 || hits > n*7/10 {
		t.Errorf("概率 0.5 时命中 %d/%d，偏离过大", hits, n)
	}
}
