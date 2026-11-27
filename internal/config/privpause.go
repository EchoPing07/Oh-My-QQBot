package config

// 私聊暂停回复的判定。
//
// 对应参考实现 official_configs.py:675-701：
//
//	private_reply_paused: bool = False
//	private_reply_pause_rules: List[PrivateReplyPauseRule] = []
//
// 参考的语义（description 原文）：
//
//	「开启后私聊只接收消息并维护历史，不进入思考；
//	  单个私聊可通过暂停规则覆盖此设置。」
//
// # 为什么需要「规则」这一层
//
// 只有全局开关时，用户想「整体安静一会儿，但某个朋友照常回」
// 只能去调概率 —— 而概率是赌，不是开关。规则让这条意图可表达。
//
// # 两种语义必须同时支持
//
// `Paused=true` 的规则 = 这个私聊单独暂停；
// `Paused=false` 的规则 = 这个私聊**照常回，即使全局关了**。
//
// 后者容易被实现漏掉（「规则存在即暂停」是更直觉的写法），
// 而它恰恰是用户配规则最常见的动机 —— 给某个人开个口子。

import "strings"

// PrivateReplyPauseRule 是单个私聊的暂停覆盖规则。
//
// 对应参考 official_configs.py:527-552 的 PrivateReplyPauseRule。
type PrivateReplyPauseRule struct {
	// Platform 是私聊所在的平台，需填写具体平台。
	Platform string `toml:"platform"`
	// UserID 是私聊对象的用户 ID，需填写具体用户。
	UserID string `toml:"user_id"`
	// Paused 开启后暂停这个私聊的回复；关闭则允许回复，覆盖全局设置。
	Paused bool `toml:"paused"`
}

// ShouldPausePrivate 判断某个私聊当前是否应当暂停回复。
//
// 判定顺序对齐参考：
//  1. 单聊规则优先（platform + user_id 精确匹配）；
//  2. 没有规则时用全局 private_reply_paused。
//
// 平台与用户 ID 都**必须精确匹配**：不同平台的用户 ID 命名空间不同，
// 可能真的撞号；只按 user_id 匹配会让 A 平台的暂停规则
// 意外作用到 B 平台的同号用户上。
func (c *Config) ShouldPausePrivate(platform, userID string) bool {
	platform = strings.ToLower(strings.TrimSpace(platform))
	userID = strings.TrimSpace(userID)
	for _, rule := range c.Chat.Timing.PrivateReplyPauseRules {
		if strings.ToLower(strings.TrimSpace(rule.Platform)) != platform {
			continue
		}
		if strings.TrimSpace(rule.UserID) != userID {
			continue
		}
		return rule.Paused
	}
	return c.Chat.Timing.PrivateReplyPaused
}