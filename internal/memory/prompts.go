package memory

import (
	"github.com/ohmyqqbot/oh-my-qqbot/internal/prompt"
)

// 本文件是 memory 包对「可编辑提示词」的统一入口。
//
// 提示词全部放在 internal/prompt/embedded/zh-CN/*.prompt，可在 WebUI 里直接改，
// 代码里不保留副本 —— 两份文本必然漂移，而漂移后的表现是
// 「网页上改了一段、但某条链路还是按旧文案跑」，极难排查。

// 提示词名字。与 embedded/zh-CN/<name>.prompt 一一对应。
const (
	promptNameSummary    = "mid_term_memory_summary"
	promptNameProfile    = "person_profile"
	promptNameAttachment = "reply_attachments"
)

// promptScene 是包级提示词来源。
//
// 用包级变量而不是给每个构造器加参数：memory 包里有 4 个调用点、
// 十几个测试在构造它们，逐个加参数只为了传同一个指针，
// 结果是每个测试都得写一次 "cfg, client, db, nil, prompts"。
// 进程里只有一个 Manager（app.go 启动时创建），所以一次注入即可。
//
// 未注入（nil）时退回内嵌默认模板，不会 panic，也不会拿到空串。
var promptScene prompt.Scene

// SetPromptManager 注入提示词管理器。要在跑第一轮摘要之前调用。
func SetPromptManager(m *prompt.Manager) { promptScene.SetManager(m) }

func promptTemplate(name string) string { return promptScene.Template(name) }

func renderPrompt(name string, values map[string]string) string {
	return promptScene.Render(name, values)
}
