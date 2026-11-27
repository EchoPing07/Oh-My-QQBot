package web

// 人设库的接口测试。
//
// 对应参考实现 official_configs.py:174-175 的 profiles + selected_profile，
// 以及 changelog 1.3.19「支持保存多套全局备选人设、重命名、删除与手动切换」。
//
// 这里重点守三件事（都是「错了不报错、只是行为静默不对」那类）：
//  1. 保存 = 把**当前运行时字段**存成快照，不是存一份空壳；
//  2. 切换 = 把快照写回运行时字段，包括群/私聊提示词；
//  3. 删除正在用的那套不清空当前字段（否则用户删备份就把正在用的内容丢了）。

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
)

// personalityEnv 准备一个带两套人设的环境。
func personalityEnv(t *testing.T) (*testEnv, *config.Config) {
	t.Helper()
	cfg := testConfig()
	cfg.Personality.Personality = "当前人格"
	cfg.Personality.BehaviorStyle = "当前行为"
	cfg.Personality.ReplyStyle = "当前风格"
	cfg.Personality.MultipleReplyStyle = []string{"备用甲"}
	cfg.Personality.MultipleProbability = 0.3
	cfg.Chat.Style.GroupChatPrompt = "当前群聊提示"
	cfg.Chat.Style.PrivateChatPrompt = "当前私聊提示"

	env := newTestEnv(t, envOptions{cfg: cfg})
	env.loginOK()
	return env, cfg
}

// TestPersonalitySaveAndList 守「保存把当前字段存成快照」。
func TestPersonalitySaveAndList(t *testing.T) {
	env, _ := personalityEnv(t)

	resp, body := env.do(http.MethodPost, "/api/config/personality/save", `{"name":"甲"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("保存状态码 = %d，body=%s", resp.StatusCode, body)
	}

	resp, body = env.do(http.MethodGet, "/api/config/personality", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("列表状态码 = %d，body=%s", resp.StatusCode, body)
	}

	var out struct {
		Profiles []struct {
			Name              string   `json:"name"`
			Personality       string   `json:"personality"`
			ReplyStyle        string   `json:"reply_style"`
			GroupChatPrompt   string   `json:"group_chat_prompt"`
			PrivateChatPrompt string   `json:"private_chat_prompt"`
			MultipleStyle     []string `json:"multiple_reply_style"`
		} `json:"profiles"`
		Selected string `json:"selected"`
		Current  struct {
			Personality string `json:"personality"`
		} `json:"current"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("解析响应失败: %v，body=%s", err, body)
	}
	if len(out.Profiles) != 1 {
		t.Fatalf("人设数 = %d，期望 1", len(out.Profiles))
	}
	p := out.Profiles[0]
	if p.Name != "甲" {
		t.Errorf("名字 = %q，期望 甲", p.Name)
	}
	// 快照必须包含**全部**人设字段，不能只存人格。
	if p.Personality != "当前人格" {
		t.Errorf("personality 没存进去: %q", p.Personality)
	}
	if p.ReplyStyle != "当前风格" {
		t.Errorf("reply_style 没存进去: %q", p.ReplyStyle)
	}
	// 群/私聊提示词也属于人设（参考的 PersonalityProfile 包含它们）。
	if p.GroupChatPrompt != "当前群聊提示" {
		t.Errorf("group_chat_prompt 没存进去: %q", p.GroupChatPrompt)
	}
	if p.PrivateChatPrompt != "当前私聊提示" {
		t.Errorf("private_chat_prompt 没存进去: %q", p.PrivateChatPrompt)
	}
	if len(p.MultipleStyle) != 1 || p.MultipleStyle[0] != "备用甲" {
		t.Errorf("multiple_reply_style 没存进去: %v", p.MultipleStyle)
	}
	if out.Selected != "甲" {
		t.Errorf("selected = %q，期望 甲（保存即选中）", out.Selected)
	}
	// current 必须回显当前生效内容 —— 界面要能区分
	// 「选的是甲」和「字段被手改过」。
	if out.Current.Personality != "当前人格" {
		t.Errorf("current.personality = %q", out.Current.Personality)
	}
}

// TestPersonalityApplySwitchesAllFields 守「切换是整套切，不是只切人格」。
//
// 只切 personality 会留下「上一套的行为风格 + 这一套的人格」——
// 那种组合不报错，只会让机器人性格变得莫名其妙。
func TestPersonalityApplySwitchesAllFields(t *testing.T) {
	env, cfg := personalityEnv(t)

	// 存成「甲」。
	if resp, body := env.do(http.MethodPost, "/api/config/personality/save", `{"name":"甲"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("保存甲失败: %s", body)
	}

	// 改成人设「乙」的内容并存下来。
	cfg.Personality.Personality = "乙的人格"
	cfg.Personality.BehaviorStyle = "乙的行为"
	cfg.Personality.ReplyStyle = "乙的风格"
	cfg.Chat.Style.GroupChatPrompt = "乙的群聊提示"
	if err := env.s.cfg.Update(func(c *config.Config) error {
		c.Personality.Personality = "乙的人格"
		c.Personality.BehaviorStyle = "乙的行为"
		c.Personality.ReplyStyle = "乙的风格"
		c.Chat.Style.GroupChatPrompt = "乙的群聊提示"
		return c.SavePersonalityProfile("乙")
	}); err != nil {
		t.Fatalf("保存乙失败: %v", err)
	}

	// 切回「甲」。
	resp, body := env.do(http.MethodPost, "/api/config/personality/apply", `{"name":"甲"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("切换状态码 = %d，body=%s", resp.StatusCode, body)
	}

	got := env.s.cfg.Get()
	if got.Personality.Personality != "当前人格" {
		t.Errorf("personality = %q，期望切回「当前人格」", got.Personality.Personality)
	}
	if got.Personality.BehaviorStyle != "当前行为" {
		t.Errorf("behavior_style = %q，期望「当前行为」", got.Personality.BehaviorStyle)
	}
	if got.Personality.ReplyStyle != "当前风格" {
		t.Errorf("reply_style = %q，期望「当前风格」", got.Personality.ReplyStyle)
	}
	// 群聊提示词也必须跟着切 —— 否则换了人设但语气约束还是旧的。
	if got.Chat.Style.GroupChatPrompt != "当前群聊提示" {
		t.Errorf("group_chat_prompt = %q，期望「当前群聊提示」", got.Chat.Style.GroupChatPrompt)
	}
	if got.Personality.SelectedProfile != "甲" {
		t.Errorf("selected = %q，期望 甲", got.Personality.SelectedProfile)
	}
}

// TestPersonalityApplyUnknownIs404 守「人设名拼错报 404 而不是静默成功」。
//
// 静默成功会让用户以为切换生效了，而实际行为一点没变（AGENTS 第 50 条同款）。
func TestPersonalityApplyUnknownIs404(t *testing.T) {
	env, _ := personalityEnv(t)
	resp, body := env.do(http.MethodPost, "/api/config/personality/apply", `{"name":"不存在的人设"}`)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("状态码 = %d，期望 404，body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "不存在") {
		t.Errorf("错误信息应说清是「不存在」：%s", body)
	}
}

// TestPersonalityDeleteKeepsCurrentFields 守「删正在用的那套不清空当前字段」。
//
// 删掉的是**库里的备份**；当前生效的人设是另一份数据（运行时字段）。
// 如果删除顺手清空当前字段，用户「删掉旧备份」就会把自己的性格清掉。
func TestPersonalityDeleteKeepsCurrentFields(t *testing.T) {
	env, _ := personalityEnv(t)

	if resp, body := env.do(http.MethodPost, "/api/config/personality/save", `{"name":"甲"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("保存失败: %s", body)
	}

	resp, body := env.do(http.MethodDelete, "/api/config/personality?id=甲", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("删除状态码 = %d，body=%s", resp.StatusCode, body)
	}

	got := env.s.cfg.Get()
	if got.Personality.Personality != "当前人格" {
		t.Errorf("删除备份不该清空当前人格，实际 %q", got.Personality.Personality)
	}
	// SelectedProfile 要清掉：它指向一个已经不存在的人设，
	// 留着会让界面显示「当前使用：甲」而库里没有甲。
	if got.Personality.SelectedProfile != "" {
		t.Errorf("删除当前人设后 selected 应为空，实际 %q", got.Personality.SelectedProfile)
	}
}

// TestPersonalityDeleteUnknownIs404 守「删不存在的人设报 404」。
func TestPersonalityDeleteUnknownIs404(t *testing.T) {
	env, _ := personalityEnv(t)
	resp, body := env.do(http.MethodDelete, "/api/config/personality?id=没有这个", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("状态码 = %d，期望 404，body=%s", resp.StatusCode, body)
	}
}

// TestPersonalityRejectsGetForWrite 守写接口不接受 GET。
//
// 与删除类接口同款理由（AGENTS 第 64 条）：浏览器预取、爬虫扫到链接
// 都会触发 GET，一个 GET 就把人设切了是无法接受的。
func TestPersonalityRejectsGetForWrite(t *testing.T) {
	env, _ := personalityEnv(t)
	for _, path := range []string{"/api/config/personality/save", "/api/config/personality/apply"} {
		resp, _ := env.do(http.MethodGet, path, "")
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s 的 GET 状态码 = %d，期望 405", path, resp.StatusCode)
		}
	}
}

// TestPersonalityRoutesRequireAuth 守三个新接口都要登录。
//
// routes() 是手写注册，最容易漏 requireAuth（AGENTS 第 64 条）。
func TestPersonalityRoutesRequireAuth(t *testing.T) {
	env := newTestEnv(t, envOptions{})
	// 故意不登录。
	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "/api/config/personality"},
		{http.MethodPost, "/api/config/personality/save"},
		{http.MethodPost, "/api/config/personality/apply"},
		{http.MethodDelete, "/api/config/personality?id=x"},
	} {
		resp, _ := env.do(tc.method, tc.path, "")
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s 未登录状态码 = %d，期望 401", tc.method, tc.path, resp.StatusCode)
		}
	}
}
// ============ 学习黑名单 ============

// TestLearningBlacklistRoundTrip 守「整表替换能存能读」。
func TestLearningBlacklistRoundTrip(t *testing.T) {
	env, _ := personalityEnv(t)

	resp, body := env.do(http.MethodPost, "/api/config/learning/blacklist",
		`{"items":[{"platform":"qq","user_id":"u1"},{"platform":"qq","user_id":"u2"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("写入状态码 = %d，body=%s", resp.StatusCode, body)
	}

	resp, body = env.do(http.MethodGet, "/api/config/learning/blacklist", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("读取状态码 = %d，body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), `"user_id":"u1"`) ||
		!strings.Contains(string(body), `"user_id":"u2"`) {
		t.Errorf("名单没存进去：%s", body)
	}

	// 整表替换：再提交一条，原来两条应该都没了。
	if resp, body := env.do(http.MethodPost, "/api/config/learning/blacklist",
		`{"items":[{"platform":"qq","user_id":"u3"}]}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("第二次写入失败: %s", body)
	}
	got := env.s.cfg.Get().Learning.LearningBlacklist
	if len(got) != 1 || got[0].UserID != "u3" {
		t.Errorf("整表替换后 = %+v，期望只剩 u3", got)
	}
}

// TestLearningBlacklistRejectsInvalid 守「整表替换要么全生效要么全不生效」。
//
// 逐条校验的价值就在这里：第 2 条有错时，第 1 条也不能写进去 ——
// 否则用户看到「保存失败」但名单其实被改了一半。
func TestLearningBlacklistRejectsInvalid(t *testing.T) {
	env, _ := personalityEnv(t)

	// 先存一条合法的。
	if resp, _ := env.do(http.MethodPost, "/api/config/learning/blacklist",
		`{"items":[{"platform":"qq","user_id":"keep-me"}]}`); resp.StatusCode != http.StatusOK {
		t.Fatal("初始写入失败")
	}

	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"platform 为空", `{"items":[{"platform":"","user_id":"u"}]}`, "platform 不能为空"},
		{"user_id 为空", `{"items":[{"platform":"qq","user_id":"  "}]}`, "user_id 不能为空"},
		{"同平台同用户重复", `{"items":[{"platform":"qq","user_id":"dup"},{"platform":"qq","user_id":"dup"}]}`, "重复"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := env.do(http.MethodPost, "/api/config/learning/blacklist", tc.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("状态码 = %d，期望 400，body=%s", resp.StatusCode, body)
			}
			if !strings.Contains(string(body), tc.want) {
				t.Errorf("错误信息应含 %q，实际 %s", tc.want, body)
			}
			// 失败后原名单必须原封不动。
			got := env.s.cfg.Get().Learning.LearningBlacklist
			if len(got) != 1 || got[0].UserID != "keep-me" {
				t.Errorf("校验失败时不该改动名单，实际 %+v", got)
			}
		})
	}
}

// TestLearningBlacklistRejectsGetForWrite 与 TestLearningBlacklistRequiresAuth
// 守同款两条硬约束（方法与鉴权）。
func TestLearningBlacklistMethodAndAuth(t *testing.T) {
	// 未登录必须 401。
	anon := newTestEnv(t, envOptions{})
	resp, _ := anon.do(http.MethodGet, "/api/config/learning/blacklist", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("未登录 = %d，期望 401", resp.StatusCode)
	}

	// 已登录但不支持的方法必须 405。
	env, _ := personalityEnv(t)
	resp, _ = env.do(http.MethodPut, "/api/config/learning/blacklist", `{}`)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("PUT = %d，期望 405", resp.StatusCode)
	}
}