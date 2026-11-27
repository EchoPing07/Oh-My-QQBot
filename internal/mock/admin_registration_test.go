package mock_test

// 群管理工具的「注册一致性」回归测试。
//
// # 它守的是什么
//
// AGENTS 第 34 条：harness 一旦与真实启动路径不一致，
// 测出来的结论就不可信。群管理工具现在是**按 [qq.admin] 开关注册**的，
// 默认值照抄参考实现 settings.py:101-146（mute/recall 开、kick 关），
// 所以 harness 必须按同一份配置判断。
//
// 这条测试只断言「Planner 请求里的工具声明对不对」——
// 它盯的是注册接线与开关生效，不重复测行为（行为见 admin_scenario_test.go）。
// 两者分开是有意的：注册漏了的时候行为测试会全部失败，
// 而这里能直接指出「是没注册」，不用逐个排查。
//
// # 为什么「关掉时不在工具表里」比「关掉时 Execution 拒绝」重要
//
// 参考实现的做法是关掉时**不向模型提供该工具**（settings.py:124 原文
// 「关闭时不向模型提供该工具」）。注册了却在 Execute 里拒绝，
// 模型会先看到它、调一次、吃一个错误、白烧一轮思考 ——
// 所以这条负向断言是实质性约束，不是洁癖。

import (
	"strings"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/mock"
)

// adminDeclaredTools 投一条消息，返回 Planner 请求里声明的工具名集合。
func adminDeclaredTools(t *testing.T, setup func(*config.Config)) map[string]bool {
	t.Helper()

	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: setup,
		Planner: func(_ *mock.RecordedRequest, _ int) *mock.Reply {
			return mock.ToolReply("wait", `{}`)
		},
	})

	h.SendMessage("你好", true)
	if !h.WaitForLLMCalls(1, 10*time.Second) {
		t.Fatal("没有触发模型调用")
	}

	reqs := h.PlannerRequests()
	if len(reqs) == 0 {
		t.Fatal("没有记录到 Planner 请求")
	}

	declared := make(map[string]bool, len(reqs[0].Tools))
	for _, tl := range reqs[0].Tools {
		declared[tl.Function.Name] = true
	}
	return declared
}

// TestAdminToolsDefaultRegistration 守默认注册状态。
//
// 默认值来自 config.Default()，与参考实现 settings.py:101-146 一致：
//   - mute   = true  → set_mute 在
//   - recall = true  → recall_message 在
//   - kick   = false → kick_member **不在**
//
// 踢人默认关闭是有理由的：settings.py:136 明写「需要 QQ 官方移除群成员
// 接口权限」，没申请权限的机器人调它必然失败。
func TestAdminToolsDefaultRegistration(t *testing.T) {
	declared := adminDeclaredTools(t, nil)

	for _, want := range []string{"set_mute", "recall_message"} {
		if !declared[want] {
			t.Errorf("默认配置下应注册工具 %q，实际声明了 %v", want, keysOf(declared))
		}
	}
	if declared["kick_member"] {
		t.Error("默认配置下不该注册 kick_member（参考实现默认 false：需要额外申请移除群成员接口权限）")
	}
}

// TestAdminToolsGatedByConfig 守「开关真的接到了注册上」。
//
// 关掉之后工具必须**从工具表里消失**，而不是留着等 Execute 拒绝。
func TestAdminToolsGatedByConfig(t *testing.T) {
	allOff := adminDeclaredTools(t, func(cfg *config.Config) {
		cfg.QQ.Admin.Mute = false
		cfg.QQ.Admin.Recall = false
		cfg.QQ.Admin.Kick = false
	})
	for _, gone := range []string{"set_mute", "recall_message", "kick_member"} {
		if allOff[gone] {
			t.Errorf("开关全关时不该注册 %q，实际声明了 %v", gone, keysOf(allOff))
		}
	}

	allOn := adminDeclaredTools(t, func(cfg *config.Config) {
		cfg.QQ.Admin.Mute = true
		cfg.QQ.Admin.Recall = true
		cfg.QQ.Admin.Kick = true
	})
	for _, want := range []string{"set_mute", "recall_message", "kick_member"} {
		if !allOn[want] {
			t.Errorf("开关全开时应注册 %q，实际声明了 %v", want, keysOf(allOn))
		}
	}
}

// TestAdminToolDescriptionsKeepPrerequisites 守三个工具的描述里保留关键前提。
//
// 描述是模型判断「该不该用这个工具」的唯一依据。少了前提提示，
// 它会在没有权限的场景反复尝试，或者以为踢人可逆。
func TestAdminToolDescriptionsKeepPrerequisites(t *testing.T) {
	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: func(cfg *config.Config) { cfg.QQ.Admin.Kick = true },
		Planner: func(_ *mock.RecordedRequest, _ int) *mock.Reply {
			return mock.ToolReply("wait", `{}`)
		},
	})

	h.SendMessage("你好", true)
	if !h.WaitForLLMCalls(1, 10*time.Second) {
		t.Fatal("没有触发模型调用")
	}
	reqs := h.PlannerRequests()
	if len(reqs) == 0 {
		t.Fatal("没有记录到 Planner 请求")
	}

	// 只查关键短语，不比对整段文案（文案可能微调，但前提不该消失）。
	wants := map[string]string{
		"set_mute":       "机器人须有群管理员权限",
		"kick_member":    "不加入群黑名单",
		"recall_message": "超过 2 分钟的消息不可撤回",
	}
	for wantName, phrase := range wants {
		found := false
		for _, tl := range reqs[0].Tools {
			if tl.Function.Name != wantName {
				continue
			}
			found = true
			if !strings.Contains(tl.Function.Description, phrase) {
				t.Errorf("工具 %q 的描述缺少关键前提 %q，实际: %s",
					wantName, phrase, tl.Function.Description)
			}
		}
		if !found {
			t.Errorf("工具 %q 不在工具表里，无法核对描述", wantName)
		}
	}
}

// keysOf 把集合转成有序切片，只为失败时报错可读。
func keysOf(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	return out
}
