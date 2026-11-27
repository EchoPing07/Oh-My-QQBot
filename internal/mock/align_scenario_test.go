package mock_test

// 本轮（对齐 1.4.8）新增的链路回归测试。
//
// 这些断言的共同点是「错了不报错」：
//   - 工具结果没写回持久上下文 → 下一轮模型换了个问法重查，白烧一轮
//   - wait 到期没有回执 → 模型以为自己一直在原地，只能再等一次
//   - msg_id 找不到却静默继续 → 回复挂到错误目标上，日志干净

import (
	"strings"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/mock"
)

// TestToolResultVisibleInNextTurn 是 B6 的端到端断言：
// 第一轮 Planner 调 query_memory，第二轮 Planner 的请求里必须能看到
// 那次工具查询的结果（跨批次可见）。
//
// 参考实现 reasoning_engine.py:1735-1746：每个工具结果都 append 到
// `_chat_history`，所以下一轮 Planner 天然看得到。
func TestToolResultVisibleInNextTurn(t *testing.T) {
	var plannerCalls int

	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: func(cfg *config.Config) {
			cfg.Memory.Enabled = true
			cfg.Memory.SummaryEnabled = false
		},
		Planner: func(req *mock.RecordedRequest, _ int) *mock.Reply {
			plannerCalls++
			switch plannerCalls {
			case 1:
				// 第一轮：先查记忆（不回复）→ 结束本轮思考。
				// 用 wait 收束，否则这一轮会一直循环下去。
				return mock.ToolReply("query_memory", `{"query":"之前说过的约定"}`)
			default:
				return mock.ToolReply("reply", `{"msg_id":"`+extractMsgID(t, req)+`","chat_anlyze":"查到了之前的约定"}`)
			}
		},
		Replyer: func(req *mock.RecordedRequest, call int) *mock.Reply {
			return mock.TextReply("记起来了")
		},
	})

	// 第一轮：只查记忆，不回复。
	h.SendMessage("你还记得我们之前说好的吗", true)
	// 等这一轮真的跑完（不是「某个请求发够 N 次」——AGENTS 第 216 条）。
	waitForTurnIdle(t, h, 6*time.Second)

	// 第二轮：这时 Planner 请求里应带上第一轮的工具结果。
	h.SendMessage("想起来了吗", true)
	if text := h.WaitForSend(15 * time.Second); !strings.Contains(text, "记起来了") {
		t.Fatalf("第二轮应发出回复，实际 %q", text)
	}

	reqs := h.PlannerRequests()
	if len(reqs) < 2 {
		t.Fatalf("Planner 请求 = %d，期望至少 2", len(reqs))
	}

	// 检查最后一次 Planner 请求：必须有一条 tool 消息。
	last := reqs[len(reqs)-1]
	var sawToolResult bool
	for _, m := range last.Messages {
		if m.Role == "tool" {
			sawToolResult = true
		}
	}
	if !sawToolResult {
		t.Errorf("第二轮 Planner 请求里没有工具结果：跨批次上下文丢了。"+
			"消息角色序列 = %v", rolesOf(last))
	}
}

// TestReplyUnknownMsgIDFails 是「msg_id 找不到要硬失败」的端到端断言。
//
// 参考实现 reply.py:559-572 明确报「未找到要回复的目标消息，msg_id=…」。
// 静默继续的后果是回复挂到错误的目标上，而日志里一句异常都没有。
func TestReplyUnknownMsgIDFails(t *testing.T) {
	var plannerCalls int

	h := mock.NewHarness(t, mock.HarnessOptions{
		Planner: func(req *mock.RecordedRequest, _ int) *mock.Reply {
			plannerCalls++
			if plannerCalls == 1 {
				// 故意填一个不存在的 msg_id。
				return mock.ToolReply("reply", `{"msg_id":"这条消息不存在","chat_anlyze":"回应"}`)
			}
			// 第二轮：模型看到错误回执后结束本轮。
			return mock.ToolReply("wait", `{}`)
		},
		Replyer: func(req *mock.RecordedRequest, call int) *mock.Reply {
			return mock.TextReply("不该出现")
		},
	})

	h.SendMessage("你好", true)
	// 给足时间跑完两轮。
	waitForTurnIdle(t, h, 8*time.Second)

	if texts := h.Send.Texts(); len(texts) != 0 {
		t.Errorf("msg_id 找不到时不该发出去，实际发出 %v", texts)
	}
	if plannerCalls < 2 {
		t.Errorf("失败回执后模型应能继续一轮，实际 Planner 只调了 %d 次", plannerCalls)
	}

	// 工具回执里必须明确说明「未找到要回复的目标消息」。
	reqs := h.PlannerRequests()
	if len(reqs) < 2 {
		t.Fatalf("Planner 请求 = %d", len(reqs))
	}
	var hint string
	for _, m := range reqs[1].Messages {
		if m.Role == "tool" {
			hint = m.ContentText()
		}
	}
	if !strings.Contains(hint, "未找到要回复的目标消息") {
		t.Errorf("工具回执应说明未找到目标，实际 %q", hint)
	}
}

// TestWaitCompletedReceiptAppears 是 B7 的端到端断言：
// wait 到期后的下一轮 Planner 请求里必须带上 `[等待结束]` 回执。
//
// 参考实现 reasoning_engine.py:1227-1247。没有它，模型醒来时看到的
// 上下文和 wait 之前一模一样，只能再等一次或直接结束。
func TestWaitCompletedReceiptAppears(t *testing.T) {
	var plannerCalls int

	h := mock.NewHarness(t, mock.HarnessOptions{
		Planner: func(req *mock.RecordedRequest, _ int) *mock.Reply {
			plannerCalls++
			if plannerCalls == 1 {
				// 定时等待 1 秒：到期后应补一条 [等待结束] 回执。
				return mock.ToolReply("wait", `{"seconds":1}`)
			}
			return mock.ToolReply("reply", `{"msg_id":"`+extractMsgID(t, req)+`","chat_anlyze":"等完了，回应一句"}`)
		},
		Replyer: func(req *mock.RecordedRequest, call int) *mock.Reply {
			return mock.TextReply("刚等了一下")
		},
	})

	h.SendMessage("你在吗", true)
	if text := h.WaitForSend(20 * time.Second); !strings.Contains(text, "刚等了一下") {
		t.Fatalf("wait 到期后应继续并发出回复，实际 %q", text)
	}

	reqs := h.PlannerRequests()
	if len(reqs) < 2 {
		t.Fatalf("Planner 请求 = %d，期望两次（wait 前后）", len(reqs))
	}

	last := reqs[len(reqs)-1]
	var sawReceipt bool
	for _, m := range last.Messages {
		if strings.Contains(m.ContentText(), "[等待结束]") {
			sawReceipt = true
			// 结构化字段一个都不能少：模型靠它们理解「等了多久 / 期间有没有新消息」。
			for _, want := range []string{"elapsed_seconds", "requested_seconds", "has_new_messages"} {
				if !strings.Contains(m.ContentText(), want) {
					t.Errorf("[等待结束] 回执缺少 %q：%q", want, m.ContentText())
				}
			}
		}
	}
	if !sawReceipt {
		t.Errorf("wait 到期后的请求里应有 [等待结束] 回执，实际角色序列 = %v", rolesOf(last))
	}
}

// rolesOf 返回请求里的消息角色序列，用于错误信息。
func rolesOf(req *mock.RecordedRequest) []string {
	out := make([]string, 0, len(req.Messages))
	for _, m := range req.Messages {
		out = append(out, m.Role)
	}
	return out
}

// waitForTurnIdle 等这一轮真的停下来。
//
// 判据是「连续 quiet 毫秒没有新的 LLM 请求」——AGENTS 第 216 条：
// 端到端测试的终止信号必须是「这一轮真的停了」，
// 不能是「某个请求发够 N 次」（后者读的是移动靶）。
//
// 必须先等到**至少一次**请求：门控与防抖有最短等待时间，
// 刚投递消息时计数还是 0，直接开始「等安静」会立刻判成已停止。
func waitForTurnIdle(t *testing.T, h *mock.Harness, timeout time.Duration) {
	t.Helper()
	const quiet = 600 * time.Millisecond
	deadline := time.Now().Add(timeout)

	// 第一阶段：等这一轮真的跑起来。
	for time.Now().Before(deadline) {
		if h.Server().Count() > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if h.Server().Count() == 0 {
		t.Fatalf("等待第一轮启动超时（%v）：一条 LLM 请求都没有", timeout)
	}

	// 第二阶段：等安静。
	last := h.Server().Count()
	lastChange := time.Now()
	for time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		n := h.Server().Count()
		if n != last {
			last = n
			lastChange = time.Now()
			continue
		}
		if time.Since(lastChange) >= quiet {
			return
		}
	}
	t.Logf("等待安静超时（%v），最后请求数 %d", timeout, last)
}