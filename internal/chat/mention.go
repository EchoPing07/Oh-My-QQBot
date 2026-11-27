package chat

import "regexp"

// 提及识别的文本预处理。
//
// 对应参考实现 refs/MaiBot/src/maisaka/scenes/mentions.py:50-61 的第 7 步：
//
//	# 7) 名称/别名 提及（去除 @/回复标记后再匹配）
//	if not is_mentioned and keywords:
//	    msg_content = text
//	    msg_content = re.sub(r"@(.+?)（(\d+)）", "", msg_content)
//	    msg_content = re.sub(r"@<(.+?)(?=:(\d+))\:(\d+)>", "", msg_content)
//	    msg_content = re.sub(r"\[回复 (.+?)\(((\d+)|未知id|你)\)：(.+?)\]，说：", "", msg_content)
//	    msg_content = re.sub(r"\[回复<(.+?)(?=:(\d+))\:(\d+)>：(.+?)\]，说：", "", msg_content)
//	    for kw in keywords:
//	        if kw and kw in msg_content:
//	            is_mentioned = True
//	            break
//
// 参考注释写明了原因：「避免误判」。
//
// **问题在哪**：我们的实现（internal/qq/codec.go:1005-1017 的 containsBotName）
// 直接做子串匹配。别名「木木」在「@木木的朋友」里会命中 ——
// 别人 @ 一个昵称含机器人名字的人，机器人就以为在叫自己。
// 同理「[回复 木木(123)：…]，说：…」这种引用标记里的名字也会命中。
//
// **为什么放在 chat 包**：这是一个不依赖 domain / qq 的纯字符串函数，
// 归在「聊天文本处理」这一层最合适；qq 包与 agent 包都只依赖 chat。
// 放这里的代价是调用方（internal/qq/codec.go，不在本次写作用域）需要改一行
// 才能生效 —— 见函数注释里的接线说明。

// 四条剥离正则，逐条对应参考 mentions.py:54-57。
//
// 与参考的差异：Python 的 `(.+?)` 是「任意字符惰性」，Go 的 RE2 里
// `.` 默认不匹配换行，与 Python 相同；`(?=...)` 前瞻 RE2 不支持，
// 第二条与第四条改写成「数字终点 + >」的等价形态。
var (
	// @名字（123）—— 对应参考 :54 的 `@(.+?)（(\d+)）`。
	// 全角括号是中文界面的形态。
	mentionAtFullWidthRe = regexp.MustCompile(`@[^@（\n]+?（\d+）`)

	// @<名字:123> —— 对应参考 :55 的 `@<(.+?)(?=:(\d+))\:(\d+)>`
	// （前瞻 `(?=:数字)` 就是「名字后面紧跟 :数字>」，等价于下面的非贪婪形态）。
	mentionAtAngleRe = regexp.MustCompile(`@<[^<>\n]+?:\d+>`)

	// [回复 A(123)：…]，说：—— 对应参考 :56 的
	// `\[回复 (.+?)\(((\d+)|未知id|你)\)：(.+?)\]，说：`
	// 同时覆盖 `(123)` / `(未知id)` / `(你)` 三种括号内容。
	mentionReplyParenRe = regexp.MustCompile(`\[回复 [^\[\]\n]+?\((?:[^()\n]+)\)：[^\[\]\n]*?\]，说：`)

	// [回复<A:123>：…]，说：—— 对应参考 :57 的
	// `\[回复<(.+?)(?=:(\d+))\:(\d+)>：(.+?)\]，说：`
	mentionReplyAngleRe = regexp.MustCompile(`\[回复<[^<>\n]+?:\d+>：[^\[\]\n]*?\]，说：`)

	// @名字（半角括号 123）—— 参考只有全角形态（:54），
	// 但我们的入站渲染同时可能给出半角（见 domain/render.go 的 @ 段）。
	// 这是**补充**，与参考的差异记录在此。
	mentionAtHalfWidthRe = regexp.MustCompile(`@[^@(\n]+?\(\d+\)`)
)

// StripMentionTokens 剥掉文本里的 @ 与回复标记，供「是否提到机器人」判断用。
//
// **调用点应该放在哪**：`containsBotName` 是 internal/qq/codec.go:1005-1017
// 的私有函数，判断 `is_at` / `is_mentioned`（codec.go:366 附近）。
// 正确接法是：
//
//	// internal/qq/codec.go（不在本次写作用域，需由 qq 包负责人改）
//	func containsBotName(text string, names []string) bool {
//	    lowered := strings.ToLower(chat.StripMentionTokens(text))
//	    for _, name := range names {
//	        if strings.Contains(lowered, strings.ToLower(name)) { return true }
//	    }
//	    return false
//	}
//
// 注意 `internal/qq` 目前不 import `internal/chat`（chat 只依赖 domain），
// 依赖方向是安全的（chat 不 import qq），不会形成循环。
//
// 另外参考还有两条我们完全没有的提及来源（docs/align/04-gate-chat.md §3.11）：
//
//   - `[回复 …(你)：…]` —— 有人**回复机器人的消息**即算提及
//     （参考 mentions.py:33-47）。我们可以用 `Additional[quoted_sender]`
//     判断（hub.fillQuotedSender 会填），比正则更可靠，但那是 agent/hub 的事；
//   - 数值型 `additional_config["is_mentioned"]` 概率提升（§3.12，暂不做）。
func StripMentionTokens(text string) string {
	if text == "" {
		return text
	}
	out := text
	// 顺序与参考一致：先 @ 后回复标记。
	out = mentionAtFullWidthRe.ReplaceAllString(out, "")
	out = mentionAtHalfWidthRe.ReplaceAllString(out, "")
	out = mentionAtAngleRe.ReplaceAllString(out, "")
	out = mentionReplyParenRe.ReplaceAllString(out, "")
	out = mentionReplyAngleRe.ReplaceAllString(out, "")
	return out
}