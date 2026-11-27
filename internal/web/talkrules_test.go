package web

// 动态发言规则组的接口测试。
//
// 对应参考 1.4.3：「支持创建、复制和切换动态发言规则组，
// 可单独关闭组内规则」。
//
// 四个动作各守一条硬约束：
//   - 创建/复制：重名必须拒绝（组名是切换的唯一键）；
//   - 删除：默认组不许删、删掉当前生效组要退回默认组；
//   - 切换：指向不存在的组必须报 404，不能静默成功；
//   - 整表替换：只替换指定组，不动别的组。

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
)

// talkEnv 准备一个带默认组的测试环境。
func talkEnv(t *testing.T) *testEnv {
	t.Helper()
	cfg := testConfig()
	cfg.Chat.Timing.TalkValue = 0.5
	cfg.Chat.Timing.TalkRuleGroups = config.TalkRuleGroups{
		ActiveGroup: config.DefaultTalkRuleGroupName,
		Groups: []config.TalkRuleGroup{
			{Name: config.DefaultTalkRuleGroupName, Rules: []config.TalkRule{{
				Enabled: true, Platform: "qq", ItemID: "g1",
				RuleType: config.TalkRuleTypeGroup, Value: 0.2,
			}}},
		},
	}
	env := newTestEnv(t, envOptions{cfg: cfg})
	env.loginOK()
	return env
}

// current 读当前生效的配置快照。
//
// **必须每次现读**：config.Store.Update 会换掉快照指针，
// 测试手里那个 cfg 是「启动时的那一份」，之后永远是旧值 ——
// 对着它断言会得出「保存没生效」的错误结论。
func current(env *testEnv) *config.Config { return env.s.cfg.Get() }

// TestTalkRulesList 守列表返回组 + 当前生效 + 默认组名。
func TestTalkRulesList(t *testing.T) {
	env := talkEnv(t)

	resp, body := env.do(http.MethodGet, "/api/config/talkrules", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", resp.StatusCode, body)
	}

	var out struct {
		Groups       []struct {
			Name  string `json:"name"`
			Rules []struct {
				ItemID string  `json:"item_id"`
				Value  float64 `json:"value"`
			} `json:"rules"`
		} `json:"groups"`
		Active       string  `json:"active"`
		DefaultGroup string  `json:"default_group"`
		TalkValue    float64 `json:"talk_value"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("解析失败: %v，body=%s", err, body)
	}
	if len(out.Groups) != 1 {
		t.Fatalf("组数 = %d，期望 1", len(out.Groups))
	}
	if out.Groups[0].Name != config.DefaultTalkRuleGroupName {
		t.Errorf("组名 = %q", out.Groups[0].Name)
	}
	if len(out.Groups[0].Rules) != 1 || out.Groups[0].Rules[0].ItemID != "g1" {
		t.Errorf("规则没读出来: %+v", out.Groups[0].Rules)
	}
	if out.Active != config.DefaultTalkRuleGroupName {
		t.Errorf("active = %q", out.Active)
	}
	if out.TalkValue != 0.5 {
		t.Errorf("talk_value = %v，期望 0.5（界面要显示兜底值）", out.TalkValue)
	}
}

// TestTalkRulesReplaceOneGroup 守「只替换指定组，不动别的组」。
//
// 这是整表替换接口最容易被误用成「替换全部」的地方。
func TestTalkRulesReplaceOneGroup(t *testing.T) {
	env := talkEnv(t)

	// 先建一个「周末」组。
	if resp, body := env.do(http.MethodPost, "/api/config/talkrules/group",
		`{"action":"create","name":"周末"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("创建组失败: %s", body)
	}
	t.Logf("创建后 groups=%d", len(current(env).Chat.Timing.TalkRuleGroups.Groups))

	// 只替换「周末」的规则。
	resp, body := env.do(http.MethodPost, "/api/config/talkrules",
		`{"group":"周末","rules":[{"enabled":true,"platform":"qq","item_id":"g1","rule_type":"group","value":0.9}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("替换失败: %s", body)
	}

	got := current(env).Chat.Timing.TalkRuleGroups
	if len(got.Groups) != 2 {
		t.Fatalf("组数 = %d，期望 2（不该被替换掉别的组）", len(got.Groups))
	}
	// 默认组的规则必须原封不动。
	var def *config.TalkRuleGroup
	for i := range got.Groups {
		if got.Groups[i].Name == config.DefaultTalkRuleGroupName {
			def = &got.Groups[i]
		}
	}
	if def == nil || len(def.Rules) != 1 || def.Rules[0].Value != 0.2 {
		t.Errorf("默认组的规则被改动了: %+v", def)
	}
}

// TestTalkRulesReplaceValidates 守三条逐条校验。
func TestTalkRulesReplaceValidates(t *testing.T) {
	env := talkEnv(t)

	cases := []struct {
		name string
		body string
		want string
	}{
		{"类型非法", `{"rules":[{"rule_type":"随便","value":0.5}]}`, "只能是 group 或 private"},
		{"频率越界", `{"rules":[{"rule_type":"group","value":2}]}`, "必须在 0 到 1 之间"},
		{"时间格式错", `{"rules":[{"rule_type":"group","value":0.5,"time":"晚上"}]}`, "无法解析"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := env.do(http.MethodPost, "/api/config/talkrules", tc.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("状态码 = %d，期望 400，body=%s", resp.StatusCode, body)
			}
			if !strings.Contains(string(body), tc.want) {
				t.Errorf("错误信息应含 %q，实际 %s", tc.want, body)
			}
		})
	}
}

// TestTalkRulesReplaceAcceptsValidTimeFormats 守合法时间格式都能存。
func TestTalkRulesReplaceAcceptsValidTimeFormats(t *testing.T) {
	env := talkEnv(t)

	for _, timeRange := range []string{"", "*", "23:00-02:00", "08:00-12:00"} {
		resp, body := env.do(http.MethodPost, "/api/config/talkrules",
			`{"rules":[{"rule_type":"group","value":0.5,"time":"`+timeRange+`"}]}`)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("时间段 %q 应被接受，状态码 %d，body=%s", timeRange, resp.StatusCode, body)
		}
	}
}

// TestTalkRuleGroupCopy 守复制动作（参考明确列出的用法）。
//
// 「从默认复制一份改成周末版」比「从零手写十条规则」现实得多。
func TestTalkRuleGroupCopy(t *testing.T) {
	env := talkEnv(t)

	resp, body := env.do(http.MethodPost, "/api/config/talkrules/group",
		`{"action":"copy","from":"默认","name":"周末"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("复制失败: %s", body)
	}

	var weekend *config.TalkRuleGroup
	for i := range current(env).Chat.Timing.TalkRuleGroups.Groups {
		if current(env).Chat.Timing.TalkRuleGroups.Groups[i].Name == "周末" {
			weekend = &current(env).Chat.Timing.TalkRuleGroups.Groups[i]
		}
	}
	if weekend == nil {
		t.Fatal("复制出的组不存在")
	}
	if len(weekend.Rules) != 1 || weekend.Rules[0].ItemID != "g1" {
		t.Errorf("复制应带上源组的规则: %+v", weekend.Rules)
	}

	// 复制出来的是独立副本：改它不该影响源组。
	weekend.Rules[0].Value = 0.99
	if current(env).Chat.Timing.TalkRuleGroups.Groups[0].Rules[0].Value == 0.99 {
		t.Error("复制是浅拷贝，改副本影响了源组")
	}
}

// TestTalkRuleGroupRejectsDuplicate 守重名拒绝（组名是切换的唯一键）。
func TestTalkRuleGroupRejectsDuplicate(t *testing.T) {
	env := talkEnv(t)
	resp, body := env.do(http.MethodPost, "/api/config/talkrules/group",
		`{"action":"create","name":"默认"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("重名应被拒，状态码 = %d，body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "已存在") {
		t.Errorf("应说清是重名：%s", body)
	}
}

// TestTalkRuleGroupDeleteDefaultRefused 守默认组不许删。
func TestTalkRuleGroupDeleteDefaultRefused(t *testing.T) {
	env := talkEnv(t)
	resp, body := env.do(http.MethodPost, "/api/config/talkrules/group",
		`{"action":"delete","name":"默认"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("删默认组应被拒，状态码 = %d，body=%s", resp.StatusCode, body)
	}
}

// TestTalkRuleGroupDeleteActiveFallsBack 守「删掉当前生效组 → 退回默认组」。
//
// 不退回的话 ActiveGroup 指向不存在的组，规则匹配返回空 ——
// 表现是「删了一个组，所有规则都不生效了」。
func TestTalkRuleGroupDeleteActiveFallsBack(t *testing.T) {
	env := talkEnv(t)

	// 建「周末」并切过去。
	env.do(http.MethodPost, "/api/config/talkrules/group", `{"action":"create","name":"周末"}`)
	if resp, body := env.do(http.MethodPost, "/api/config/talkrules/active",
		`{"name":"周末"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("切换失败: %s", body)
	}
	if current(env).Chat.Timing.TalkRuleGroups.ActiveGroup != "周末" {
		t.Fatalf("切换没生效: %q", current(env).Chat.Timing.TalkRuleGroups.ActiveGroup)
	}

	// 删掉它。
	if resp, body := env.do(http.MethodPost, "/api/config/talkrules/group",
		`{"action":"delete","name":"周末"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("删除失败: %s", body)
	}
	if got := current(env).Chat.Timing.TalkRuleGroups.ActiveGroup; got != config.DefaultTalkRuleGroupName {
		t.Errorf("删掉当前组后 active = %q，期望退回默认组", got)
	}
}

// TestTalkRuleActiveUnknownIs404 守切换不存在的组报 404。
//
// 静默成功会让用户以为切换生效了，而实际规则一条都没变
// （与「人设名拼错」同款，AGENTS 第 50 条）。
func TestTalkRuleActiveUnknownIs404(t *testing.T) {
	env := talkEnv(t)
	resp, body := env.do(http.MethodPost, "/api/config/talkrules/active", `{"name":"不存在的组"}`)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("状态码 = %d，期望 404，body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "不存在") {
		t.Errorf("应说清是不存在：%s", body)
	}
}

// TestTalkRuleGroupUnknownAction 守未知动作被拒。
func TestTalkRuleGroupUnknownAction(t *testing.T) {
	env := talkEnv(t)
	resp, body := env.do(http.MethodPost, "/api/config/talkrules/group",
		`{"action":"随便写","name":"x"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("状态码 = %d，期望 400，body=%s", resp.StatusCode, body)
	}
}

// TestTalkRulesRoutesAuthAndMethod 守鉴权与方法限定。
//
// routes() 是手写注册，最容易漏 requireAuth（AGENTS 第 64 条）。
func TestTalkRulesRoutesAuthAndMethod(t *testing.T) {
	// 未登录 401。
	anon := newTestEnv(t, envOptions{})
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/config/talkrules"},
		{http.MethodPost, "/api/config/talkrules"},
		{http.MethodPost, "/api/config/talkrules/group"},
		{http.MethodPost, "/api/config/talkrules/active"},
	} {
		resp, _ := anon.do(tc.method, tc.path, "")
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s 未登录 = %d，期望 401", tc.method, tc.path, resp.StatusCode)
		}
	}

	// 已登录但方法不对 405。
	env := talkEnv(t)
	for _, tc := range []struct{ method, path string }{
		{http.MethodPut, "/api/config/talkrules"},
		{http.MethodGet, "/api/config/talkrules/group"},
		{http.MethodGet, "/api/config/talkrules/active"},
	} {
		resp, _ := env.do(tc.method, tc.path, "")
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d，期望 405", tc.method, tc.path, resp.StatusCode)
		}
	}
}