package mock_test

// 「改 response.protect_kaomoji 之后下一轮真的按新值切分」的端到端验证。
//
// 为什么这条测试存在：protect_kaomoji / overflow_return_all 这两个配置项
// 是从「写死 false」改成「读配置」的（internal/agent/runtime.go 的
// SplitConfig 构造点）。这类改动最典型的坏法就是「配置项在界面上能改、
// 也写进了 toml，但代码里读的仍是常量」—— 没有任何报错，只有回复被切得
// 七零八落。所以要有一条测试比较「改之前」与「改之后」的实际出站文本，
// 而不是只断言 config.Store 里的值变了（那只能证明配置保存成功）。

import (
	"strings"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/mock"
)

// kaomojiReply 是模拟 Replyer 的正文。
//
// 长度和颜文字位置是刻意挑的（共 19 个 rune，颜文字落在第 9~15 个 rune）：
// MaxLength = 12 时硬切点正好落进颜文字内部，于是
//
//	关闭保护 → 第一条结尾是「（｡･ω」，有左括号没有右括号
//	开启保护 → 颜文字整体被挪到下一段，两条的括号都是成对的
//
// 因为要切出多条，所以长度必须超过 MaxLength；因为要让切点落在颜文字
// 内部，所以前缀「今天天气真不错啊」不能改短。
const kaomojiReply = "今天天气真不错啊（｡･ω･｡）然后呢。"

// TestConfigUpdateAffectsKaomojiProtection 守「protect_kaomoji 改完下一轮就生效」。
func TestConfigUpdateAffectsKaomojiProtection(t *testing.T) {
	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: func(cfg *config.Config) {
			// 分割参数调到「一定会切」：单条 12 字、一条只放一句、最多 5 条。
			cfg.Response.EnableSplit = true
			cfg.Response.MaxLength = 12
			cfg.Response.MaxSentenceNum = 1
			cfg.Response.MaxSplitNum = 5
			// typing_speed = 0 关闭条间延迟，否则每条要等几百毫秒到几秒，
			// 这条测试会慢到几十秒。
			cfg.Response.TypingSpeed = 0
			// 第一轮刻意关闭颜文字保护：要看到「真的会被劈开」，
			// 否则第二轮「没劈开」可能只是文本本来就不会劈。
			cfg.Response.ProtectKaomoji = false
		},
		Planner: func(req *mock.RecordedRequest, _ int) *mock.Reply {
			return mock.ToolReply("reply",
				`{"msg_id":"`+extractMsgID(t, req)+`","chat_anlyze":"回应"}`)
		},
		Replyer: func(_ *mock.RecordedRequest, _ int) *mock.Reply {
			return mock.TextReply(kaomojiReply)
		},
	})

	// ---- 第一轮：保护关闭，颜文字必须被劈开 ----
	h.SendMessage("你好", true)
	first := h.WaitForSendCount(2, 10*time.Second)
	firstCount := len(first)

	var broken string
	for _, text := range first {
		if hasUnbalancedParen(text) {
			broken = text
			break
		}
	}
	if broken == "" {
		t.Fatalf("ProtectKaomoji=false 时颜文字没有被劈开，出站文本=%q；"+
			"说明分割参数没生效或文本不再超长，这条测试失去意义", first)
	}

	// ---- 改配置：走生产同一条 Store.Update 路径（校验 + OnSave + 换快照） ----
	h.Update(func(c *config.Config) {
		c.Response.ProtectKaomoji = true
	})

	// ---- 第二轮：保护开启，新出站文本里不允许出现不成对的括号 ----
	h.SendMessage("再聊一句", true)
	// 恰好再来两条（开启保护后颜文字整体挪到第二段，仍然是 2 条）。
	all := h.WaitForSendCount(firstCount+2, 10*time.Second)
	second := all[firstCount:]

	for _, text := range second {
		if hasUnbalancedParen(text) {
			t.Errorf("改 protect_kaomoji=true 后仍然劈开了颜文字：%q（全部新出站=%q）",
				text, second)
		}
	}
	// 反向确认第二轮确实读了新配置：开启保护后第一条只剩前缀，
	// 颜文字应该整段出现在后续某条里。
	joined := strings.Join(second, "")
	if !strings.Contains(joined, "（｡･ω･｡）") {
		t.Errorf("新出站文本里找不到完整颜文字，实际=%q", second)
	}
}

// hasUnbalancedParen 判断文本里有「有左括号无右括号」或「有右括号无左括号」。
//
// 只数两种全角括号就够：本用例的颜文字用的是全角 （）。
// 全角/半角混用也算不成对（( 配 ）同样是视觉上的断口）。
func hasUnbalancedParen(s string) bool {
	left := strings.Count(s, "（") + strings.Count(s, "(")
	right := strings.Count(s, "）") + strings.Count(s, ")")
	return left != right
}
