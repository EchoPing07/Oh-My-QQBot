package web

// 本文件实现「集成」页的唯一接口 GET /api/integrations，
// 把三套已经落地但前端看不见的注册表暴露出去（适配器 / 插件 / 能力）。
//
// 契约来源只有一份：docs/integrations-contract.md。字段名与口径逐条照它实现，
// 要改字段先改那份文件。
//
// # 为什么这里只有接口与数据结构，没有真注册表
//
// internal/web 不能 import internal/app（循环依赖），也**不 import**
// internal/adapter / internal/plugin —— 那会让 web 层耦合到具体装配方式。
// 而且注册表的方法签名本就套不上这里需要的形状：
// adapter.Registry.List 是 List(kind DriverKind, platform string)，
// 插件注册表还牵扯 plugin.Plugin 接口与 capability 包的类型。
//
// 所以本文件只定义「最小接口 + 带完整 json tag 的数据结构」，
// 由 app 层写适配器（internal/app/integration.go）把三套注册表翻译过来。
// 两个好处：
//   - web 层的测试可以直接塞假实现，不用建真注册表、真数据库；
//   - web 层对「当前有哪些适配器 / 插件 / 能力」零知识，加平台时它不用改。

import (
	"net/http"
	"strings"
)

// AdapterLister 列出平台适配器驱动。
//
// app 层的实现把 adapter.DriverDescriptor 翻译成 AdapterInfo：
// route_key / dedupe_scope 直接用 adapter.RouteKey 的方法输出，
// priority 取该驱动路由绑定的优先级。
type AdapterLister interface {
	List() []AdapterInfo
}

// PluginLister 列出插件及其组件。
//
// app 层的实现把 plugin.Registry 与 plugin.Plugin 翻译成 PluginInfo。
type PluginLister interface {
	// List 返回全部已注册插件，按注册顺序。
	List() []PluginInfo
}

// CapabilityLister 汇报能力清单的接线情况。
//
// 拆成三个方法而不是直接返回一个聚合结果，是因为分组（groups）的聚合规则
// 属于契约（顺序按清单首次出现顺序），这条规则放在 web 层才能被测试直接验证。
type CapabilityLister interface {
	// Total 是权威能力清单的总项数，对应 capability.Count()。
	Total() int
	// Wired 返回已接线的能力名，对应 capability.Registry.WiredNames()。
	Wired() []string
	// Names 返回权威清单的完整顺序（capability.All()），
	// 分组按这个顺序首次出现聚合 —— **不是字典序**。
	Names() []string
}

// AdapterInfo 是「适配器」页签里的一张卡。
//
// 字段顺序与契约第 2 节的示例保持一致，便于前后端对照核对。
type AdapterInfo struct {
	// DriverID 是全局唯一的驱动标识，例如 "qq.official"。
	DriverID string `json:"driver_id"`
	// Kind 是驱动实现类型，对齐 adapter.DriverKind（native / local）。
	Kind string `json:"kind"`
	// Platform 是驱动负责的平台名，小写。
	Platform string `json:"platform"`
	// AccountID 是该驱动代表的机器人账号，空表示不限。
	AccountID string `json:"account_id"`
	// Scope 是额外路由作用域，空表示不限。
	Scope string `json:"scope"`
	// PluginID 是提供该驱动的插件 ID，内置驱动为空。
	PluginID string `json:"plugin_id"`
	// Priority 是该驱动在其路由键上的绑定优先级，数值越大越优先。
	Priority int `json:"priority"`
	// RouteKey 是 platform:account|*:scope|* 形态的路由键字符串。
	//
	// 由 app 层用 adapter.RouteKey.String() 生成，**不在前端重新拼**：
	// 拼法唯一，两处才可能一致。
	RouteKey string `json:"route_key"`
	// DedupeScope 是跨驱动共享的去重作用域，格式与 RouteKey 相同
	// （对齐 adapter.RouteKey.DedupeScope，当前实现就是 String()）。
	DedupeScope string `json:"dedupe_scope"`
	// Primary 表示该驱动是否是它自己那条路由键上优先级最高的。
	//
	// 由本包的 markPrimary 按 RouteKey + Priority 算出：
	// 只有同路由键上存在更高优先级的驱动时才为 false，
	// 所以「一个路由键只有一个驱动」时恒为 true。
	Primary bool `json:"primary"`
	// Metadata 是驱动的额外元数据。无值时是 {}，不是 null。
	Metadata map[string]string `json:"metadata"`
}

// PluginInfo 是「插件」页签里的一张卡。
type PluginInfo struct {
	// ID 是插件唯一标识，例如 "builtin.tools"。
	ID string `json:"id"`
	// Name 是展示名。
	Name string `json:"name"`
	// Version 是插件版本，三段式。
	Version string `json:"version"`
	// State 是生命周期状态，取值与 plugin.State 常量逐字一致：
	// discovered / loaded / ready / failed / unloaded。
	// 只有 ready 的插件组件真的生效了。
	State string `json:"state"`
	// Error 是加载失败原因，state 不是 failed 时为空串。
	//
	// 当前恒为空串：plugin.Registry 只暴露了 State(id)，没有暴露
	// 内部的 entry.err，拿不到失败原因。这里诚实留空，不编造文案；
	// 要填需要先给 Registry 加一个只读方法（例如 StateOf(id) (State, string, bool)），
	// 那属于改插件注册表，不在本接口的范围内。前端拿到的字段始终存在，
	// 只是暂时为空串。
	Error string `json:"error"`
	// ComponentCount 是 Components 的长度。
	//
	// 由 handleIntegrations 按 len(Components) 填，不另外取数：
	// 两处各取一次必然会在某天漂移成「卡片写 6 个、列表只有 5 个」。
	ComponentCount int `json:"component_count"`
	// Components 是该插件声明并已生效的组件。无值时是 []，不是 null。
	Components []PluginComponent `json:"components"`
}

// PluginComponent 是插件里的一个组件。
//
// 必须带 ComponentType：同一个工具集插件将来可能同时有 TOOL 和 COMMAND，
// 不标类型前端没法分组显示。
type PluginComponent struct {
	// Name 是组件名，同一插件内唯一。
	Name string `json:"name"`
	// ComponentType 是组件类型：TOOL / COMMAND / HOOK_HANDLER /
	// EVENT_HANDLER / ADAPTER，对齐 plugin.ComponentType。
	ComponentType string `json:"component_type"`
	// Description 是给模型或用户看的说明。
	Description string `json:"description"`
	// ChatScope 限定生效的聊天类型：all / group / private。
	// 空值已规范成 all（对齐 plugin.ChatScope.Normalized）。
	ChatScope string `json:"chat_scope"`
}

// CapabilityInfo 是「能力」页签的数据。
type CapabilityInfo struct {
	// Total 是权威清单的总项数。
	Total int `json:"total"`
	// WiredCount 是已接线数，等于 len(Wired)。
	WiredCount int `json:"wired_count"`
	// Wired 是已接线的能力名。
	Wired []string `json:"wired"`
	// Unwired 是未接线的能力名，按权威清单顺序排列。
	Unwired []string `json:"unwired"`
	// Groups 是按能力名点号前那段聚合的分组统计。
	// 顺序按清单首次出现顺序，**不是字典序**。
	Groups []CapabilityGroup `json:"groups"`
}

// CapabilityGroup 是一个能力分组的接线统计。
type CapabilityGroup struct {
	// Group 是分组名，即能力名点号前的那段（例如 "send"）。
	Group string `json:"group"`
	// Wired 是该组已接线数。
	Wired int `json:"wired"`
	// Total 是该组总项数。
	Total int `json:"total"`
}

// integrationsResponse 是 GET /api/integrations 的响应体。
//
// 三段各带 total：前端要显示「共 N 个」，让它拿 len(items) 也行，
// 但 total 是服务端口径（后续分页时两者会不同），显式给出更稳。
type integrationsResponse struct {
	Adapters     integrationsAdapters `json:"adapters"`
	Plugins      integrationsPlugins  `json:"plugins"`
	Capabilities CapabilityInfo       `json:"capabilities"`
}

// integrationsAdapters 是响应里的适配器段。
type integrationsAdapters struct {
	Total int           `json:"total"`
	Items []AdapterInfo `json:"items"`
}

// integrationsPlugins 是响应里的插件段。
type integrationsPlugins struct {
	Total int          `json:"total"`
	Items []PluginInfo `json:"items"`
}

// handleIntegrations 返回集成页需要的三段数据。
//
// 三个 lister 允许为 nil（测试场景、以及 WebUI 单独起的场景）：
// 此时对应段返回空列表而不是 500 —— 集成页展示的是「本构建版本有什么」，
// 没有注册表等价于「什么都没有」，不是错误。
func (s *Server) handleIntegrations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "只支持 GET"})
		return
	}

	// 适配器。
	ads := []AdapterInfo{}
	if s.adapters != nil {
		ads = s.adapters.List()
	}
	ads = emptyIfNil(ads)
	normalizeAdapters(ads)
	markPrimary(ads)

	// 插件。
	plgs := []PluginInfo{}
	if s.plugins != nil {
		plgs = s.plugins.List()
	}
	plgs = emptyIfNil(plgs)
	for i := range plgs {
		if plgs[i].Components == nil {
			// nil 会序列化成 null，前端 forEach 直接抛错（AGENTS 第 67 条）。
			plgs[i].Components = []PluginComponent{}
		}
		// 单一来源：数量永远等于列表长度，不依赖调用方填对。
		plgs[i].ComponentCount = len(plgs[i].Components)
	}

	writeJSON(w, http.StatusOK, integrationsResponse{
		Adapters:     integrationsAdapters{Total: len(ads), Items: ads},
		Plugins:      integrationsPlugins{Total: len(plgs), Items: plgs},
		Capabilities: s.capabilityInfo(),
	})
}

// normalizeAdapters 把可空字段收成「空值形态」，并剔掉前端用不上的噪声。
//
// 只做 nil → 零值 的替换：metadata 指向调用方给的 map 时不去改它，
// 直接换成一个新 map，避免碰到注册表里共享的那份数据。
func normalizeAdapters(items []AdapterInfo) {
	for i := range items {
		if items[i].Metadata == nil {
			items[i].Metadata = map[string]string{}
		}
	}
}

// markPrimary 标记每条路由键上优先级最高的驱动。
//
// 口径（契约第 2 节）：`primary` 是「该驱动是否是**它自己那条路由键**上
// 优先级最高的」。所以比较只在同一个 route_key 内部进行，
// 不同路由键之间不互相影响 —— 当前只有一个驱动时恒为 true。
//
// 同优先级并列时全部为 true：没有谁压过谁，硬点一个会让前端显示的
// 「主驱动」随注册顺序变，那是假信息。
func markPrimary(items []AdapterInfo) {
	if len(items) == 0 {
		return
	}

	maxPri := make(map[string]int, len(items))
	seen := make(map[string]bool, len(items))
	for _, it := range items {
		// seen 单独判断：优先级可能是负数，用 0 当「没出现过」的哨兵会漏掉。
		if !seen[it.RouteKey] || it.Priority > maxPri[it.RouteKey] {
			maxPri[it.RouteKey] = it.Priority
			seen[it.RouteKey] = true
		}
	}
	for i := range items {
		items[i].Primary = items[i].Priority == maxPri[items[i].RouteKey]
	}
}

// capabilityInfo 组装能力段的全部数据。
func (s *Server) capabilityInfo() CapabilityInfo {
	// 显式初始化：契约与 AGENTS 第 67 条都要求空数据给 [] 而不是 null。
	info := CapabilityInfo{
		Wired:   []string{},
		Unwired: []string{},
		Groups:  []CapabilityGroup{},
	}
	if s.capabilities == nil {
		return info
	}

	info.Total = s.capabilities.Total()

	wiredSet := make(map[string]bool, len(info.Wired))
	for _, name := range s.capabilities.Wired() {
		info.Wired = append(info.Wired, name)
		wiredSet[name] = true
	}
	info.WiredCount = len(info.Wired)

	// 未接线按权威清单顺序遍历得出（对齐 capability.Registry.SelfCheck），
	// 这样前端「展开某组看到置灰的那几项」与后端列出顺序一致。
	groupIndex := make(map[string]int, 8)
	for _, name := range s.capabilities.Names() {
		wired := wiredSet[name]
		if !wired {
			info.Unwired = append(info.Unwired, name)
		}

		// 分组按首次出现顺序聚合，不能用字典序：
		// 契约第 2 节说明了理由 —— 要和参考实现的注册顺序对得上，
		// 否则人工核对时会错位。
		group := capabilityGroup(name)
		idx, ok := groupIndex[group]
		if !ok {
			idx = len(info.Groups)
			groupIndex[group] = idx
			info.Groups = append(info.Groups, CapabilityGroup{Group: group})
		}
		info.Groups[idx].Total++
		if wired {
			info.Groups[idx].Wired++
		}
	}
	return info
}

// capabilityGroup 取能力名点号前的那段作为分组名。
//
// 与 capability.Name.Group() 的实现一致。web 包不能 import 那个包
// （见文件头），所以这里保留一份同样的实现 —— 它只是一行字符串切分，
// 不值得为它开一个跨包依赖。
func capabilityGroup(name string) string {
	if i := strings.IndexByte(name, '.'); i >= 0 {
		return name[:i]
	}
	return name
}
