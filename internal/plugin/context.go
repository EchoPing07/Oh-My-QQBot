package plugin

import (
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
)

// ErrNotWired 表示某项能力端口没有被宿主注入。
//
// 这条约定是刻意学来的，也是最值得抄的一条：
// 插件调用一个宿主没接线（或本构建版本没实现）的能力时，
// 必须返回明确的错误，绝不返回「看起来成功的空结果」。
//
// 反面例子是静默失败 —— 插件以为发出去了一条消息、其实什么都没发生，
// 表现是「插件日志显示成功，群里什么都没有」，排查成本极高。
var ErrNotWired = errors.New("plugin: 能力端口未接线")

// Context 是注入给插件的运行时上下文。
//
// 对齐参考实现的 PluginContext（maibot-plugin-sdk 的 guide.md）：
// 插件的所有能力都从这里拿，不允许直接 import 宿主内部包。
//
// 与参考实现的差异：
// 参考实现的 ctx 每次能力调用都要发一次 RPC 到宿主进程；
// 我们是同一进程内的编译期插件，能力端口就是接口值，调用即函数调用，
// 没有序列化开销。因此这里不叫「代理（proxy）」而是「端口（port）」。
type Context struct {
	// 插件自带字段。
	id    string
	log   *logx.Logger
	paths Paths

	mu    sync.Mutex
	ports map[string]any
	decls []Declaration
	// closed 标记宿主已关闭上下文，之后的能力调用不再受支持。
	closed bool
}

// Paths 是宿主授予插件的标准目录。
//
// 对齐参考实现的 ctx.paths（data_dir / runtime_dir）：
// 插件不能自己拼路径，只能用宿主给的目录。
// 理由是可运维性 —— 用户想整体备份或清理插件数据时，
// 需要知道数据到底在哪个目录，散在插件自选的路径里就没法统一处理。
type Paths struct {
	// DataDir 是持久化数据目录，对应 data/plugins/<plugin_id>/。
	DataDir string
	// RuntimeDir 是非持久的运行时目录，对应 temp/plugins/<plugin_id>/。
	RuntimeDir string
	// ConfigDir 是该插件的配置目录。
	ConfigDir string
}

// ContextOptions 是构造 Context 的参数。
type ContextOptions struct {
	// ID 是插件 ID，用于日志名与目录归属。
	ID string
	// Paths 是宿主授予的标准目录。
	Paths Paths
}

// NewContext 创建一个插件上下文。
func NewContext(opts ContextOptions) *Context {
	return &Context{
		id:    opts.ID,
		log:   logx.Get("plugin." + opts.ID),
		paths: opts.Paths,
		ports: make(map[string]any),
	}
}

// ID 返回插件 ID。
func (c *Context) ID() string { return c.id }

// Logger 返回带插件名前缀的日志器，名称为 plugin.<plugin_id>。
//
// 对齐参考实现：它的 ctx.logger 同样是 plugin.<plugin_id> 命名的标准 Logger，
// 这样在 WebUI 日志页按插件过滤可以直接用名字前缀匹配。
func (c *Context) Logger() *logx.Logger { return c.log }

// Paths 返回宿主授予的标准目录。
func (c *Context) Paths() Paths { return c.paths }

// Provide 注入一个能力端口实现。
//
// 由宿主在插件 Load 之前调用，插件侧只读。
// 端口按能力名注册，名称必须来自 CapabilityNames 的权威清单 ——
// 随便起名字的能力没人会去调用，等于死配置。
//
// 同名重复注入直接 panic：这是宿主装配期的编程错误，
// 不是运行期可恢复的状况，早炸比静默覆盖好。
func (c *Context) Provide(name string, impl any) {
	if name == "" {
		panic("plugin: 能力端口名不能为空")
	}
	if impl == nil {
		panic(fmt.Sprintf("plugin: 能力端口 %q 的实现为 nil", name))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		panic(fmt.Sprintf("plugin: 上下文已关闭，不能再注入能力端口 %q", name))
	}
	if _, exists := c.ports[name]; exists {
		panic(fmt.Sprintf("plugin: 能力端口 %q 重复注入", name))
	}
	c.ports[name] = impl
}

// Port 取一个能力端口的实现。
//
// 返回的错误是 ErrNotWired 的包装，带上能力名 ——
// 「未接线」必须能被调用方明确识别，同时要能一眼看出是哪一项。
func (c *Context) Port(name string) (any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	impl, ok := c.ports[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotWired, name)
	}
	return impl, nil
}

// HasPort 判断某个能力端口是否已注入。
func (c *Context) HasPort(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.ports[name]
	return ok
}

// WiredPorts 返回已注入的能力名，按字典序，用于启动自检与调试。
func (c *Context) WiredPorts() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.ports))
	for name := range c.ports {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Declare 提交一个组件声明。
//
// 插件在 Load 里调用它，把自己的组件报给宿主。
// 重复提交同名组件在 Registry 校验阶段会报错，这里不拦 ——
// 集中在一处校验，避免两套规则。
func (c *Context) Declare(d Declaration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.decls = append(c.decls, d)
}

// Declarations 返回已提交的组件声明副本。
//
// 无声明时返回空切片而不是 nil：调用方会直接对这个结果做 JSON 序列化，
// nil 会变成 null，前端 forEach 直接抛错。AGENTS.md 第 67 条记过这个坑。
func (c *Context) Declarations() []Declaration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append(make([]Declaration, 0, len(c.decls)), c.decls...)
}

// Close 标记上下文已关闭并释放端口引用。
//
// 由宿主在插件 Unload 之后调用。幂等。
func (c *Context) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	c.ports = make(map[string]any)
}
