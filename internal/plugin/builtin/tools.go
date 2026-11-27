// Package builtin 提供编译期内置插件。
//
// # 什么是内置插件
//
// 内置插件是编译进主程序的插件，与「第三方插件」的差别只有一处：
// 它随主程序一起发布，用户不需要（也无法）单独安装卸载。
//
// 这么做的价值不在于「插件化」这个形式本身，而在于：
// 加一个功能 = 写一个 Plugin 实现 + 在 app.go 注册一行，
// 而不需要改动 router / agent / config 的任何代码。
//
// # 为什么工具也走插件
//
// 现有 6 个工具原来由 app.go 逐个 tool.Registry.MustRegister。
// 改成插件声明之后：
//   - 工具的注册条件（按配置开关）由插件自己判断，app.go 不再穿插业务逻辑
//   - 工具作为组件被登记到 plugin.Registry，可被 WebUI 列出
//   - 加工具时只加文件，不动 app.go
//
// 注意：这不是为了「以后支持第三方插件」留口子 —— 那件事已经明确
// 用编译期注册实现（见 internal/plugin 的包注释）。它解决的是
// 「app.go 里的装配代码随功能线性增长」这个当下的问题。
package builtin

import (
	"context"
	"fmt"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/plugin"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/tool"
)

// ToolsetPlugin 把一组工具作为插件注册。
//
// 它自己不产生工具，只负责「按开关挑出本轮要注册的工具、声明它们、
// 注册到 tool.Registry」。工具的实现仍在 internal/tool 里，不受影响。
type ToolsetPlugin struct {
	registry *tool.Registry
	// tools 是本插件要注册的工具。
	//
	// 由调用方按配置挑选好 —— 挑选逻辑（哪个开关控制哪个工具）
	// 留在 app.go 的装配层，因为那是部署策略，不是插件能力。
	tools []tool.Tool

	// declared 记录实际声明并注册成功的工具名，供自检与日志。
	declared []string
}

// ToolsetOptions 是构造 ToolsetPlugin 的参数。
type ToolsetOptions struct {
	// Registry 是宿主提供的工具注册表。
	Registry *tool.Registry
	// Tools 是要注册的工具。
	Tools []tool.Tool
}

// NewToolset 创建工具集插件。
func NewToolset(opts ToolsetOptions) *ToolsetPlugin {
	return &ToolsetPlugin{registry: opts.Registry, tools: opts.Tools}
}

// ID 实现 plugin.Plugin。
//
// ID 形态对齐参考实现 manifest v2 的约定（"作者.插件名"）。
// 内置插件用 builtin 作作者段。
func (p *ToolsetPlugin) ID() string { return "builtin.tools" }

// Name 实现 plugin.Plugin。
func (p *ToolsetPlugin) Name() string { return "内置工具集" }

// Version 实现 plugin.Plugin。
func (p *ToolsetPlugin) Version() string { return "1.0.0" }

// Load 实现 plugin.Plugin：声明并注册全部工具。
//
// 注册失败直接返回错误，让插件加载失败 —— 不吞掉。
// 吞掉的后果是「插件显示加载成功，但某个工具实际不可用」，
// 而模型会在提示词里看到它、调用它、然后失败。
func (p *ToolsetPlugin) Load(_ context.Context, pctx *plugin.Context) error {
	if p.registry == nil {
		return fmt.Errorf("builtin.tools: 宿主没有提供工具注册表")
	}

	p.declared = p.declared[:0]
	for _, t := range p.tools {
		if t == nil {
			return fmt.Errorf("builtin.tools: 工具列表里有 nil")
		}
		name := t.Name()

		// 先声明：这一步让宿主知道本插件提供了什么组件。
		// chat_scope 取 all —— 与参考实现自己的内置工具一致
		// （见 refs/MaiBot 的 builtin_tool/__init__.py，它全部写着 all）。
		pctx.Declare(plugin.Declaration{
			Name:        name,
			Type:        plugin.ComponentTool,
			Description: t.Description(),
			ChatScope:   plugin.ScopeAll,
			Metadata: map[string]any{
				"plugin": pluginID,
			},
		})

		if err := p.registry.Register(t); err != nil {
			return fmt.Errorf("builtin.tools: 注册工具 %q 失败: %w", name, err)
		}
		p.declared = append(p.declared, name)
	}

	pctx.Logger().Info("内置工具已注册", "tools", p.declared)
	return nil
}

// Unload 实现 plugin.Plugin。
//
// 工具无法从 tool.Registry 上移除（注册表没有 Delete 方法，也不需要）：
// 工具的生命周期与主程序一致，卸载发生在退出阶段，
// 此时注册表本身马上就被丢弃了。这里只清掉自己的记录。
func (p *ToolsetPlugin) Unload() error {
	p.declared = nil
	return nil
}

// Declared 返回已注册的工具名，供测试与自检使用。
func (p *ToolsetPlugin) Declared() []string {
	return append(make([]string, 0, len(p.declared)), p.declared...)
}

// pluginID 是 ToolsetPlugin 的 ID 副本，用于组件元数据。
//
// 单独定义是为了在 Declare 里引用时不必重复字面量，
// 也避免方法里引用自身的 ID() 造成阅读上的绕。
const pluginID = "builtin.tools"

// newLogger 返回插件日志器。保留给将来需要独立日志的插件用。
func newLogger() *logx.Logger { return logx.Get("plugin." + pluginID) }
