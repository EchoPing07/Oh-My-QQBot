package agent

import (
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// makeHistory 造 n 条历史消息。
func makeHistory(n int) []*domain.Message {
	base := time.Now()
	out := make([]*domain.Message, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, &domain.Message{
			MessageID:  string(rune('a' + i%26)),
			UserID:     "u1",
			PlainText:  "消息",
			IsGroup:    true,
			ReceivedAt: base.Add(time.Duration(i) * time.Second),
		})
	}
	return out
}

// newTrimRuntime 造一个只够跑 trimHistory 的 Runtime。
//
// store 与 memory 都留 nil：trimHistory 里的记录与摘要两条路
// 各自有 nil 保护，这里只验证裁切本身。
func newTrimRuntime(t *testing.T, mutate func(c *config.Config)) *Runtime {
	t.Helper()
	cfg := config.Default()
	if mutate != nil {
		mutate(cfg)
	}
	rt := newTestRuntime(t, cfg, nil)
	rt.isGroup = true
	return rt
}

// TestTrimHistoryKeepsMinRetained 守「无论上限多小，最近 5 条必须留着」。
//
// 对齐参考实现 post_processor.py:17 的 MIN_RETAINED_CHAT_MESSAGES。
// 没有这个下限的后果：上限设成 3 时裁完只剩 0~1 条，
// 模型看不见当前在聊什么，表现为「答非所问」而日志里一切正常。
func TestTrimHistoryKeepsMinRetained(t *testing.T) {
	rt := newTrimRuntime(t, func(c *config.Config) {
		c.Chat.MaxContextSize = 3 // 故意设得比下限还小
	})
	rt.history = makeHistory(20)

	rt.trimHistory()

	if len(rt.history) < minRetainedChatMessages {
		t.Errorf("裁切后只剩 %d 条，必须至少保留 %d 条", len(rt.history), minRetainedChatMessages)
	}
}

// TestTrimHistoryTargetsRatio 守「裁到 base*0.2 而不是裁到上限」。
//
// 对齐 post_processor.py:62-63。裁到刚好等于上限的做法会导致
// 「每来一条消息就裁一次」—— 每次裁切都要重算摘要、都让缓存失效。
func TestTrimHistoryTargetsRatio(t *testing.T) {
	rt := newTrimRuntime(t, func(c *config.Config) {
		c.Chat.MaxContextSize = 40
	})
	rt.history = makeHistory(50)

	rt.trimHistory()

	// base=40，目标 = max(5, 40*0.2) = 8
	want := 8
	if len(rt.history) != want {
		t.Errorf("裁切后 = %d 条，期望 %d 条（40*0.2）", len(rt.history), want)
	}
}

// TestTrimHistoryDoesNothingBelowLimit 守「没到上限不裁」。
func TestTrimHistoryDoesNothingBelowLimit(t *testing.T) {
	rt := newTrimRuntime(t, func(c *config.Config) {
		c.Chat.MaxContextSize = 40
	})
	rt.history = makeHistory(39)

	rt.trimHistory()

	if len(rt.history) != 39 {
		t.Errorf("没到上限时不该裁，实际剩 %d 条", len(rt.history))
	}
}

// TestTrimHistoryTokenModeTriggers 守 token 模式的触发条件。
//
// 对齐 post_processor.py:58：`prompt_tokens >= max_context_tokens`。
// 条数在这个模式下**不**触发 —— 这正是 token 模式的意义：
// 40 条短句远没到 token 上限时不该裁。
func TestTrimHistoryTokenModeTriggers(t *testing.T) {
	rt := newTrimRuntime(t, func(c *config.Config) {
		c.Chat.MaxContextSize = 5 // 按条数早就该裁了
		c.Chat.UseTokenLimit = true
		c.Chat.MaxContextTokens = 1000
	})
	rt.history = makeHistory(10)
	rt.lastPromptTokens = 0 // 还没用过 token

	rt.trimHistory()
	if len(rt.history) != 10 {
		t.Errorf("token 模式 + 未超限时不该按条数裁，实际剩 %d 条", len(rt.history))
	}

	// 超过 token 上限 → 该裁。
	rt.lastPromptTokens = 1500
	rt.trimHistory()
	if len(rt.history) >= 10 {
		t.Errorf("token 超限时应裁切，实际剩 %d 条", len(rt.history))
	}
	if len(rt.history) < minRetainedChatMessages {
		t.Errorf("裁切后只剩 %d 条，必须至少保留 %d 条", len(rt.history), minRetainedChatMessages)
	}
}

// TestTrimHistoryTokenModeDisabledByDefault 守「默认走条数模式」。
//
// 反向对照：如果 MaxContextTokens 不看开关、永远生效，
// 默认配置下裁切就完全走 token 逻辑，而 lastPromptTokens 一直是 0，
// 结果是**永远不裁** —— 上下文无限增长直到爆掉。
func TestTrimHistoryTokenModeDisabledByDefault(t *testing.T) {
	rt := newTrimRuntime(t, nil) // 默认配置：UseTokenLimit=false
	if got := rt.cfg.Get().MaxContextTokens(true); got != 0 {
		t.Fatalf("默认配置下 MaxContextTokens 应为 0（走条数模式），实际 %d", got)
	}
	if rt.cfg.Get().SessionContextSize(true) != 40 {
		t.Fatal("默认群聊条数上限应为 40")
	}

	rt.history = makeHistory(50)
	rt.trimHistory()
	if len(rt.history) >= 50 {
		t.Errorf("默认配置下 50 条应被裁到 8 条，实际剩 %d", len(rt.history))
	}
}

// TestMaxContextTokensGroupPrivateIndependent 守群聊私聊开关互相独立。
//
// 对齐参考实现 runtime.py:224-228：群聊读 use_token_limit、
// 私聊读 private_use_token_limit，两者不是同一个开关。
func TestMaxContextTokensGroupPrivateIndependent(t *testing.T) {
	cfg := config.Default()
	cfg.Chat.UseTokenLimit = true
	cfg.Chat.MaxContextTokens = 1111
	cfg.Chat.PrivateUseTokenLimit = false
	cfg.Chat.PrivateMaxContextTokens = 2222

	if got := cfg.MaxContextTokens(true); got != 1111 {
		t.Errorf("群聊 token 上限 = %d，期望 1111", got)
	}
	if got := cfg.MaxContextTokens(false); got != 0 {
		t.Errorf("私聊没开开关时应返回 0，实际 %d", got)
	}

	cfg.Chat.PrivateUseTokenLimit = true
	if got := cfg.MaxContextTokens(false); got != 2222 {
		t.Errorf("私聊开了开关后 = %d，期望 2222", got)
	}
}
