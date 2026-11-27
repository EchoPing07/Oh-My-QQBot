package prompt

import "strings"

// 本文件存放「1.4.8 从代码常量改成模板文件」的那几段提示词。
//
// 为什么要单独抽出来：这些文案以前写死在代码里（不可编辑），
// 1.4.8 改成了 prompts/<locale>/... 下的模板，用户可以自己改。
// 我们的 Manager 是注入式的，所以这里统一走「查模板 → 渲染 → 兜底常量」
// 三级路径，调用点只拿最终文本。

// renderOrDefault 查模板并渲染，模板缺失或渲染为空时返回兜底文案。
//
// 三级兜底的意义：模板缺失时返回空串会让整段提示语静默消失
// （例如「要不要检索记忆」那段没了，模型就永远想不起来调 query_memory），
// 而这种失败在日志里一个字都没有。
func renderOrDefault(m *Manager, name string, values map[string]string, fallback string) string {
	if m != nil {
		if tmpl, ok := m.Get(name); ok && strings.TrimSpace(tmpl) != "" {
			if out := strings.TrimSpace(Render(tmpl, values)); out != "" {
				return out
			}
		}
	}
	return fallback
}

// MemoryRule 返回 Planner system 里的记忆检索规则。
//
// 对应参考实现 scenes/group/prompting.py:16-17 与
// scenes/private/prompting.py:16-17：都是 `load_prompt("planner_memory_group").strip()`。
// 模板正文逐字照抄 1.4.8，见 embedded/zh-CN/planner_memory_{group,private}.prompt。
func MemoryRule(m *Manager, isGroup bool) string {
	fallback := QueryMemoryRule(isGroup)
	name := "planner_memory_private"
	if isGroup {
		name = "planner_memory_group"
	}
	return renderOrDefault(m, name, nil, fallback)
}

// WaitCompleted 渲染「等待结束」回执。
//
// 对应参考实现 reasoning_engine.py:1227-1247 的 _build_wait_completed_message：
//
//	content = load_prompt("planner_wait_completed", wait_state=json.dumps({...})).strip()
//
// waitState 是已经序列化好的 JSON（三个字段：elapsed_seconds /
// requested_seconds / has_new_messages），这里只做占位符替换 ——
// 拼 JSON 放在 agent 侧，因为那是唯一知道真实等待时长的地方。
func WaitCompleted(m *Manager, waitState string) string {
	return renderOrDefault(m, "planner_wait_completed",
		map[string]string{"wait_state": waitState}, "[等待结束]\n本次等待状态："+waitState)
}

// ConversationAnalysis 渲染 Replyer 侧的「对话局面与关键事实」块。
//
// 对应参考实现 maisaka_generator_base.py:396-402 的 _build_chat_anlyze_message：
//
//	return self._load_prompt("reply_conversation_analysis", chat_anlyze=thought).strip()
//
// 模板正文逐字照抄 1.4.8 的 instructions/reply/reply_conversation_analysis.prompt：
//
//	对话局面与关键事实：
//	“{chat_anlyze}”
//
// 这一块替代了我们原来自加的「【回复信息参考】」标题 —— 参考实现没有那个标题，
// 它是 1.3.12 时代我们自己写的引导语，而 replyer 模板里那句
// 「你可以参考【回复信息参考】中的信息」会因此指向空气，所以模板也一起改了。
func ConversationAnalysis(m *Manager, chatAnalyze string) string {
	text := strings.TrimSpace(chatAnalyze)
	if text == "" {
		return ""
	}
	fallback := "对话局面与关键事实：\n“" + text + "”"
	return renderOrDefault(m, "reply_conversation_analysis",
		map[string]string{"chat_anlyze": text}, fallback)
}