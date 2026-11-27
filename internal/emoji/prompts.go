package emoji

import (
	"github.com/ohmyqqbot/oh-my-qqbot/internal/prompt"
)

// 本文件是表情包打标签提示词的来源。
//
// 提示词放在 internal/prompt/embedded/zh-CN/emoji_content_analysis.prompt
// （可在 WebUI 里直接改），默认内容逐字照抄
// refs/MaiBot/prompts/zh-CN/emoji_content_analysis.prompt。

// promptNameAnalysis 是表情包打标签用的提示词名。
const promptNameAnalysis = "emoji_content_analysis"

// promptScene 是包级提示词来源。
// 未注入（nil）时退回内嵌默认模板，不会 panic 也不会拿到空串 ——
// 空提示词会让 VLM 输出完全不可预期的标签，而那些标签会进
// 表情包库、影响之后的检索质量，且没有任何报错。
var promptScene prompt.Scene

// SetPromptManager 注入提示词管理器。要在第一批表情包落库前调用。
func SetPromptManager(m *prompt.Manager) { promptScene.SetManager(m) }

func promptTemplate(name string) string { return promptScene.Template(name) }

func renderPrompt(name string, values map[string]string) string {
	return promptScene.Render(name, values)
}
