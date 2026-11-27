package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/tool"
)

// stubJudgeTool 是判断器测试用的工具实现。
type stubJudgeTool struct{ name string }

func (s stubJudgeTool) Name() string        { return s.name }
func (s stubJudgeTool) Description() string { return s.name }
func (s stubJudgeTool) Schema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (s stubJudgeTool) Execute(context.Context, tool.Invocation, tool.Runtime) (tool.Result, error) {
	return tool.Result{}, nil
}

// newStubTool 造一个指定名字的桩工具。
func newStubTool(name string) tool.Tool { return stubJudgeTool{name: name} }

// TestJudgePlannerActionSkipsWithoutBothTools 守「缺 reply 或 wait 就不判断」。
//
// 参考 planner_action_judge.py:60-62：
//
//	if "reply" not in tools or "wait" not in tools: return None
//
// 判断器的全部意义是「在说话和等待之间选一个」。缺任何一个选项时
// 它无从选起，硬判会出错 —— 所以直接不判断，按原 no-tool 结束。
func TestJudgePlannerActionSkipsWithoutBothTools(t *testing.T) {
	l := &Loop{}

	// 只有一个工具时不该判断。
	only := tool.NewRegistry()
	only.MustRegister(newStubTool("reply"))

	got, err := l.judgePlannerAction(t.Context(), "我想说点什么", only, nil)
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got != nil {
		t.Fatalf("缺 wait 工具时不该判断，实际 %+v", got)
	}
}

// TestJudgePlannerActionSkipsEmptyText 守「没有正文就不判断」。
//
// 参考 planner_action_judge.py:56-58：
//
//	content = get_response_text(...).strip()
//	if not content or get_response_tool_calls(...): return None
func TestJudgePlannerActionSkipsEmptyText(t *testing.T) {
	l := &Loop{}
	reg := tool.NewRegistry()
	reg.MustRegister(newStubTool("reply"))
	reg.MustRegister(newStubTool("wait"))

	for _, text := range []string{"", "   ", "\n\t"} {
		got, err := l.judgePlannerAction(t.Context(), text, reg, nil)
		if err != nil {
			t.Fatalf("正文 %q 不该报错: %v", text, err)
		}
		if got != nil {
			t.Fatalf("正文 %q 不该触发判断，实际 %+v", text, got)
		}
	}
}

// TestJudgePlannerActionSkipsWithoutPrompt 守「模板缺失时跳过而不是报错」。
//
// 判断器是补救机制：它不可用应当退回原行为，不能让整轮失败。
func TestJudgePlannerActionSkipsWithoutPrompt(t *testing.T) {
	l := &Loop{prompts: &PromptBuilder{}} // prompts 里的 Manager 为 nil
	reg := tool.NewRegistry()
	reg.MustRegister(newStubTool("reply"))
	reg.MustRegister(newStubTool("wait"))

	got, err := l.judgePlannerAction(t.Context(), "我想说点什么", reg, nil)
	if err != nil {
		t.Fatalf("模板缺失时不该报错: %v", err)
	}
	if got != nil {
		t.Fatalf("模板缺失时不该判断，实际 %+v", got)
	}
}

// TestBuildRecentChatForJudge 守「只取真实消息、倒序找够再反转」。
//
// 参考 build_recent_chat_context：
//   - 只取真实聊天消息，排除通知、工具与内部上下文；
//   - 从后往前找够 n 条，最后反转回时间顺序。
//
// 我们必须排除的还有「机器人自己的发言」：判断器要回答的是
// 「用户说了这些之后，木木该不该说话」，把木木自己刚才的话混进去，
// 会让它倾向「我刚说过，不用再说」或者反过来重复自己。
func TestBuildRecentChatForJudge(t *testing.T) {
	history := []*domain.Message{
		{ID: "m1", UserName: "小明", PlainText: "第一句"},
		{ID: "m2", UserName: "木木", PlainText: "机器人说的", IsSelf: true},
		{ID: "m3", UserName: "小红", PlainText: "第二句"},
		{ID: "m4", UserName: "小刚", PlainText: "第三句"},
	}

	got := buildRecentChatForJudge(history, 2)
	if len(got) != 2 {
		t.Fatalf("取到 %d 条, 期望 2: %v", len(got), got)
	}
	// 应是最近的两条真人消息，且保持时间顺序。
	if !strings.Contains(got[0], "第二句") {
		t.Errorf("第一条应是「第二句」，实际 %q", got[0])
	}
	if !strings.Contains(got[1], "第三句") {
		t.Errorf("第二条应是「第三句」，实际 %q", got[1])
	}
	// 机器人自己的发言必须被排除。
	for _, line := range got {
		if strings.Contains(line, "机器人说的") {
			t.Errorf("机器人自己的发言不该进判断器上下文: %q", line)
		}
	}
}

// TestBuildRecentChatForJudgeEmpty 守「没有历史时返回空数组而不是 nil」。
//
// 返回 nil 会被 JSON 序列化成 null，而模板里期望的是数组。
func TestBuildRecentChatForJudgeEmpty(t *testing.T) {
	got := buildRecentChatForJudge(nil, 5)
	if got == nil {
		t.Fatal("应返回空切片而不是 nil（避免序列化成 null）")
	}
	if len(got) != 0 {
		t.Fatalf("空历史应返回空切片，实际 %v", got)
	}
}
