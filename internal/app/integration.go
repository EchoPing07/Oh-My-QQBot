package app

// 本文件把三套注册表翻译成 internal/web 定义的最小接口，
// 供「集成」页的 GET /api/integrations 使用。
//
// # 为什么翻译放在这里而不是 web 包里
//
// internal/web 不能 import internal/app（循环依赖），也不能 import
// internal/adapter / internal/plugin —— 那会让 web 层耦合到具体装配。
// 而且注册表的方法签名本就套不上 web 需要的最小接口：
// adapter.Registry.List 是 List(kind DriverKind, platform string)，
// plugin.Registry 返回的是 plugin.Plugin 接口与 plugin.Declaration 结构体。
//
// 所以分工是：web 定义「要什么形状」，这里负责「怎么从注册表取到」。
// 加平台时只改 adapter 与这里，web 层一行不动。
//
// 三个类型都是值类型包一层指针，方法用值接收者：它们没有状态，
// 只是把一次调用转个手。注册表指针可能为 nil（测试与部分装配路径），
// 每个方法都先判空再取数 —— 集成页展示的是「本构建版本有什么」，
// 没有注册表等价于「什么都没有」，不该 500。

import (
	"github.com/ohmyqqbot/oh-my-qqbot/internal/adapter"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/plugin"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/plugin/capability"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/web"
)

// componentTypes 是插件页签要展示的组件类型，顺序固定。
//
// 按类型逐个查（ComponentsOfType 的签名就是按类型查），再按插件归属汇总。
// 顺序决定同一插件内组件的排列：TOOL 在前、ADAPTER 在后，
// 前端还会按 component_type 分组显示，所以这里只要稳定即可。
//
// 不写成「遍历一个从 Declarations() 动态求出的类型集合」：那个集合
// 取决于当前装了哪些插件，注册顺序一变面板顺序就跟着变，人工核对时对不上。
var componentTypes = []plugin.ComponentType{
	plugin.ComponentTool,
	plugin.ComponentCommand,
	plugin.ComponentHookHandler,
	plugin.ComponentEventHandler,
	plugin.ComponentAdapter,
}

// integrationAdapterLister 实现 web.AdapterLister。
type integrationAdapterLister struct {
	reg *adapter.Registry
}

// 编译期确认接口实现，避免改签名后到装配处才发现。
var _ web.AdapterLister = integrationAdapterLister{}

// List 列出全部驱动，按注册顺序。
//
// # 必须用 Driver.Descriptor()，不能用 Registry.List()
//
// Registry.Register 会把注册那一刻的 DriverDescriptor 存进 Registration，
// Registry.List() 返回的就是那份快照。快照会过期：QQ 驱动的真实账号
// 是网关 READY 事件才带回来的（配置里 bot.account_id 常常是空的），
// 而 Driver.Descriptor() 每次调用都现读 inner.AccountID()。
//
// 用快照的后果（2026-11-26 部署到真机后实测发现）：
// 页面上 account_id 恒为空、显示成「不限账号」，route_key 显示 "qq:*:*"，
// 而日志里明明白白写着「QQ 账号已就绪 account=7246569821734997014」。
// 也就是说，这个功能最想回答的问题（这台机器人在哪个账号上）恰好答错了。
//
// 所以这里走 IDs() + Get() 拿到 Driver 实例，再调 Descriptor() 取现值。
// 快照仍然保留在注册表里给路由用 —— 绑定关系是注册时就定死的，
// 那是另一件事，不该跟着这次修正一起动。
func (l integrationAdapterLister) List() []web.AdapterInfo {
	if l.reg == nil {
		return []web.AdapterInfo{}
	}

	ids := l.reg.IDs()
	out := make([]web.AdapterInfo, 0, len(ids))
	for _, id := range ids {
		reg, ok := l.reg.Registration(id)
		if !ok || reg == nil {
			continue
		}

		// 优先取活描述符；取不到（驱动为 nil）时退回注册快照，
		// 至少还能显示 ID 与平台，而不是整条消失。
		d := reg.Descriptor
		if reg.Driver != nil {
			d = reg.Driver.Descriptor()
		}

		// route_key / dedupe_scope 直接用 RouteKey 的方法输出。
		// 不在前端重新拼：拼法唯一，两处才可能一致（契约第 2 节）。
		key := d.RouteKey()

		out = append(out, web.AdapterInfo{
			DriverID:    d.DriverID,
			Kind:        string(d.Kind),
			Platform:    d.Platform,
			AccountID:   d.AccountID,
			Scope:       d.Scope,
			PluginID:    d.PluginID,
			Priority:    reg.Binding.Priority,
			RouteKey:    key.String(),
			DedupeScope: key.DedupeScope(),
			Metadata:    copyMetadata(d.Metadata),
		})
	}
	return out
}

// copyMetadata 复制元数据，nil 时给空 map。
//
// 复制而不是直接传：那份 map 是注册表里的实例，web 层后续若做
// 「空值替换」就地写字段，就会改到注册表的共享数据。
// 这个代价是每张卡一个几十字节的 map，集成页没有性能顾虑。
func copyMetadata(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// integrationPluginLister 实现 web.PluginLister。
type integrationPluginLister struct {
	reg *plugin.Registry
}

var _ web.PluginLister = integrationPluginLister{}

// List 列出全部插件及其组件，按注册顺序。
//
// 关于 Error 字段：plugin.Registry 只暴露了 State(id)，内部 entry.err
// **没有取出的方法**（要加就得改 internal/plugin/plugin.go，
// 那会让本任务从「加一个只读接口」变成「改插件注册表」，风险不对等）。
// 所以这里诚实留空串，不编造任何文案；字段本身始终存在，
// 前端可以正常渲染「状态 failed、原因为空」。要真填上，
// 正确做法是先给 Registry 加一个只读方法（例如
// StateOf(id string) (State, string, bool)），届时只改本文件一处。
func (l integrationPluginLister) List() []web.PluginInfo {
	if l.reg == nil {
		return []web.PluginInfo{}
	}

	// 一次取出各类型组件，再按插件归属汇总 —— 避免每个插件把
	// 五种类型都遍历一遍（插件数 × 类型数 次加锁）。
	byPlugin := make(map[string][]web.PluginComponent)
	for _, t := range componentTypes {
		for _, ref := range l.reg.ComponentsOfType(t) {
			byPlugin[ref.PluginID] = append(byPlugin[ref.PluginID], web.PluginComponent{
				Name:          ref.Declaration.Name,
				ComponentType: string(ref.Declaration.Type),
				Description:   ref.Declaration.Description,
				// 空值规范成 all，对齐 plugin.ChatScope.Normalized：
				// 声明里不写 chat_scope 时的实际生效范围就是 all。
				ChatScope: string(ref.Declaration.ChatScope.Normalized()),
			})
		}
	}

	ids := l.reg.IDs()
	out := make([]web.PluginInfo, 0, len(ids))
	for _, id := range ids {
		p, ok := l.reg.Get(id)
		if !ok || p == nil {
			continue
		}

		state, _ := l.reg.State(id)

		comps := byPlugin[id]
		if comps == nil {
			// nil 会序列化成 null，前端 forEach 直接抛错（AGENTS 第 67 条）。
			comps = []web.PluginComponent{}
		}

		out = append(out, web.PluginInfo{
			ID:      p.ID(),
			Name:    p.Name(),
			Version: p.Version(),
			State:   string(state),
			// 失败原因取不到，理由见上面的方法注释。
			Error:      "",
			Components: comps,
		})
	}
	return out
}

// integrationCapabilityLister 实现 web.CapabilityLister。
type integrationCapabilityLister struct {
	reg *capability.Registry
}

var _ web.CapabilityLister = integrationCapabilityLister{}

// Total 返回权威清单项数。
//
// 用 capability.Count() 而不是注册表的计数：权威清单与「接线了几项」
// 是两件事，registry 为 nil 时清单照样是 104 项，这个数字不该跟着变。
func (l integrationCapabilityLister) Total() int {
	return capability.Count()
}

// Wired 返回已接线的能力名。
//
// 注册表为 nil 时返回空切片 —— 一项都没接线，而不是「不知道」。
func (l integrationCapabilityLister) Wired() []string {
	if l.reg == nil {
		return []string{}
	}
	names := l.reg.WiredNames()
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, n.String())
	}
	return out
}

// Names 返回权威清单的完整顺序。
//
// 顺序即 capability.All() 的顺序，web 层按它做「首次出现」分组聚合 ——
// 这条顺序是契约的一部分（人工核对时要和参考实现的注册顺序对得上），
// 所以这里绝不能排序，原样转出去。
func (l integrationCapabilityLister) Names() []string {
	names := capability.All()
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, n.String())
	}
	return out
}
