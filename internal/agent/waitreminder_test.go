package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/llm"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/prompt"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/tool"
)

// newWaitReminderBuilder 造一个能取到内嵌模板的 PromptBuilder。
//
// 用 prompt.New("") 走纯内嵌兜底：提醒文案的**内容正确性**由
// internal/prompt 的目录测试保证，这里只验证「有没有按阈值注入」。
func newWaitReminderBuilder(t *testing.T) *PromptBuilder {
	t.Helper()
	mgr, err := prompt.New("", "zh-CN")
	if err != nil {
		t.Fatalf("加载提示词失败: %v", err)
	}
	return NewPromptBuilder(config.Wrap(config.Default()), mgr)
}

// TestWaitReminderTemplateIsEmbedded 确认模板真的内嵌进来了。
//
// 这条单独测的理由：模板文件是新增的，而 `//go:embed embedded/zh-CN/*.prompt`
// 只在构建期生效 —— 文件名打错、放错目录都是**静默少一份模板**，
// 表现是「连续等待了很久，模型从来没被提醒过」，没有任何报错。
func TestWaitReminderTemplateIsEmbedded(t *testing.T) {
	b := newWaitReminderBuilder(t)

	got := b.WaitReminderPrompt()
	if got == "" {
		t.Fatal("连续等待提醒模板缺失，检查 embedded/zh-CN/maisaka_wait_reminder.prompt")
	}
	// 逐字对齐 refs/MaiBot/prompts/zh-CN/instructions/planner/maisaka_wait_reminder.prompt
	// 的开头。改文案时先改参考实现的对照测试，别只改这里。
	if !strings.HasPrefix(got, "已经连续定时等待多次") {
		t.Errorf("提醒文案开头不符，实际: %q", got)
	}
	if !strings.Contains(got, "不带时间参数的 wait") {
		t.Errorf("提醒文案应说清「不带时间参数的 wait 可结束本轮」，实际: %q", got)
	}
}

// TestBuildTailUserMessagesByThreshold 验证阈值。
//
// 参考实现 mode_policy.py:24 是 `if consecutive_wait_count < 3: return []`，
// 也就是 **0/1/2 次不提醒，3 次起提醒**。差一就在边界上，
// 所以逐个数字断言，不只测「3 次会提醒」。
func TestBuildTailUserMessagesByThreshold(t *testing.T) {
	b := newWaitReminderBuilder(t)
	l := &Loop{prompts: b}

	cases := []struct {
		waits int
		want  int
	}{
		{0, 0},
		{1, 0},
		{2, 0},
		{3, 1},
		{4, 1},
		{10, 1},
	}
	for _, c := range cases {
		st := &State{consecutiveWaits: c.waits}
		got := l.buildTailUserMessages(st)
		if len(got) != c.want {
			t.Errorf("连续 wait=%d 时提醒条数 = %d，期望 %d", c.waits, len(got), c.want)
		}
	}
}

// TestBuildTailUserMessagesToleratesNilState 守住 nil 不 panic。
func TestBuildTailUserMessagesToleratesNilState(t *testing.T) {
	b := newWaitReminderBuilder(t)
	l := &Loop{prompts: b}
	if got := l.buildTailUserMessages(nil); got != nil {
		t.Errorf("nil State 应返回 nil，实际 %v", got)
	}
}

// TestWaitReminderIsInjectedIntoPlannerMessages 验证提醒真的进了请求。
//
// 这是整条链路的**接线**测试：光有模板 + 光有 buildTailUserMessages
// 都不构成「模型能看见」。位置也必须断言 —— 参考实现把它排在
// 「当前时间」之后、最终提醒之前（chat_loop_service.py:1112-1117），
// 挪错位置不会报错，只表现为提醒的权重被别的内容盖掉。
func TestWaitReminderIsInjectedIntoPlannerMessages(t *testing.T) {
	b := newWaitReminderBuilder(t)

	reminder := b.WaitReminderPrompt()
	if reminder == "" {
		t.Fatal("模板缺失，无法继续")
	}

	msgs, err := b.BuildPlannerMessagesWithInjections(
		true, nil, nil, time.Now(), tool.NewRegistry(),
		PlannerInjections{TailUserMessages: []string{reminder}},
	)
	if err != nil {
		t.Fatalf("组装失败: %v", err)
	}

	timeIdx, reminderIdx, finalIdx := -1, -1, -1
	for i, m := range msgs {
		// 时间文案带秒级时间戳，不能用等值比较，按固定前缀找。
		if strings.HasPrefix(m.Content, "当前时间：") {
			timeIdx = i
		}
		if m.Content == reminder {
			reminderIdx = i
		}
		if m.Content == prompt.PlannerFinalReminder {
			finalIdx = i
		}
	}

	if reminderIdx < 0 {
		t.Fatalf("提醒没有进请求，消息列表: %+v", contents(msgs))
	}
	if timeIdx < 0 || finalIdx < 0 {
		t.Fatalf("时间或最终提醒缺失，无法校验顺序: %+v", contents(msgs))
	}
	if !(timeIdx < reminderIdx && reminderIdx < finalIdx) {
		t.Errorf("提醒位置不对：时间=%d 提醒=%d 最终提醒=%d，期望 时间<提醒<最终提醒",
			timeIdx, reminderIdx, finalIdx)
	}
}

// TestEmptyTailMessageIsSkipped 守住空串不变成空 user 消息。
//
// 发一条 Content 为空的 user 消息，部分 OpenAI 兼容服务端会直接 400，
// 表现是整轮思考失败 —— 比不提醒严重得多。
func TestEmptyTailMessageIsSkipped(t *testing.T) {
	b := newWaitReminderBuilder(t)

	base, err := b.BuildPlannerMessagesWithInjections(
		true, nil, nil, time.Now(), tool.NewRegistry(), PlannerInjections{},
	)
	if err != nil {
		t.Fatalf("组装失败: %v", err)
	}
	withEmpty, err := b.BuildPlannerMessagesWithInjections(
		true, nil, nil, time.Now(), tool.NewRegistry(),
		PlannerInjections{TailUserMessages: []string{"", "   ", "\n"}},
	)
	if err != nil {
		t.Fatalf("组装失败: %v", err)
	}

	if len(withEmpty) != len(base) {
		t.Errorf("空串不该产生消息：base=%d 实际=%d", len(base), len(withEmpty))
	}
	for _, m := range withEmpty {
		if strings.TrimSpace(m.Content) == "" {
			t.Errorf("出现了内容为空的 user 消息: %+v", contents(withEmpty))
			break
		}
	}
}

// contents 把消息列表压成内容切片，只给测试报错信息用。
func contents(msgs []llm.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Content)
	}
	return out
}
