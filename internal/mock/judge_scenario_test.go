package mock_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/mock"
)

// TestActionJudgeCompletesMissingReply 是「Planner 有正文无工具调用」的端到端回归。
//
// 这是参考实现 1.4.4 修的那个 bug：
//
//	Planner 写出了想说的话，但把内容放在正文里、没有调用 reply 工具。
//	我们原来直接 `return`，于是这一轮什么都不做 ——
//	用户看到「机器人想了半天，一个字都没发」，而日志里一切正常。
//
// 现在的行为：补一次轻量判断，问「他是想回话还是想等着」。
// 这条测试模拟判断器返回 reply，断言最终**真的发出去了**。
func TestActionJudgeCompletesMissingReply(t *testing.T) {
	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: func(cfg *config.Config) {
			// 判断器走 TaskUtils 槽位（我们没有独立的 fast_model）。
			cfg.LLM.Tasks.Utils.Models = []string{"mock-model"}
			cfg.LLM.Tasks.Utils.HardTimeout = 10
		},
		// Planner 第一轮：有正文、没有工具调用 —— 正是要修的失败形态。
		// 第二轮（判断器请求）返回一个 reply 工具调用。
		Planner: func(req *mock.RecordedRequest, call int) *mock.Reply {
			// 判断器请求的特征：只给了 reply / wait 两个工具。
			if req.HasTools && len(req.Tools) == 2 && hasToolNamed(req.Tools, "reply") && hasToolNamed(req.Tools, "wait") {
				// msg_id 必须是真的在上下文里，否则 reply 会硬失败
				// （参考实现 reply.py:559-572 的「未找到要回复的目标消息」）。
				//
				// 判断器的上下文是 JSON payload（recent_chat 里的 `<message …>`
				// 被转义成了 \"），所以这里要先反转义再取 ID。
				return mock.ToolReply("reply", `{"msg_id":"`+extractMsgIDFromJSON(t, req)+`","chat_anlyze":"补出来的回复"}`)
			}
			// 正常 Planner：只有正文。
			return mock.TextReply("我打算说点什么")
		},
		Replyer: func(req *mock.RecordedRequest, call int) *mock.Reply {
			return mock.TextReply("补出来的回复")
		},
	})

	h.SendMessage("你好", true)

	text := h.WaitForSend(10 * time.Second)
	if text == "" {
		t.Fatal("判断器补全的 reply 应当真的发出去；为空说明补全没生效，整轮被当成 no-tool 丢掉")
	}
	if !strings.Contains(text, "补出来的回复") {
		t.Errorf("发出的内容 = %q，期望含「补出来的回复」", text)
	}
}

// TestActionJudgeFailureFallsBackToNoTool 守「判断器失败不拖垮本轮」。
//
// 判断器是补救机制：它自己出问题（模型返回不合规、没配模型等）
// 应当退回原来的 no-tool 行为，而不是让整轮报错。
func TestActionJudgeFailureFallsBackToNoTool(t *testing.T) {
	h := mock.NewHarness(t, mock.HarnessOptions{
		// 刻意不配 Utils 模型 —— 判断器会拿到 ErrNoModel。
		Planner: func(req *mock.RecordedRequest, call int) *mock.Reply {
			return mock.TextReply("我打算说点什么")
		},
		Replyer: func(req *mock.RecordedRequest, call int) *mock.Reply {
			return mock.TextReply("不该走到这里")
		},
	})

	h.SendMessage("你好", true)

	// 给足时间让整轮跑完：判断器会拿到 ErrNoModel，然后退回 no-tool。
	time.Sleep(1500 * time.Millisecond)

	if texts := h.Send.Texts(); len(texts) > 0 {
		t.Fatalf("判断器不可用时不该发出任何消息，实际 %v", texts)
	}

	// 关键：进程没崩、后续消息仍能正常处理（不会 panic）。
	h.SendMessage("第二次", true)
	time.Sleep(1500 * time.Millisecond)
	if texts := h.Send.Texts(); len(texts) > 0 {
		t.Fatalf("仍然不该发消息，实际 %v", texts)
	}
}

// hasToolNamed 判断工具声明里是否有某个名字。
func hasToolNamed(defs []mock.Tool, name string) bool {
	for _, d := range defs {
		if d.Function.Name == name {
			return true
		}
	}
	return false
}
