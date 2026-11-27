package agent

import (
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/chat"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/gate"
)

// newForcedTriggerRuntime 造一个能跑到「强制触发判定」那一段的 Runtime。
//
// 必须给 scheduler：命中强制分支时会调 r.scheduler.Backoff().Reset()，
// 而 nil 指针在那个分支里会 panic —— 这正是「测试用假对象」与
// 「生产路径」不一致会掩盖问题的地方，所以这里给真 scheduler。
func newForcedTriggerRuntime(t *testing.T, mutate func(c *config.Config)) *Runtime {
	t.Helper()
	cfg := config.Default()
	if mutate != nil {
		mutate(cfg)
	}
	rt := newTestRuntime(t, cfg, nil)
	rt.scheduler = gate.NewScheduler(true, nil)
	// onMessage 走完强制判定之后还会更新防抖，nil 会在那里 panic。
	// 给真的：这条测试关心的是判定，不该被别的 nil 挡住。
	rt.debouncer = chat.NewDebouncer()
	return rt
}

// TestInevitableAtReplyDisabledDoesNotForce 守「关掉 inevitable_at_reply 真的不强制」。
//
// 修复前的判定是：
//
//	msg.IsAt || (IsMentioned && MentionedBotReply) || (IsAt && InevitableAtReply)
//
// 第一项 `msg.IsAt ||` 把后面全短路了，于是 inevitable_at_reply 变成死配置：
// 界面上能关、配置文件里能改、日志里看不出异常，行为完全不变。
// 而 cfgaudit 检测不出来 —— 那个字段确实被「读」了，
// 只是读到的结果被前面的短路丢掉了。
//
// 参考实现 refs/MaiBot/src/maisaka/scenes/group/behavior.py:68-74 的条件是
// `(is_at and inevitable_at_reply) or (is_mentioned and mentioned_bot_reply)`，
// 没有那个无条件的 `is_at`。
func TestInevitableAtReplyDisabledDoesNotForce(t *testing.T) {
	rt := newForcedTriggerRuntime(t, func(c *config.Config) {
		c.Chat.Timing.InevitableAtReply = false
		c.Chat.Timing.MentionedBotReply = false
	})

	rt.onMessage(&domain.Message{
		MessageID: "m-at",
		UserID:    "u1",
		IsAt:      true, // 被 @ 了，但配置关掉了「被 @ 必回」
		IsGroup:   true,
		PlainText: "在吗",
	}, func(float64) {})

	if rt.forcedTrigger {
		t.Error("inevitable_at_reply=false 时被 @ 不该强制触发（配置成了死配置）")
	}
}

// TestInevitableAtReplyEnabledForces 守默认路径仍然工作。
//
// 只测「关掉不触发」不够：如果判定整段被写坏成永远不触发，
// 上一条测试照样通过，而机器人从此不理会任何 @。
func TestInevitableAtReplyEnabledForces(t *testing.T) {
	rt := newForcedTriggerRuntime(t, func(c *config.Config) {
		c.Chat.Timing.InevitableAtReply = true
		c.Chat.Timing.MentionedBotReply = false
	})

	rt.onMessage(&domain.Message{
		MessageID: "m-at2",
		UserID:    "u1",
		IsAt:      true,
		IsGroup:   true,
		PlainText: "在吗",
	}, func(float64) {})

	if !rt.forcedTrigger {
		t.Error("inevitable_at_reply=true 时被 @ 必须强制触发")
	}
}

// TestMentionedBotReplyForces 守「被叫名字时按配置强制」。
//
// 这条覆盖的是判定式的第二项。它与第一项是「或」关系，
// 任一成立都该触发 —— 修复前因为 `IsAt ||` 在前，
// 这一项只有在「没被 @ 但被叫名字」时才可能被走到，
// 恰好是本测试构造的场景。
func TestMentionedBotReplyForces(t *testing.T) {
	rt := newForcedTriggerRuntime(t, func(c *config.Config) {
		c.Chat.Timing.InevitableAtReply = false
		c.Chat.Timing.MentionedBotReply = true
	})

	rt.onMessage(&domain.Message{
		MessageID:   "m-mentioned",
		UserID:      "u1",
		IsAt:        false, // 没 @
		IsMentioned: true,  // 但文本里叫了名字
		IsGroup:     true,
		PlainText:   "木木在吗",
	}, func(float64) {})

	if !rt.forcedTrigger {
		t.Error("mentioned_bot_reply=true 且被叫名字时必须强制触发")
	}
}

// TestPlainMessageDoesNotForce 守「普通消息不强制」。
//
// 反向对照：如果判定被写成恒真，机器人会对每一条群消息都强制进 Planner，
// 表现是「话痨且不理会 talk_value」。
func TestPlainMessageDoesNotForce(t *testing.T) {
	rt := newForcedTriggerRuntime(t, func(c *config.Config) {
		c.Chat.Timing.InevitableAtReply = true
		c.Chat.Timing.MentionedBotReply = true
	})

	rt.onMessage(&domain.Message{
		MessageID: "m-plain",
		UserID:    "u1",
		IsGroup:   true,
		PlainText: "今天天气不错",
	}, func(float64) {})

	if rt.forcedTrigger {
		t.Error("普通消息不该强制触发")
	}
}

// 让编译器确认这里用到了 chat（Monotonic 在 Runtime 内部用，测试本身不需要）。
var _ = chat.Monotonic
