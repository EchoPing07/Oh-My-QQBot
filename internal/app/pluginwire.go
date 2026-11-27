package app

import (
	"os"
	"path/filepath"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/plugin"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/plugin/capability"
)

// 本文件负责「把宿主能力注入插件上下文」。
//
// 对齐参考实现的 capability 授权模型（maibot-plugin-sdk 的 guide.md）：
// 插件在 manifest 里声明它需要哪些 capabilities，宿主按声明逐项注入。
//
// 我们简化了一步：没有 manifest，而是按「这一版总共接了哪几项能力」
// 全部注入给每个内置插件。等真有第三方插件、需要按插件细粒度授权时，
// 再在 Plugin 接口上加 RequestedCapabilities() 即可 —— 现在加是空转。

// newPluginContext 为一个插件构造上下文并注入能力端口。
//
// 返回 nil 会让插件加载失败，所以这里必须保证不返回 nil。
func (a *App) newPluginContext(p plugin.Plugin) *plugin.Context {
	pctx := plugin.NewContext(plugin.ContextOptions{
		ID:    p.ID(),
		Paths: pluginPaths(p.ID()),
	})

	// 逐项注入已接线的能力。
	//
	// 这里遍历的是「已注册的能力」而不是「全部 84 项」：
	// 未接线的能力不会出现在插件的端口表里，插件调用时拿到的是
	// plugin.Context.Port 返回的 ErrNotWired —— 明确的错误，不是伪成功。
	for _, name := range a.capabilities.WiredNames() {
		impl, err := a.capabilities.Lookup(name)
		if err != nil {
			// 已经 Wired 的能力查不到，说明注册表内部不一致。
			// 这是编程错误，直接 panic 比静默跳过好。
			panic("能力表内部不一致: " + string(name) + ": " + err.Error())
		}
		pctx.Provide(string(name), impl)
	}

	if n := len(pctx.WiredPorts()); n > 0 {
		pctx.Logger().Info("插件能力已注入", "capabilities", pctx.WiredPorts())
	}
	return pctx
}

// pluginPaths 计算插件使用的标准目录。
//
// 对齐参考实现的 ctx.paths 语义：
//
//	data_dir    → 持久化数据（数据库、JSON、用户设置）
//	runtime_dir → 可清理的中间产物（缓存、下载暂存、渲染结果）
//	config_dir  → 该插件自己的配置
//
// 目录不在这里创建：插件真正要写文件时自己 MkdirAll。
// 启动时把一堆插件目录全建出来，会让「这个插件到底用没用」变得不可见。
func pluginPaths(pluginID string) plugin.Paths {
	return plugin.Paths{
		DataDir:    filepath.Join("data", "plugins", pluginID),
		RuntimeDir: filepath.Join("temp", "plugins", pluginID),
		ConfigDir:  filepath.Join("config", "plugins", pluginID),
	}
}

// pluginDirs 返回需要预先创建的目录根。
//
// 用来在启动时提示用户数据落在哪 —— 不给用户「插件数据到底存哪了」
// 这个问题的答案，备份和清理都无从下手。
func pluginDirs() []string {
	return []string{
		filepath.Join("data", "plugins"),
		filepath.Join("temp", "plugins"),
		filepath.Join("config", "plugins"),
	}
}

// ensurePluginDirs 创建插件目录根。
//
// 只建根目录，不建各插件子目录（理由见 pluginPaths 的注释）。
func ensurePluginDirs() error {
	for _, dir := range pluginDirs() {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// capabilityNames 是当前构建接线了的能力名，供自检与测试断言。
//
// 单独导出这个函数是为了让测试能断言「接线清单没有悄悄变少」，
// 而不是每次都去数 a.capabilities。
func (a *App) capabilityNames() []capability.Name {
	if a.capabilities == nil {
		return nil
	}
	return a.capabilities.WiredNames()
}
