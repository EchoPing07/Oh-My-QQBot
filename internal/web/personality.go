package web

// 人设库的读写接口。
//
// 对应参考实现 official_configs.py:174-175 的
// `PersonalityConfig.profiles` + `selected_profile`：
// 人设不是单个字段，而是一整套快照（人格 / 行为风格 / 表达风格 /
// 群聊与私聊提示词 / 备用表达风格与概率），可以保存多套、随时切换。
//
// # 为什么值得做
//
// 参考的 changelog（1.3.19）写着「支持保存多套全局备选人设、重命名、
// 删除与手动切换，切换时保留当前编辑，配置保存后热重载生效」。
// 没有它时，用户想换一种性格只能手改 config.toml 并记住原来的内容 ——
// 一次改坏就找不回来了。
//
// # 与 /api/config/save 的分工
//
// 人设库是**列表类型**（`personality.profiles[]`），点分键平铺表单
// 表达不了（与关键词规则同款问题）。所以单独一组接口：
//
//	GET    /api/config/personality          列出全部人设 + 当前生效的那套
//	POST   /api/config/personality/save     把当前字段存成一套（按名覆盖或新增）
//	POST   /api/config/personality/apply    切换到指定人设（= 写进运行时字段）
//	DELETE /api/config/personality?id=      从库里删掉一套
//
// 三个写操作都走 config.Store 的原子快照 + 落盘 + 校验，
// 与 /api/config/save 完全同一条路径（不另写一套持久化逻辑）。

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
)

// personalityView 是返回给前端的一套人设。
//
// 直接复用 config.PersonalityProfile 的字段（带 toml tag 但没有 json tag），
// 所以这里显式定义一份带 json tag 的视图 —— AGENTS 第 62 条：
// 结构体只要可能进 JSON 响应就必须带 tag，否则前端读到的是 Go 字段名。
type personalityView struct {
	Name                string   `json:"name"`
	Personality         string   `json:"personality"`
	BehaviorStyle       string   `json:"behavior_style"`
	ReplyStyle          string   `json:"reply_style"`
	GroupChatPrompt     string   `json:"group_chat_prompt"`
	PrivateChatPrompt   string   `json:"private_chat_prompt"`
	MultipleReplyStyle  []string `json:"multiple_reply_style"`
	MultipleProbability float64  `json:"multiple_probability"`
}

// personalityListResponse 是列表响应。
type personalityListResponse struct {
	Profiles []personalityView `json:"profiles"`
	// Selected 是当前生效的人设名（空 = 当前字段不是从人设库来的）。
	Selected string `json:"selected"`
	// Current 是当前运行时字段的快照，供界面显示「现在实际在用什么」。
	//
	// 与 Selected 分开返回是刻意的：用户可能选了「甲」之后又手改了字段，
	// 此时 Selected 还是「甲」但 Current 已经不是甲的内容了。
	// 只给一个名字会让界面说谎。
	Current personalityView `json:"current"`
}

// handlePersonality 处理 GET（列表）/ DELETE（删除）。
func (s *Server) handlePersonality(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.listPersonality(w)
	case http.MethodDelete:
		s.deletePersonality(w, r)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{
			"error": "只支持 GET / DELETE 方法（保存与切换见 /personality/save 与 /personality/apply）",
		})
	}
}

func (s *Server) listPersonality(w http.ResponseWriter) {
	cfg := s.cfg.Get()
	if cfg == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "配置不可用"})
		return
	}

	profiles := make([]personalityView, 0, len(cfg.Personality.Profiles))
	for _, p := range cfg.Personality.Profiles {
		profiles = append(profiles, profileToView(p))
	}

	writeJSON(w, http.StatusOK, personalityListResponse{
		Profiles: profiles,
		Selected: cfg.Personality.SelectedProfile,
		Current: personalityView{
			Name:                cfg.Personality.SelectedProfile,
			Personality:         cfg.Personality.Personality,
			BehaviorStyle:       cfg.Personality.BehaviorStyle,
			ReplyStyle:          cfg.Personality.ReplyStyle,
			GroupChatPrompt:     cfg.Chat.Style.GroupChatPrompt,
			PrivateChatPrompt:   cfg.Chat.Style.PrivateChatPrompt,
			MultipleReplyStyle:  cfg.Personality.MultipleReplyStyle,
			MultipleProbability: cfg.Personality.MultipleProbability,
		},
	})
}

func profileToView(p config.PersonalityProfile) personalityView {
	return personalityView{
		Name:                p.Name,
		Personality:         p.Personality,
		BehaviorStyle:       p.BehaviorStyle,
		ReplyStyle:          p.ReplyStyle,
		GroupChatPrompt:     p.GroupChatPrompt,
		PrivateChatPrompt:   p.PrivateChatPrompt,
		MultipleReplyStyle:  p.MultipleReplyStyle,
		MultipleProbability: p.MultipleProbability,
	}
}

// handlePersonalitySave 把当前字段存成库里的一套。
func (s *Server) handlePersonalitySave(w http.ResponseWriter, r *http.Request) {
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
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "人设名不能为空"})
		return
	}

	err := s.cfg.Update(func(c *config.Config) error {
		return c.SavePersonalityProfile(name)
	})
	if err != nil {
		s.writeConfigUpdateError(w, err)
		return
	}

	s.log.Info("人设已保存", "name", name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name})
}

// handlePersonalityApply 切换到指定人设。
func (s *Server) handlePersonalityApply(w http.ResponseWriter, r *http.Request) {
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
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "人设名不能为空"})
		return
	}

	err := s.cfg.Update(func(c *config.Config) error {
		return c.ApplyPersonalityProfile(name)
	})
	if err != nil {
		s.writeConfigUpdateError(w, err)
		return
	}

	s.log.Info("人设已切换", "name", name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name, "applied": true})
}

// deletePersonality 从库里删掉一套。
func (s *Server) deletePersonality(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("id"))
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id（人设名）不能为空"})
		return
	}

	err := s.cfg.Update(func(c *config.Config) error {
		return c.DeletePersonalityProfile(name)
	})
	if err != nil {
		s.writeConfigUpdateError(w, err)
		return
	}

	s.log.Info("人设已删除", "name", name)
	writeJSON(w, http.StatusOK, deleteResult{OK: true, Deleted: 1})
}

// writeConfigUpdateError 把配置写入错误映射成合适的 HTTP 码。
//
// 「人设名不存在」是 404 而不是 500：它是用户传的参数问题，
// 报 500 会让界面显示「服务器错误」，用户不知道该改什么。
func (s *Server) writeConfigUpdateError(w http.ResponseWriter, err error) {
	msg := err.Error()
	if strings.Contains(msg, "不存在") {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": msg})
		return
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{"error": msg})
}

// 学习黑名单的读写接口。
//
// 对应参考实现 official_configs.py:4100-4105 的 LearningBlacklistUser：
// `learning_blacklist = [{platform, user_id}, ...]`，按平台 + 用户 ID
// 精确匹配「不学他说话」的用户。
//
// # 为什么单独一组接口
//
// 它是**列表类型**（二元组），点分键平铺表单表达不了 ——
// 与关键词规则、人设库同款问题。
//
// # 语义要点（三条都容易做错）
//
//  1. **逐条过滤，不是整批丢**：一批 100 条里被屏蔽的人说了 3 条，
//     只跳过那 3 条（参考 expression_learner.py:709-716）。
//  2. **按平台 + 用户 ID 精确匹配**：不同平台的用户 ID 可能撞号，
//     只按 UserID 会误伤另一个平台的同一个号。
//  3. **只影响表达学习，不影响黑话**：屏蔽某人说话方式，
//     不代表他的用词不该被理解（参考只给 expression 配了这个字段）。

// learningBlacklistItem 是黑名单一项的视图。
type learningBlacklistItem struct {
	Platform string `json:"platform"`
	UserID   string `json:"user_id"`
}

// handleLearningBlacklist 处理 GET（列表）/ POST（整表替换）。
func (s *Server) handleLearningBlacklist(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg := s.cfg.Get()
		if cfg == nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "配置不可用"})
			return
		}
		items := make([]learningBlacklistItem, 0, len(cfg.Learning.LearningBlacklist))
		for _, u := range cfg.Learning.LearningBlacklist {
			items = append(items, learningBlacklistItem{Platform: u.Platform, UserID: u.UserID})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"items":    items,
			"platform": cfg.Bot.Platform,
		})

	case http.MethodPost:
		var req struct {
			Items []learningBlacklistItem `json:"items"`
		}
		if err := readJSON(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
			return
		}

		// 先逐条校验，全部通过才写入 —— 整表替换必须要么全生效要么全不生效。
		next := make([]config.LearningBlacklistUser, 0, len(req.Items))
		seen := make(map[string]struct{}, len(req.Items))
		for i, it := range req.Items {
			platform := strings.TrimSpace(it.Platform)
			userID := strings.TrimSpace(it.UserID)
			if platform == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"error": fmt.Sprintf("第 %d 条的 platform 不能为空", i+1),
				})
				return
			}
			if userID == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"error": fmt.Sprintf("第 %d 条的 user_id 不能为空", i+1),
				})
				return
			}
			key := strings.ToLower(platform) + "\x00" + userID
			if _, dup := seen[key]; dup {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"error": fmt.Sprintf("第 %d 条与前面的重复（同平台同用户 ID）", i+1),
				})
				return
			}
			seen[key] = struct{}{}
			next = append(next, config.LearningBlacklistUser{Platform: platform, UserID: userID})
		}

		if err := s.cfg.Update(func(c *config.Config) error {
			c.Learning.LearningBlacklist = next
			return nil
		}); err != nil {
			s.writeConfigUpdateError(w, err)
			return
		}

		s.log.Info("学习黑名单已更新", "count", len(next))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(next)})

	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{
			"error": "只支持 GET / POST 方法（整表替换）",
		})
	}
}

