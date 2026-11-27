package prompt

// Scene 是一个子系统（memory / learning / emoji）的提示词入口。
//
// 它收敛的是三份几乎逐字相同的拷贝（各自的 prompts.go）：
// 「包级注入 Manager → 三级兜底取模板 → 渲染」。
// 各包保留自己的薄封装（SetPromptManager + 提示词名常量），
// 这样调用点不用改。
type Scene struct {
	manager *Manager
}

// SetManager 注入管理器（app 启动时调用一次）。
//
// 只是存一个指针，读的时候现取，所以进程启动后随时调用都安全；
// 但要在第一次用到提示词之前调用，否则那一轮用的是内嵌默认文案。
func (s *Scene) SetManager(m *Manager) { s.manager = m }

// Template 取模板内容。
//
// 三级兜底，绝不给调用方空串：
//  1. 注入的 Manager（用户改过的版本）
//  2. 内嵌默认模板
//  3. 什么都没有时返回一句能看出问题的说明 ——
//     空 system prompt 会让模型行为完全不可预期，且日志里没有任何线索。
func (s *Scene) Template(name string) string {
	if s.manager != nil {
		if tmpl, ok := s.manager.Get(name); ok && tmpl != "" {
			return tmpl
		}
	}
	if tmpl, ok := EmbeddedDefault(name); ok && tmpl != "" {
		return tmpl
	}
	return "（提示词 " + name + " 缺失，请检查 prompts 目录）"
}

// Render 渲染一个模板。
func (s *Scene) Render(name string, values map[string]string) string {
	return Render(s.Template(name), values)
}
