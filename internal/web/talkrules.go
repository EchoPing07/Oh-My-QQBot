package web

// 动态发言规则组的读写接口。
//
// 对应参考 1.4.3 的主要功能：
//
//	「聊天：支持创建、复制和切换动态发言规则组，可单独关闭组内规则。」
//
// # 为什么单独一组接口
//
// 它是**两层嵌套列表**（组 → 规则），点分键平铺表单完全表达不了
// —— 与关键词规则、人设库、学习黑名单同款问题。
//
// # 三个动作对应参考的三件事
//
//	POST /api/config/talkrules/group       创建 / 复制 / 删除组
//	POST /api/config/talkrules             整表替换某个组的规则
//	POST /api/config/talkrules/active      切换当前生效的组
//
// 「复制」是参考明确列出的动作，也是这个功能真正的用法：
// 从「默认」复制一份改成周末版，比从零手写十条规则现实得多。

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
)

// talkRuleView 是一条规则的视图。
//
// 与 config.TalkRule 字段一一对应，但带 json tag ——
// config 里的结构体只有 toml tag（AGENTS 第 62 条）。
type talkRuleView struct {
	Enabled  bool    `json:"enabled"`
	Platform string  `json:"platform"`
	ItemID   string  `json:"item_id"`
	RuleType string  `json:"rule_type"`
	Time     string  `json:"time"`
	Value    float64 `json:"value"`
}

// talkGroupView 是一个规则组。
type talkGroupView struct {
	Name  string         `json:"name"`
	Rules []talkRuleView `json:"rules"`
}

// talkRulesResponse 是列表响应。
type talkRulesResponse struct {
	// Groups 是全部规则组。
	Groups []talkGroupView `json:"groups"`
	// Active 是当前生效的组名。
	Active string `json:"active"`
	// DefaultGroup 是默认组名，前端「重置」时用。
	DefaultGroup string `json:"default_group"`
	// TalkValue 是全局兜底频率，界面要显示「没有规则时用这个」。
	TalkValue float64 `json:"talk_value"`
}

// handleTalkRules 处理规则组的列表 / 整表替换。
func (s *Server) handleTalkRules(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.listTalkRules(w)
	case http.MethodPost:
		s.replaceTalkRules(w, r)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{
			"error": "只支持 GET / POST 方法",
		})
	}
}

func (s *Server) listTalkRules(w http.ResponseWriter) {
	cfg := s.cfg.Get()
	if cfg == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "配置不可用"})
		return
	}

	groups := make([]talkGroupView, 0, len(cfg.Chat.Timing.TalkRuleGroups.Groups))
	for _, g := range cfg.Chat.Timing.TalkRuleGroups.Groups {
		rules := make([]talkRuleView, 0, len(g.Rules))
		for _, rule := range g.Rules {
			rules = append(rules, talkRuleView{
				Enabled:  rule.Enabled,
				Platform: rule.Platform,
				ItemID:   rule.ItemID,
				RuleType: rule.RuleType,
				Time:     rule.Time,
				Value:    rule.Value,
			})
		}
		groups = append(groups, talkGroupView{Name: g.Name, Rules: rules})
	}

	writeJSON(w, http.StatusOK, talkRulesResponse{
		Groups:       groups,
		Active:       cfg.Chat.Timing.TalkRuleGroups.ActiveGroup,
		DefaultGroup: config.DefaultTalkRuleGroupName,
		TalkValue:    cfg.Chat.Timing.TalkValue,
	})
}

// replaceTalkRules 整表替换某个组的规则。
//
// 请求体：`{"group":"默认","rules":[{...}]}`
//
// 只替换指定组，不动别的组：这样「编辑工作日那套」不会
// 把周末那套一起冲掉 —— 而整表替换的接口最容易被误用成「替换全部」。
func (s *Server) replaceTalkRules(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Group string         `json:"group"`
		Rules []talkRuleView `json:"rules"`
	}
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
		return
	}

	groupName := strings.TrimSpace(req.Group)
	if groupName == "" {
		groupName = config.DefaultTalkRuleGroupName
	}

	// 先逐条校验，全部通过才写入。
	rules := make([]config.TalkRule, 0, len(req.Rules))
	for i, rv := range req.Rules {
		rule, errMsg := validateTalkRule(rv, i+1)
		if errMsg != "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": errMsg})
			return
		}
		rules = append(rules, rule)
	}

	if err := s.cfg.Update(func(c *config.Config) error {
		for i := range c.Chat.Timing.TalkRuleGroups.Groups {
			if strings.TrimSpace(c.Chat.Timing.TalkRuleGroups.Groups[i].Name) == groupName {
				c.Chat.Timing.TalkRuleGroups.Groups[i].Rules = rules
				return nil
			}
		}
		// 组不存在就新建 —— 前端「另存为新组」走这条路。
		c.Chat.Timing.TalkRuleGroups.Groups = append(c.Chat.Timing.TalkRuleGroups.Groups,
			config.TalkRuleGroup{Name: groupName, Rules: rules})
		return nil
	}); err != nil {
		s.writeConfigUpdateError(w, err)
		return
	}

	s.log.Info("动态发言规则已更新", "group", groupName, "rules", len(rules))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group": groupName, "count": len(rules)})
}

// validateTalkRule 校验并转换一条规则。
//
// 返回 (rule, "") 表示通过；(零值, 错误信息) 表示失败。
//
// 三条硬校验，每条都对应一个「错了不报错」的后果：
//   - rule_type 只能是 group / private —— 写错时那条规则永远不命中；
//   - value 必须在 [0,1] —— 越界会在抽签处被 clamp，而用户看到的是
//     「我填了 2 为什么还是安静」；
//   - 时间格式必须在能解析的范围内 —— 参考对格式错的时间段返回
//     time_priority=None（永不命中），那是静默失效。
func validateTalkRule(rv talkRuleView, index int) (config.TalkRule, string) {
	ruleType := strings.ToLower(strings.TrimSpace(rv.RuleType))
	if ruleType == "" {
		ruleType = config.TalkRuleTypeGroup
	}
	if ruleType != config.TalkRuleTypeGroup && ruleType != config.TalkRuleTypePrivate {
		return config.TalkRule{}, fmt.Sprintf("第 %d 条的聊天类型只能是 group 或 private，当前是 %q", index, rv.RuleType)
	}

	if rv.Value < 0 || rv.Value > 1 {
		return config.TalkRule{}, fmt.Sprintf("第 %d 条的查看频率必须在 0 到 1 之间，当前是 %v", index, rv.Value)
	}

	timeRange := strings.TrimSpace(rv.Time)
	if timeRange != "" && timeRange != "*" {
		if !isValidTalkTimeRange(timeRange) {
			return config.TalkRule{}, fmt.Sprintf(
				"第 %d 条的时间段格式无法解析：%q。请用 HH:MM-HH:MM（如 23:00-02:00）或 *（全天），留空表示兜底",
				index, rv.Time)
		}
	}

	return config.TalkRule{
		Enabled:  rv.Enabled,
		Platform: strings.ToLower(strings.TrimSpace(rv.Platform)),
		ItemID:   strings.TrimSpace(rv.ItemID),
		RuleType: ruleType,
		Time:     timeRange,
		Value:    rv.Value,
	}, ""
}

// isValidTalkTimeRange 判断时间段能否解析。
//
// 复用 config 包暴露的解析器而不是重写一遍：两处口径分叉时，
// 「界面能存但运行时不认」这种病最难查。
func isValidTalkTimeRange(s string) bool {
	return config.ValidTalkTimeRange(s)
}

// handleTalkRuleGroup 处理规则组的创建 / 复制 / 删除。
func (s *Server) handleTalkRuleGroup(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}

	var req struct {
		// Action 是 create / copy / delete。
		Action string `json:"action"`
		// Name 是目标组名（create / copy 的新组名，delete 的要删的组名）。
		Name string `json:"name"`
		// From 是复制源（仅 copy 用）。
		From string `json:"from"`
	}
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
		return
	}

	action := strings.ToLower(strings.TrimSpace(req.Action))
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "组名不能为空"})
		return
	}

	var errMsg string
	if err := s.cfg.Update(func(c *config.Config) error {
		groups := &c.Chat.Timing.TalkRuleGroups
		switch action {
		case "create":
			if findTalkGroup(groups.Groups, name) >= 0 {
				errMsg = fmt.Sprintf("规则组 %q 已存在", name)
				return nil
			}
			groups.Groups = append(groups.Groups, config.TalkRuleGroup{Name: name})
			return nil

		case "copy":
			from := strings.TrimSpace(req.From)
			if from == "" {
				from = config.DefaultTalkRuleGroupName
			}
			idx := findTalkGroup(groups.Groups, from)
			if idx < 0 {
				errMsg = fmt.Sprintf("源规则组 %q 不存在", from)
				return nil
			}
			if findTalkGroup(groups.Groups, name) >= 0 {
				errMsg = fmt.Sprintf("规则组 %q 已存在", name)
				return nil
			}
			src := groups.Groups[idx]
			cp := config.TalkRuleGroup{Name: name, Rules: append([]config.TalkRule(nil), src.Rules...)}
			groups.Groups = append(groups.Groups, cp)
			return nil

		case "delete":
			idx := findTalkGroup(groups.Groups, name)
			if idx < 0 {
				errMsg = fmt.Sprintf("规则组 %q 不存在", name)
				return nil
			}
			if name == config.DefaultTalkRuleGroupName {
				// 默认组不许删：它是「没有别的组时」的兜底，
				// 删掉后界面上就没有落脚点了（参考也没有删除默认组的入口）。
				errMsg = "默认规则组不能删除"
				return nil
			}
			groups.Groups = append(groups.Groups[:idx], groups.Groups[idx+1:]...)
			// 删掉的正是当前生效组 → 退回默认组。
			//
			// 不退的话 ActiveGroup 会指向一个不存在的组，
			// 规则匹配直接返回空 —— 表现是「删了一个组，所有规则都不生效了」。
			if strings.TrimSpace(groups.ActiveGroup) == name {
				groups.ActiveGroup = config.DefaultTalkRuleGroupName
			}
			return nil

		default:
			errMsg = fmt.Sprintf("不支持的操作 %q（只支持 create / copy / delete）", req.Action)
			return nil
		}
	}); err != nil {
		s.writeConfigUpdateError(w, err)
		return
	}

	if errMsg != "" {
		status := http.StatusBadRequest
		if strings.Contains(errMsg, "不存在") {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": errMsg})
		return
	}

	s.log.Info("规则组已操作", "action", action, "name", name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "action": action, "name": name})
}

// handleTalkRuleActive 切换当前生效的规则组。
func (s *Server) handleTalkRuleActive(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "组名不能为空"})
		return
	}

	var errMsg string
	if err := s.cfg.Update(func(c *config.Config) error {
		if findTalkGroup(c.Chat.Timing.TalkRuleGroups.Groups, name) < 0 {
			errMsg = fmt.Sprintf("规则组 %q 不存在", name)
			return nil
		}
		c.Chat.Timing.TalkRuleGroups.ActiveGroup = name
		return nil
	}); err != nil {
		s.writeConfigUpdateError(w, err)
		return
	}
	if errMsg != "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": errMsg})
		return
	}

	s.log.Info("已切换动态发言规则组", "group", name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "active": name})
}

// findTalkGroup 返回组下标，不存在时 -1。
func findTalkGroup(groups []config.TalkRuleGroup, name string) int {
	for i := range groups {
		if strings.TrimSpace(groups[i].Name) == name {
			return i
		}
	}
	return -1
}