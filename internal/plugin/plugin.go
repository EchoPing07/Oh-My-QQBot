// Package plugin 提供编译期注册的插件系统。
//
// # 为什么不用 Go 标准库的 plugin 包
//
// 这是被实测否决的，不是偏好：
//
//	> go build -o t.exe useplugin.go   # 编译通过
//	> .\t.exe
//	<nil> plugin: not implemented
//
// 根因在 $GOROOT/src/plugin/plugin_stubs.go 的构建约束：
//
//	//go:build (!linux && !freebsd && !darwin) || !cgo
//
// 本项目的产物是 oh-my-qqbot.exe（Windows + CGO_ENABLED=0），两个条件全中，
// plugin.Open 永远返回这个 stub。即便切到 Linux，plugin 仍然要求插件与宿主
// 逐位一致的工具链、build tags、flag 与全部共享依赖源码，且没有 Close()。
// Go 核心团队的说法是「Plugins have not been a priority on any platform.
// They barely work anywhere.」
//
// 社区的选择也印证这一点：ZeroBot-Plugin（2647★）的插件全是 init() +
// import _ 编译进主程序；唯一做过运行时 .so 加载的 ZeroBot-Plugin-Dynamic
// 已 archived，描述原文是「不支持 Windows，需要 CGO」。
//
// 参考实现 MaiBot 自己也没做进程内加载：它的插件是 Python 子进程 +
// MsgPack-RPC（见 refs/MaiBot/src/plugin_runtime/transport/base.py）。
//
// # 因此本包的设计
//
// 插件是编译进主程序的 Go 包，通过 Registry 静态注册。加插件 = 加一个文件
// + 一行注册，代价是需要重新编译，换来的是零新依赖、类型安全、零版本漂移。
package plugin

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
)

// 生命周期状态。
//
// 对齐 refs/MaiBot v1.4.8 的 src/plugin_runtime/host/supervisor.py：
// 参考实现把「进程阶段」和「插件激活状态」分开，这里合并成一个状态机，
// 因为编译期插件没有子进程可言，pid 级的阶段没有意义。
type State string

const (
	// StateDiscovered 插件已被 Registry 发现，但还没调用 Load。
	StateDiscovered State = "discovered"
	// StateLoaded Load 已成功返回，插件持有的资源已就绪。
	StateLoaded State = "loaded"
	// StateReady 所有组件声明已注册到宿主，插件可以接流量。
	StateReady State = "ready"
	// StateFailed Load 或组件注册失败。失败的插件不会被执行。
	StateFailed State = "failed"
	// StateUnloaded 已调用 Unload 并且卸载成功。
	StateUnloaded State = "unloaded"
)

// 插件系统的错误。
var (
	// ErrDuplicatePlugin 同一个 ID 被注册两次。
	ErrDuplicatePlugin = errors.New("plugin: 插件 ID 重复注册")
	// ErrInvalidPlugin 插件元信息不合法（ID 或 Name 为空）。
	ErrInvalidPlugin = errors.New("plugin: 插件定义不合法")
	// ErrIllegalTransition 生命周期状态迁移不合法。
	ErrIllegalTransition = errors.New("plugin: 非法的生命周期迁移")
)

// Plugin 是所有插件必须实现的接口。
//
// 方法刻意保持很少：参考实现的 Python 插件有 on_load / on_unload /
// on_config_update 三个生命周期回调（见 maibot-plugin-sdk 的 guide.md），
// 我们不要 on_config_update —— 配置热更新由 config.Store 的原子快照承担，
// 插件通过 Context.Config 每次现读，不需要额外回调。
type Plugin interface {
	// ID 是插件唯一标识，建议用 "作者.插件名" 形态（对齐 manifest v2 的 id 约定）。
	ID() string
	// Name 是展示名。
	Name() string
	// Version 是插件版本，三段式。
	Version() string
	// Load 初始化插件。ctx 随宿主退出而取消。
	//
	// pctx 是宿主注入的运行时上下文，插件通过它访问能力端口。
	// Load 里可以安全地调用能力端口：对齐参考实现的约定，
	// 能力在 on_load 之前已经完成注入。
	Load(ctx context.Context, pctx *Context) error
	// Unload 释放资源。必须幂等 —— 宿主可能重复调用。
	Unload() error
}

// Declaration 是插件向宿主声明的单个组件。
//
// 对齐 refs/MaiBot v1.4.8 的 src/plugin_runtime/protocol/envelope.py:
// ComponentDeclaration（name / component_type / plugin_id / chat_scope /
// allowed_session / metadata）。
//
// 1.4.0 移除了旧的 Action 组件，只剩 Tool / Command / EventHandler /
// HookHandler / MessageGateway / LLMProvider / HomeCard / ReplyExtension。
// 我们只实现与「不做子代理 / 不做 MCP」决策不冲突的几类。
type Declaration struct {
	// Name 是组件名称，在同一插件内唯一。
	Name string `json:"name"`
	// Type 是组件类型。
	Type ComponentType `json:"component_type"`
	// Description 是给模型或用户看的说明。
	Description string `json:"description,omitempty"`
	// ChatScope 限定生效的聊天类型：all / group / private。
	//
	// 对齐参考实现 ComponentDeclaration.chat_scope，默认 all。
	ChatScope ChatScope `json:"chat_scope,omitempty"`
	// AllowedSessions 限定生效的具体会话。空表示不限制。
	AllowedSessions []string `json:"allowed_session,omitempty"`
	// Metadata 是组件自定义元数据。
	Metadata map[string]any `json:"metadata,omitempty"`
}

// ComponentType 是组件类型。
//
// 取值对齐 refs/MaiBot v1.4.8 的 ComponentDeclaration.component_type。
type ComponentType string

const (
	// ComponentTool 是模型可调用的工具。
	ComponentTool ComponentType = "TOOL"
	// ComponentCommand 是用户输入触发的命令。
	ComponentCommand ComponentType = "COMMAND"
	// ComponentHookHandler 是命名 Hook 的处理器。
	ComponentHookHandler ComponentType = "HOOK_HANDLER"
	// ComponentEventHandler 是事件监听器。
	ComponentEventHandler ComponentType = "EVENT_HANDLER"
	// ComponentAdapter 是平台适配器驱动。
	//
	// 参考实现用 MESSAGE_GATEWAY 表示适配器插件提供的网关组件。
	// 我们叫 Adapter 是因为 Go 侧的适配器接口就是 internal/adapter.Driver，
	// 用同一个词避免「网关 / 驱动 / 适配器」三个名字指一个东西。
	ComponentAdapter ComponentType = "ADAPTER"
)

// ChatScope 限定组件生效的聊天类型。
//
// 对齐 refs/MaiBot v1.4.8 的 chat_scope（all / group / private）。
type ChatScope string

const (
	// ScopeAll 不限聊天类型。
	//
	// 注意：参考实现自己的全部内置工具都写着 "all"，
	// 这套机制真正的用途是留给插件工具的。
	ScopeAll ChatScope = "all"
	// ScopeGroup 仅群聊。
	ScopeGroup ChatScope = "group"
	// ScopePrivate 仅私聊。
	ScopePrivate ChatScope = "private"
)

// Valid 判断 ChatScope 取值是否合法。空值视为 all。
func (s ChatScope) Valid() bool {
	switch s {
	case "", ScopeAll, ScopeGroup, ScopePrivate:
		return true
	default:
		return false
	}
}

// Normalized 返回规范化后的值，空值转成 all。
func (s ChatScope) Normalized() ChatScope {
	if s == "" {
		return ScopeAll
	}
	return s
}

// entry 是注册表里的一条记录。
type entry struct {
	plugin Plugin
	state  State
	// decls 是 Load 之后收集到的组件声明。
	decls []Declaration
	// err 记录失败原因，state 为 Failed 时非空。
	err error
}

// Registry 是插件注册表。
//
// 并发模型与 internal/tool.Registry 一致：一把 RWMutex 保护 map 与顺序切片。
// 插件注册发生在启动阶段，运行期只有读。
type Registry struct {
	mu      sync.RWMutex
	entries map[string]*entry
	order   []string
}

// NewRegistry 创建空注册表。
func NewRegistry() *Registry {
	return &Registry{entries: make(map[string]*entry)}
}

// Register 注册一个插件。
//
// 只做登记与元信息校验，不调用 Load —— 加载时机由宿主决定，
// 因为插件加载可能需要先建好数据库、LLM 客户端等依赖。
// 重复 ID 或元信息不合法都返回错误，不静默覆盖：
// 静默覆盖的表现是「后注册的插件悄悄替换了前一个」，极难排查。
func (r *Registry) Register(p Plugin) error {
	if p == nil {
		return fmt.Errorf("%w: 插件为 nil", ErrInvalidPlugin)
	}
	id := p.ID()
	if id == "" {
		return fmt.Errorf("%w: 插件 ID 不能为空", ErrInvalidPlugin)
	}
	if p.Name() == "" {
		return fmt.Errorf("%w: 插件 %q 的 Name 不能为空", ErrInvalidPlugin, id)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.entries[id]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicatePlugin, id)
	}
	r.entries[id] = &entry{plugin: p, state: StateDiscovered}
	r.order = append(r.order, id)
	return nil
}

// MustRegister 注册并 panic，用于内置插件。
func (r *Registry) MustRegister(p Plugin) {
	if err := r.Register(p); err != nil {
		panic(err)
	}
}

// Get 按 ID 取插件。
func (r *Registry) Get(id string) (Plugin, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.entries[id]
	if !ok {
		return nil, false
	}
	return e.plugin, true
}

// State 返回插件当前状态。插件不存在时返回空串与 false。
func (r *Registry) State(id string) (State, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.entries[id]
	if !ok {
		return "", false
	}
	return e.state, true
}

// IDs 返回全部插件 ID，按注册顺序。
func (r *Registry) IDs() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.order...)
}

// Len 返回已注册插件数。
func (r *Registry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.order)
}

// LoadAll 按注册顺序依次加载全部插件。
//
// 单个插件失败不会中断其余插件的加载：失败的记成 StateFailed 并通过
// LoadReport 报出来，宿主决定怎么处理。理由与参考实现的
// RunnerReadyPayload 一致 —— 它同样把 failed_plugins 和 loaded_plugins
// 一起上报，而不是整体放弃。
//
// 返回的报告里，Failed 非空不代表 LoadAll 返回 error；
// error 只在「上下文本身有问题」时返回。
func (r *Registry) LoadAll(ctx context.Context, newCtx func(p Plugin) *Context) (*LoadReport, error) {
	report := &LoadReport{
		Loaded:       make([]string, 0, len(r.order)),
		Failed:       make(map[string]string),
		Declarations: make(map[string][]Declaration),
	}

	for _, id := range r.IDs() {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		r.loadOne(ctx, id, newCtx, report)
	}
	return report, nil
}

// loadOne 加载单个插件并收集它的组件声明。
func (r *Registry) loadOne(ctx context.Context, id string, newCtx func(p Plugin) *Context, report *LoadReport) {
	r.mu.RLock()
	e, ok := r.entries[id]
	r.mu.RUnlock()
	if !ok {
		return
	}

	pctx := newCtx(e.plugin)
	if pctx == nil {
		r.fail(id, errors.New("plugin: 宿主没有提供 Context"), report)
		return
	}

	if err := e.plugin.Load(ctx, pctx); err != nil {
		r.fail(id, err, report)
		return
	}

	// 组件声明由插件在 Load 里通过 Context.Declare 提交，
	// 这里一次性取出来校验。
	decls := pctx.Declarations()
	if err := validateDeclarations(e.plugin.ID(), decls); err != nil {
		r.fail(id, err, report)
		return
	}

	r.mu.Lock()
	e.state = StateReady
	e.decls = decls
	r.mu.Unlock()

	report.Loaded = append(report.Loaded, id)
	report.Declarations[id] = decls
}

// fail 把插件标记为失败。
func (r *Registry) fail(id string, err error, report *LoadReport) {
	r.mu.Lock()
	if e, ok := r.entries[id]; ok {
		e.state = StateFailed
		e.err = err
	}
	r.mu.Unlock()
	report.Failed[id] = err.Error()
}

// UnloadAll 按注册的逆序卸载全部插件。
//
// 逆序是必须的：后加载的插件可能依赖先加载的，先拆后加载的才对。
// 单个插件卸载失败不阻止其余插件卸载 —— 卸载阶段「尽量都拆掉」
// 比「遇到第一个错误就停」安全，否则会把已占用的资源留在那里。
func (r *Registry) UnloadAll() *UnloadReport {
	report := &UnloadReport{Failed: make(map[string]string)}

	ids := r.IDs()
	for i := len(ids) - 1; i >= 0; i-- {
		id := ids[i]

		r.mu.RLock()
		e, ok := r.entries[id]
		var state State
		if ok {
			state = e.state
		}
		r.mu.RUnlock()

		if !ok || state == StateDiscovered || state == StateUnloaded {
			continue
		}

		if err := e.plugin.Unload(); err != nil {
			report.Failed[id] = err.Error()
			continue
		}

		r.mu.Lock()
		e.state = StateUnloaded
		e.decls = nil
		r.mu.Unlock()
		report.Unloaded = append(report.Unloaded, id)
	}
	return report
}

// Declarations 返回全部插件的组件声明，按插件注册顺序。
func (r *Registry) Declarations() map[string][]Declaration {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make(map[string][]Declaration, len(r.entries))
	for _, id := range r.order {
		if e := r.entries[id]; e != nil && len(e.decls) > 0 {
			out[id] = append(make([]Declaration, 0, len(e.decls)), e.decls...)
		}
	}
	return out
}

// ComponentsOfType 收集全部插件声明的某一类组件，按插件注册顺序。
//
// 返回的元素带上来源插件 ID，因为宿主注册工具/命令时需要区分归属。
// 没有匹配时返回空切片而不是 nil：这个结果会被宿主的 API 直接序列化，
// nil 会变成 null。AGENTS.md 第 67 条记过这个坑。
func (r *Registry) ComponentsOfType(t ComponentType) []ComponentRef {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]ComponentRef, 0)
	for _, id := range r.order {
		e := r.entries[id]
		if e == nil || e.state != StateReady {
			continue
		}
		for _, d := range e.decls {
			if d.Type == t {
				out = append(out, ComponentRef{PluginID: id, Declaration: d})
			}
		}
	}
	return out
}

// ComponentRef 是一条带归属的组件声明。
type ComponentRef struct {
	// PluginID 是声明该组件的插件。
	PluginID string
	// Declaration 是组件声明本身。
	Declaration Declaration
}

// LoadReport 是一次批量加载的结果。
//
// 对齐参考实现 protocol/envelope.py 的 RunnerReadyPayload，
// 它同样同时上报 loaded_plugins 与 failed_plugins。
type LoadReport struct {
	// Loaded 是加载成功的插件 ID，按注册顺序。
	Loaded []string
	// Failed 是失败的插件及原因。
	Failed map[string]string
	// Declarations 是各插件提交的组件声明。
	Declarations map[string][]Declaration
}

// OK 判断是否全部插件都加载成功。
func (r *LoadReport) OK() bool { return len(r.Failed) == 0 }

// FailedIDs 返回失败插件 ID，按字典序，便于稳定输出与断言。
func (r *LoadReport) FailedIDs() []string {
	out := make([]string, 0, len(r.Failed))
	for id := range r.Failed {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// UnloadReport 是一次批量卸载的结果。
type UnloadReport struct {
	// Unloaded 是卸载成功的插件 ID，按卸载（逆注册）顺序。
	Unloaded []string
	// Failed 是卸载失败的插件及原因。
	Failed map[string]string
}

// OK 判断是否全部插件都卸载成功。
func (r *UnloadReport) OK() bool { return len(r.Failed) == 0 }

// validateDeclarations 校验一个插件提交的全部组件声明。
//
// 校验必须在注册到宿主之前做完，理由照抄参考实现在插件注册阶段的处理：
// 声明不合法时直接让插件加载失败，而不是「加载成功但组件没生效」
// 这种半成功状态 —— 后者比直接失败难查得多。
func validateDeclarations(pluginID string, decls []Declaration) error {
	seen := make(map[string]ComponentType, len(decls))
	for i, d := range decls {
		if d.Name == "" {
			return fmt.Errorf("%w: 插件 %q 的第 %d 个组件缺少 Name", ErrInvalidPlugin, pluginID, i+1)
		}
		if d.Type == "" {
			return fmt.Errorf("%w: 插件 %q 的组件 %q 缺少 Type", ErrInvalidPlugin, pluginID, d.Name)
		}
		if !validComponentType(d.Type) {
			return fmt.Errorf("%w: 插件 %q 的组件 %q 类型 %q 不认识",
				ErrInvalidPlugin, pluginID, d.Name, d.Type)
		}
		if !d.ChatScope.Valid() {
			return fmt.Errorf("%w: 插件 %q 的组件 %q chat_scope=%q 不合法",
				ErrInvalidPlugin, pluginID, d.Name, d.ChatScope)
		}
		if prev, dup := seen[d.Name]; dup {
			return fmt.Errorf("%w: 插件 %q 的组件名 %q 重复（类型 %q 与 %q）",
				ErrInvalidPlugin, pluginID, d.Name, prev, d.Type)
		}
		seen[d.Name] = d.Type
	}
	return nil
}

// validComponentType 判断组件类型是否是已知取值。
func validComponentType(t ComponentType) bool {
	switch t {
	case ComponentTool, ComponentCommand, ComponentHookHandler,
		ComponentEventHandler, ComponentAdapter:
		return true
	default:
		return false
	}
}
