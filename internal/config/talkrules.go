package config

// 动态发言频率规则组的匹配。
//
// 对应参考实现：
//   - `official_configs.py:448-578` 的 TalkRulesItem / TalkRuleGroup / TalkRuleGroups
//   - `common/utils/utils_config.py:466-604` 的 get_talk_value 匹配算法
//
// # 它解决什么问题
//
// 只有单一 `talk_value` 时，用户没办法表达「这个群晚上少说话」「那个群基本别插嘴」
// 「私聊的朋友照常回」。1.4.3 的 changelog 把它列为主要功能：
//
//	「聊天：支持创建、复制和切换动态发言规则组，可单独关闭组内规则。」
//
// # 匹配算法（三层优先级，逐条照抄）
//
// 最终优先级是 **(目标优先级, 时间段优先级)** 的字典序比较，取最大者：
//
//	目标优先级（5 > 4 > 3 > 1）：
//	  5 = 平台 + 聊天流 ID 都精确指定
//	  4 = 含通配符（`*`）
//	  3 = 只指定了平台或只指定了聊天流 ID（另一个留空）
//	  1 = 平台与聊天流 ID 都留空（兜底规则）
//
//	时间段优先级（3 > 2 > 1）：
//	  3 = `*`（全天）
//	  2 = 具体时间段且当前时间落在区间内（支持跨零点，如 23:00-02:00）
//	  1 = 空（兜底）
//
// **顺序很重要**：先按目标精度、再按时间精度。
// 反过来（先时间后目标）会让「一个全天的精确群规则」输给
// 「一个时段内的兜底规则」—— 而用户的直觉是「我说的那个群」更具体。
//
// # 我们没做的部分
//
// 参考的 `_talk_rule_target_priority` 支持「按 (platform, item_id) 反查
// 真实存在的会话、展开成一组 session_id」（`resolve_existing_session_ids`），
// 用于「留空 item_id 表示该平台的所有群」这种模糊匹配。
// 我们**不支持**这条：它需要遍历会话表，而我们的 talk_value 是
// 每会话独立计算的（`Runtime.effectiveFrequency`），此时手里已经有
// 确切的 sessionID 与 targetID，不需要反查。
// 所以优先级 4 的「通配符」在实现里只覆盖 `platform="*"` 或 `item_id="*"`。

import (
	"strconv"
	"strings"
	"time"
)

// TalkRule 是一条动态发言频率规则。
//
// 对应参考 `TalkRulesItem`（official_configs.py:448-524）。
type TalkRule struct {
	// Enabled 关闭时保留该规则，但不参与频率匹配。
	Enabled bool `toml:"enabled"`
	// Platform 是规则作用的平台；留空表示不限定平台，`*` 表示任意平台。
	Platform string `toml:"platform"`
	// ItemID 是群号或用户 ID；留空表示不限定聊天，`*` 表示任意聊天。
	ItemID string `toml:"item_id"`
	// RuleType 是群聊还是私聊（group / private）。
	RuleType string `toml:"rule_type"`
	// Time 是生效时间段：留空为兜底，`*` 为全天，也可填 `23:00-02:00`。
	Time string `toml:"time"`
	// Value 是该规则下的查看概率（0~1）；0 表示不主动查看。
	Value float64 `toml:"value"`
}

// TalkRuleGroup 是一组规则。
//
// 对应参考 `TalkRuleGroup`：组名 + 规则列表，
// **顺序用于相同优先级下的匹配**（先出现的先赢，因为
// `_select_talk_rule_value` 用 `priority <= selected_priority` 跳过，
// 即同优先级时保留先命中的那条）。
type TalkRuleGroup struct {
	Name  string     `toml:"name"`
	Rules []TalkRule `toml:"rules"`
}

// TalkRuleGroups 是全部规则组 + 当前生效的那个。
//
// 对应参考 `TalkRuleGroups`。多个组的意义是「整套切换」：
// 工作日用一套、周末用另一套，切的时候改 `active_group` 一行。
type TalkRuleGroups struct {
	// ActiveGroup 是当前生效的规则组名称。
	ActiveGroup string `toml:"active_group"`
	// Groups 是已保存的规则组。
	Groups []TalkRuleGroup `toml:"groups"`
}

// DefaultTalkRuleGroupName 是默认组名，对齐参考
// `DEFAULT_TALK_RULE_GROUP_NAME = "默认"`。
const DefaultTalkRuleGroupName = "默认"

// RuleType 取值。
const (
	TalkRuleTypeGroup   = "group"
	TalkRuleTypePrivate = "private"
)

// ActiveRules 返回当前生效组的规则列表。
//
// 找不到 ActiveGroup 时返回空列表而不是报错：
// 那时该走的路径是「用全局 talk_value 兜底」，
// 而不是让整个会话无法判断要不要说话。
func (g TalkRuleGroups) ActiveRules() []TalkRule {
	if len(g.Groups) == 0 {
		return nil
	}
	// 空 ActiveGroup 视为默认组（与参考一致：默认组名就是 "默认"）。
	name := strings.TrimSpace(g.ActiveGroup)
	if name == "" {
		name = DefaultTalkRuleGroupName
	}
	for _, group := range g.Groups {
		if strings.TrimSpace(group.Name) == name {
			return group.Rules
		}
	}
	return nil
}

// MatchTalkValue 按规则组计算某个会话当前生效的查看频率。
//
// 返回 (value, true) 表示有规则命中；(0, false) 表示没有规则生效，
// 调用方应退回全局 talk_value —— **不能返回 0**，
// 那会让「没配规则」变成「完全不说话」。
//
// 参数：
//   - platform：会话平台（如 "qq"）
//   - targetID：群号或私聊用户 ID
//   - isGroup：是否群聊
//   - now：当前本地时间（时间段判定用）
func (g TalkRuleGroups) MatchTalkValue(platform, targetID string, isGroup bool, now time.Time) (float64, bool) {
	rules := g.ActiveRules()
	if len(rules) == 0 {
		return 0, false
	}

	platform = strings.ToLower(strings.TrimSpace(platform))
	targetID = strings.TrimSpace(targetID)
	nowMin := now.Hour()*60 + now.Minute()

	bestTarget, bestTime := 0, 0
	var bestValue float64
	found := false

	for _, rule := range rules {
		if !rule.Enabled {
			continue
		}
		wantGroup := strings.ToLower(strings.TrimSpace(rule.RuleType)) != TalkRuleTypePrivate
		if wantGroup != isGroup {
			continue
		}

		targetPriority := talkRuleTargetPriority(rule, platform, targetID)
		if targetPriority == 0 {
			continue
		}
		timePriority := talkRuleTimePriority(rule.Time, nowMin)
		if timePriority == 0 {
			continue
		}

		// 字典序比较：(目标精度, 时间精度)。
		//
		// 用 `<=` 跳过而不是 `<`：同优先级时**保留先命中的那条**，
		// 与参考 `if priority <= selected_priority: continue` 一致 ——
		// 这使「规则列表的顺序」成为同优先级下的决胜依据（组内顺序有意义）。
		if found && !talkPriorityGreater(targetPriority, timePriority, bestTarget, bestTime) {
			continue
		}
		bestTarget, bestTime = targetPriority, timePriority
		bestValue = clamp01(rule.Value)
		found = true
	}
	return bestValue, found
}

// talkRuleTargetPriority 计算规则的「目标精度」。
//
// 逐条对齐参考 `_talk_rule_target_priority`（utils_config.py:513-540）：
//
//	平台与聊天流 ID 都留空          → 1（兜底）
//	含通配符 `*`                    → 4
//	平台与 ID 都精确且都匹配         → 5
//	只指定了一个且匹配              → 3
//
// 不匹配返回 0（调用方跳过）。
func talkRuleTargetPriority(rule TalkRule, platform, targetID string) int {
	rulePlatform := strings.ToLower(strings.TrimSpace(rule.Platform))
	ruleItem := strings.TrimSpace(rule.ItemID)

	// 都留空 = 兜底规则，任何会话都匹配。
	if rulePlatform == "" && ruleItem == "" {
		return 1
	}

	hasWildcard := rulePlatform == "*" || ruleItem == "*"

	// 通配符：`*` 匹配任意值，留空表示「不限制这一维」。
	platformMatches := rulePlatform == "" || rulePlatform == "*" || rulePlatform == platform
	itemMatches := ruleItem == "" || ruleItem == "*" || ruleItem == targetID
	if !platformMatches || !itemMatches {
		return 0
	}

	if hasWildcard {
		return 4
	}
	if rulePlatform != "" && ruleItem != "" {
		return 5
	}
	// 只指定了一维（另一个留空）。
	return 3
}

// talkRuleTimePriority 计算规则的「时间段精度」。
//
// 逐条对齐参考 `_talk_rule_time_priority`（utils_config.py:553-566）：
//
//	空        → 1（兜底）
//	`*`       → 3（全天）
//	时间区间  → 2（且当前时间必须落在区间内，否则 0）
//
// 支持跨零点：`23:00-02:00` 在 23:30 与 01:30 都算命中。
func talkRuleTimePriority(ruleTime string, nowMin int) int {
	ruleTime = strings.TrimSpace(ruleTime)
	if ruleTime == "" {
		return 1
	}
	if ruleTime == "*" {
		return 3
	}

	start, end, ok := parseTalkTimeRange(ruleTime)
	if !ok {
		// 格式错的时间段当作「永不命中」而不是「兜底」：
		// 后者会让一条写错的规则悄悄接管全部时段，而用户以为自己限定了一段时间。
		return 0
	}
	if start <= end {
		if nowMin >= start && nowMin <= end {
			return 2
		}
		return 0
	}
	// 跨零点。
	if nowMin >= start || nowMin <= end {
		return 2
	}
	return 0
}

// parseTalkTimeRange 解析 `HH:MM-HH:MM` 成分钟数。
//
// 对齐参考 `parse_range`（utils_config.py:585-596）：解析失败返回 ok=false。
// 小时允许 0~23、分钟 0~59 —— 参考没做这个校验（`int()` 直接吃），
// 但 `25:00` 这种会让 `now_min` 永远对不上，表现是「规则静默失效」。
// 明确拒绝比静默不生效好。
func parseTalkTimeRange(s string) (start, end int, ok bool) {
	parts := strings.SplitN(s, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	start, ok1 := parseClockMinutes(parts[0])
	end, ok2 := parseClockMinutes(parts[1])
	if !ok1 || !ok2 {
		return 0, 0, false
	}
	return start, end, true
}

// parseClockMinutes 把 `HH:MM` 解析成「当天第几分钟」。
func parseClockMinutes(s string) (int, bool) {
	s = strings.TrimSpace(s)
	parts := strings.SplitN(s, ":", 2)
	if len(parts) != 2 {
		return 0, false
	}
	h, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || h < 0 || h > 23 {
		return 0, false
	}
	m, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

// talkPriorityGreater 判断 (a1,a2) 是否严格大于 (b1,b2)。
func talkPriorityGreater(a1, a2, b1, b2 int) bool {
	if a1 != b1 {
		return a1 > b1
	}
	return a2 > b2
}

// clamp01 把频率钳到 [0,1]。
//
// 参考的字段没有 ge/le 约束，值越界时 `min(1.0, frequency)` 在
// 抽签处兜住；但负数会一路传到 `SampleView` 的 `probability <= 0` 分支
// 变成「静默」—— 那是把「配错了」变成「不说话」。
// 在入口钳住，配错时的行为就可预期。
func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// ValidTalkTimeRange 判断时间段字符串能否被解析（导出给 web 层做校验用）。
//
// 导出它而不是让 web 层自己写一遍 parse：
// 两处口径分叉时的症状是「界面能存但运行时不认」——
// 规则静默不生效，而用户已经点了保存。
func ValidTalkTimeRange(s string) bool {
	_, _, ok := parseTalkTimeRange(strings.TrimSpace(s))
	return ok
}