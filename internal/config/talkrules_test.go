package config

// 动态发言规则组的匹配测试。
//
// 对应参考 `common/utils/utils_config.py:513-604` 的三层优先级算法。
//
// 这条逻辑「错了不报错」的特征特别强：优先级算错只会让
// 「某个群在该少说话的时段话很多」，而用户以为是模型不听话。
// 所以下面把每个优先级档位、每个边界都单独钉一条。

import (
	"testing"
	"time"
)

// at 构造一个本地时间（只关心时分）。
func at(hour, minute int) time.Time {
	return time.Date(2026, 11, 27, hour, minute, 0, 0, time.Local)
}

// matchRules 构造一组规则并跑匹配。
func matchRules(rules []TalkRule, platform, targetID string, isGroup bool, now time.Time) (float64, bool) {
	g := TalkRuleGroups{
		ActiveGroup: DefaultTalkRuleGroupName,
		Groups:      []TalkRuleGroup{{Name: DefaultTalkRuleGroupName, Rules: rules}},
	}
	return g.MatchTalkValue(platform, targetID, isGroup, now)
}

// TestTalkRuleExactGroupWins 守「平台 + 群号都精确」的优先级 5 最高。
//
// 这是最具体的一类规则：「这个群」。
func TestTalkRuleExactGroupWins(t *testing.T) {
	rules := []TalkRule{
		// 兜底规则：任何群 0.9
		{Enabled: true, RuleType: TalkRuleTypeGroup, Value: 0.9},
		// 通配平台：0.7
		{Enabled: true, Platform: "*", RuleType: TalkRuleTypeGroup, Value: 0.7},
		// 精确：这个群 0.1
		{Enabled: true, Platform: "qq", ItemID: "g1", RuleType: TalkRuleTypeGroup, Value: 0.1},
	}
	v, ok := matchRules(rules, "qq", "g1", true, at(12, 0))
	if !ok {
		t.Fatal("应有规则命中")
	}
	if v != 0.1 {
		t.Errorf("频率 = %v，期望 0.1（最精确的规则应赢）", v)
	}
}

// TestTalkRuleTargetPriorityLadder 逐个档位验证目标优先级。
//
// 五档：5 精确 > 4 通配 > 3 单维 > 1 兜底 > 0 不匹配。
func TestTalkRuleTargetPriorityLadder(t *testing.T) {
	cases := []struct {
		name     string
		rule     TalkRule
		platform string
		targetID string
		want     int
	}{
		{"都留空=兜底", TalkRule{}, "qq", "g1", 1},
		{"平台+群号精确", TalkRule{Platform: "qq", ItemID: "g1"}, "qq", "g1", 5},
		{"平台精确+群号通配", TalkRule{Platform: "qq", ItemID: "*"}, "qq", "g1", 4},
		{"平台通配+群号精确", TalkRule{Platform: "*", ItemID: "g1"}, "qq", "g1", 4},
		{"只平台", TalkRule{Platform: "qq"}, "qq", "g1", 3},
		{"只群号", TalkRule{ItemID: "g1"}, "qq", "g1", 3},
		{"平台不匹配", TalkRule{Platform: "telegram", ItemID: "g1"}, "qq", "g1", 0},
		{"群号不匹配", TalkRule{Platform: "qq", ItemID: "g9"}, "qq", "g1", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := talkRuleTargetPriority(tc.rule, tc.platform, tc.targetID); got != tc.want {
				t.Errorf("优先级 = %d，期望 %d", got, tc.want)
			}
		})
	}
}

// TestTalkRuleTimePriorityLadder 验证时间段优先级。
func TestTalkRuleTimePriorityLadder(t *testing.T) {
	now := at(23, 30)
	cases := []struct {
		name string
		time string
		want int
	}{
		{"空=兜底", "", 1},
		{"星号=全天", "*", 3},
		{"区间内", "23:00-23:59", 2},
		{"区间外", "08:00-09:00", 0},
		{"跨零点-落在前半段", "23:00-02:00", 2},
		{"格式错=永不命中", "晚上", 0},
		{"小时越界=永不命中", "25:00-26:00", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := talkRuleTimePriority(tc.time, now.Hour()*60+now.Minute()); got != tc.want {
				t.Errorf("优先级 = %d，期望 %d", got, tc.want)
			}
		})
	}
}

// TestTalkRuleCrossMidnight 守跨零点的两个方向。
//
// 「23:00-02:00 少说话」是用户最常写的一条，而它的两个边界
// （23:30 命中、01:30 也命中）在朴素实现里最容易被写错成
// `start <= now <= end`（那样 23:30 会落空）。
func TestTalkRuleCrossMidnight(t *testing.T) {
	rules := []TalkRule{{
		Enabled: true, Platform: "qq", ItemID: "g1",
		RuleType: TalkRuleTypeGroup, Time: "23:00-02:00", Value: 0.05,
	}}

	for _, tc := range []struct {
		hour, minute int
		wantHit      bool
	}{
		{23, 30, true},
		{0, 30, true},
		{1, 59, true},
		{2, 0, true}, // 端点包含（参考用 <=）
		{12, 0, false},
		{22, 59, false},
	} {
		v, ok := matchRules(rules, "qq", "g1", true, at(tc.hour, tc.minute))
		if ok != tc.wantHit {
			t.Errorf("%02d:%02d 命中 = %v，期望 %v（频率 %v）", tc.hour, tc.minute, ok, tc.wantHit, v)
		}
	}
}

// TestTalkRuleTargetBeatsTime 守「先比目标精度、再比时间精度」。
//
// 反过来（先时间后目标）会让「全天的精确群规则」输给
// 「时段内的兜底规则」—— 而用户的直觉是「我说的那个群」更具体。
func TestTalkRuleTargetBeatsTime(t *testing.T) {
	rules := []TalkRule{
		// 兜底规则 + 具体时段（目标 1、时间 2）
		{Enabled: true, RuleType: TalkRuleTypeGroup, Time: "12:00-13:00", Value: 0.9},
		// 精确群 + 全天（目标 5、时间 3）
		{Enabled: true, Platform: "qq", ItemID: "g1", RuleType: TalkRuleTypeGroup, Time: "*", Value: 0.1},
	}
	v, ok := matchRules(rules, "qq", "g1", true, at(12, 30))
	if !ok {
		t.Fatal("应有规则命中")
	}
	if v != 0.1 {
		t.Errorf("频率 = %v，期望 0.1（目标精度优先于时间精度）", v)
	}
}

// TestTalkRuleSamePriorityKeepsFirst 守「同优先级保留先命中的」。
//
// 对齐参考 `if priority <= selected_priority: continue` ——
// 这使规则列表的顺序成为同优先级下的决胜依据（组内顺序有意义）。
func TestTalkRuleSamePriorityKeepsFirst(t *testing.T) {
	rules := []TalkRule{
		{Enabled: true, Platform: "qq", ItemID: "g1", RuleType: TalkRuleTypeGroup, Value: 0.2},
		{Enabled: true, Platform: "qq", ItemID: "g1", RuleType: TalkRuleTypeGroup, Value: 0.8},
	}
	v, _ := matchRules(rules, "qq", "g1", true, at(12, 0))
	if v != 0.2 {
		t.Errorf("频率 = %v，期望 0.2（同优先级保留第一条）", v)
	}
}

// TestTalkRuleDisabledIsSkipped 守「关闭的规则保留但不参与匹配」。
//
// 参考的字段说明：「关闭时保留该规则，但不参与查看频率匹配」。
// 保留（而不是删除）是因为「临时关一条」比「删了再手写回来」常见得多。
func TestTalkRuleDisabledIsSkipped(t *testing.T) {
	rules := []TalkRule{
		{Enabled: false, Platform: "qq", ItemID: "g1", RuleType: TalkRuleTypeGroup, Value: 0.1},
	}
	if _, ok := matchRules(rules, "qq", "g1", true, at(12, 0)); ok {
		t.Error("关闭的规则不该命中")
	}
}

// TestTalkRuleGroupVsPrivate 守「规则按群聊/私聊分隔」。
func TestTalkRuleGroupVsPrivate(t *testing.T) {
	rules := []TalkRule{
		{Enabled: true, Platform: "qq", ItemID: "x1", RuleType: TalkRuleTypeGroup, Value: 0.1},
	}
	// 当作私聊查同一个 targetID：不该命中群聊规则。
	if _, ok := matchRules(rules, "qq", "x1", false, at(12, 0)); ok {
		t.Error("群聊规则不该匹配私聊会话")
	}
}

// TestTalkRuleNoMatchFallsBack 守「没规则命中时返回 false」。
//
// 调用方据此退回全局 talk_value —— **不能返回 0**，
// 那会让「没配规则」变成「完全不说话」。
func TestTalkRuleNoMatchFallsBack(t *testing.T) {
	v, ok := matchRules(nil, "qq", "g1", true, at(12, 0))
	if ok {
		t.Errorf("空规则表不该命中，实际 %v", v)
	}

	// 有规则但都不匹配。
	rules := []TalkRule{{Enabled: true, Platform: "qq", ItemID: "other", RuleType: TalkRuleTypeGroup, Value: 0.1}}
	if _, ok := matchRules(rules, "qq", "g1", true, at(12, 0)); ok {
		t.Error("不匹配的规则不该命中")
	}
}

// TestTalkRuleValueClamped 守「频率钳到 [0,1]」。
func TestTalkRuleValueClamped(t *testing.T) {
	for _, tc := range []struct{ in, want float64 }{
		{-0.5, 0},
		{1.5, 1},
		{0.5, 0.5},
	} {
		v, _ := matchRules([]TalkRule{{
			Enabled: true, RuleType: TalkRuleTypeGroup, Value: tc.in,
		}}, "qq", "g1", true, at(12, 0))
		if v != tc.want {
			t.Errorf("value=%v 钳制后 = %v，期望 %v", tc.in, v, tc.want)
		}
	}
}

// TestTalkRuleActiveGroupSwitch 守「切换规则组」。
//
// 多组的意义是「整套切换」：工作日一套、周末一套。
func TestTalkRuleActiveGroupSwitch(t *testing.T) {
	g := TalkRuleGroups{
		ActiveGroup: "周末",
		Groups: []TalkRuleGroup{
			{Name: "工作日", Rules: []TalkRule{{Enabled: true, RuleType: TalkRuleTypeGroup, Value: 0.1}}},
			{Name: "周末", Rules: []TalkRule{{Enabled: true, RuleType: TalkRuleTypeGroup, Value: 0.9}}},
		},
	}
	v, ok := g.MatchTalkValue("qq", "g1", true, at(12, 0))
	if !ok || v != 0.9 {
		t.Errorf("应使用「周末」组（0.9），实际 %v/%v", v, ok)
	}

	// 切到工作日。
	g.ActiveGroup = "工作日"
	v, _ = g.MatchTalkValue("qq", "g1", true, at(12, 0))
	if v != 0.1 {
		t.Errorf("切换后应为 0.1，实际 %v", v)
	}
}

// TestTalkRuleEmptyActiveGroupUsesDefault 守「空组名视为默认组」。
func TestTalkRuleEmptyActiveGroupUsesDefault(t *testing.T) {
	g := TalkRuleGroups{
		ActiveGroup: "",
		Groups: []TalkRuleGroup{
			{Name: DefaultTalkRuleGroupName, Rules: []TalkRule{{Enabled: true, RuleType: TalkRuleTypeGroup, Value: 0.3}}},
		},
	}
	v, ok := g.MatchTalkValue("qq", "g1", true, at(12, 0))
	if !ok || v != 0.3 {
		t.Errorf("空组名应视为默认组，实际 %v/%v", v, ok)
	}
}

// TestTalkValueForPrivatePath 守「私聊不看规则、只看暂停」。
//
// 对齐参考 `get_talk_value`：`if is_group_chat is False:
// return 0.0 if paused else 1.0` —— 在规则匹配之前就 return 了。
func TestTalkValueForPrivatePath(t *testing.T) {
	c := Default()
	// 就算配了群规则，私聊也不受影响。
	c.Chat.Timing.TalkRuleGroups = TalkRuleGroups{
		ActiveGroup: DefaultTalkRuleGroupName,
		Groups: []TalkRuleGroup{{Name: DefaultTalkRuleGroupName, Rules: []TalkRule{{
			Enabled: true, RuleType: TalkRuleTypeGroup, Value: 0.01,
		}}}},
	}

	if got := c.TalkValueFor("qq", "u1", false, at(12, 0)); got != 1 {
		t.Errorf("私聊未暂停时频率 = %v，期望 1", got)
	}

	c.Chat.Timing.PrivateReplyPaused = true
	if got := c.TalkValueFor("qq", "u1", false, at(12, 0)); got != 0 {
		t.Errorf("私聊暂停时频率 = %v，期望 0", got)
	}

	// 单聊规则覆盖全局。
	c.Chat.Timing.PrivateReplyPauseRules = []PrivateReplyPauseRule{
		{Platform: "qq", UserID: "u1", Paused: false},
	}
	if got := c.TalkValueFor("qq", "u1", false, at(12, 0)); got != 1 {
		t.Errorf("单聊规则 paused=false 应覆盖全局，实际 %v", got)
	}
}

// TestTalkValueForGroupUsesRules 守「群聊走规则、无命中退全局」。
func TestTalkValueForGroupUsesRules(t *testing.T) {
	c := Default()
	c.Chat.Timing.TalkValue = 0.5

	// 无规则：退全局。
	if got := c.TalkValueFor("qq", "g1", true, at(12, 0)); got != 0.5 {
		t.Errorf("无规则时 = %v，期望全局 0.5", got)
	}

	// 有匹配规则：用规则值。
	c.Chat.Timing.TalkRuleGroups = TalkRuleGroups{
		ActiveGroup: DefaultTalkRuleGroupName,
		Groups: []TalkRuleGroup{{Name: DefaultTalkRuleGroupName, Rules: []TalkRule{{
			Enabled: true, Platform: "qq", ItemID: "g1", RuleType: TalkRuleTypeGroup, Value: 0.1,
		}}}},
	}
	if got := c.TalkValueFor("qq", "g1", true, at(12, 0)); got != 0.1 {
		t.Errorf("有规则时 = %v，期望 0.1", got)
	}
	// 别的群仍退全局。
	if got := c.TalkValueFor("qq", "g2", true, at(12, 0)); got != 0.5 {
		t.Errorf("别的群 = %v，期望全局 0.5", got)
	}
}