// Package adapter 提供平台适配器的抽象层。
//
// # 目标
//
// 让「可以接哪些平台」和「平台怎么实现」分开。目前只实现 QQ 官方机器人
// 一个适配器，但抽象层允许多个 —— 加平台 = 加一个实现 Driver 的类型
// + 在 Registry 里注册一行，不动 router/agent。
//
// # 参考实现
//
// 对齐 refs/MaiBot v1.4.8 的 src/platform_io/：
//
//	types.py            → RouteKey / DriverDescriptor / DeliveryReceipt
//	drivers/base.py     → PlatformIODriver 的最小契约
//	registry.py         → DriverRegistry
//	routing.py          → RouteTable（按 route key 解析候选绑定）
//	route_key_factory.py → 路由键的构造规则
//
// # 与 1.3.x 的差别（升级 refs 时同步的）
//
// 1.3.x 时代适配器是独立仓库里的 Python 插件（refs/MaiBot-QQ-Adapter），
// 走子进程 + RPC。1.4.x 把 QQ 官方适配器改成进程内原生驱动（见
// src/plugins/built_in/qq_official_adapter/）。我们照 1.4.x 的形态做：
// 适配器是进程内的 Go 类型，不走 RPC。
//
// # 为什么不直接复用 internal/qq
//
// internal/qq 是 QQ 平台的具体实现，不关心路由。适配器层负责三件 qq 包
// 不该关心的事：驱动标识、路由键、投递回执。把两者分开之后，
// 加第二个平台时 router 一行都不用改。
package adapter

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// 适配器层的错误。
var (
	// ErrDuplicateDriver 同一个 driver_id 被注册两次。
	ErrDuplicateDriver = errors.New("adapter: 驱动 ID 重复注册")
	// ErrInvalidDriver 驱动元信息不合法。
	ErrInvalidDriver = errors.New("adapter: 驱动定义不合法")
	// ErrNoDriver 找不到能处理该路由的驱动。
	ErrNoDriver = errors.New("adapter: 没有可用的驱动")
)

// DriverKind 是驱动实现类型。
//
// 对齐参考实现 types.py 的 DriverKind 枚举。参考实现有三种：
// LEGACY（旧的内置适配器链路）、PLUGIN（插件提供的网关）、LOCAL（本地/CLI）。
// 我们把 LEGACY 与 PLUGIN 合并成 Native —— 编译期插件和内置驱动在
// Go 侧没有本质区别，都是同一个进程里的接口实现，分开只会增加分支。
type DriverKind string

const (
	// KindNative 是进程内原生驱动（内置适配器、编译期插件提供的适配器）。
	KindNative DriverKind = "native"
	// KindLocal 是本地驱动，例如 CLI 控制台、WebUI 虚拟会话。
	//
	// 保留这个分类是因为我们的 WebUI 对话页就是一条本地会话（platform=webui），
	// 它需要能参与路由但不连任何外部平台。
	KindLocal DriverKind = "local"
)

// DeliveryStatus 是出站投递状态。
//
// 对齐参考实现 types.py 的 DeliveryStatus 枚举，四个取值逐字一致。
type DeliveryStatus string

const (
	// DeliveryPending 投递中（异步发送尚未确定结果时使用）。
	DeliveryPending DeliveryStatus = "pending"
	// DeliverySent 投递成功。
	DeliverySent DeliveryStatus = "sent"
	// DeliveryFailed 投递失败。
	DeliveryFailed DeliveryStatus = "failed"
	// DeliveryDropped 投递被丢弃（例如被动回复窗口耗尽、目标不可达）。
	DeliveryDropped DeliveryStatus = "dropped"
)

// ok 判断是否算成功。
func (s DeliveryStatus) ok() bool { return s == DeliverySent }

// RouteKey 是路由决策的唯一键。
//
// 对齐参考实现 types.py 的 RouteKey，字段与规范化规则逐条一致：
// platform 必须非空并转小写；account_id 与 scope 去空白后，空串视为「未设置」。
//
// 回退语义是这套设计的核心：同平台多账号时，先找「这个账号 + 这个作用域」
// 的驱动，找不到再逐级放宽，最后兜底到「该平台的任意驱动」。
// 这样单账号部署不需要填 account_id，多账号部署又能精确路由。
type RouteKey struct {
	// Platform 是平台名，例如 "qq"、"webui"。规范化后小写、非空。
	Platform string
	// AccountID 是机器人账号 ID，用于区分同平台多身份。空表示不限。
	AccountID string
	// Scope 是额外路由作用域，预留给连接实例、租户、子通道。空表示不限。
	Scope string
}

// NewRouteKey 构造并规范化路由键。
//
// platform 为空时返回错误：路由键没有平台就无从决策，
// 静默接受会让消息永远投不出去且没有任何报错。
func NewRouteKey(platform, accountID, scope string) (RouteKey, error) {
	p := strings.ToLower(strings.TrimSpace(platform))
	if p == "" {
		return RouteKey{}, fmt.Errorf("%w: platform 不能为空", ErrInvalidDriver)
	}
	return RouteKey{
		Platform:  p,
		AccountID: strings.TrimSpace(accountID),
		Scope:     strings.TrimSpace(scope),
	}, nil
}

// MustRouteKey 构造路由键，失败时 panic。用于代码里写死的常量。
func MustRouteKey(platform, accountID, scope string) RouteKey {
	k, err := NewRouteKey(platform, accountID, scope)
	if err != nil {
		panic(err)
	}
	return k
}

// ResolutionOrder 返回从最具体到最宽泛的匹配顺序。
//
// 对齐参考实现 types.py:RouteKey.resolution_order()，分支逐条一致：
//
//	有 account + 有 scope：自身 → 只 account → 只 scope → 全默认
//	只有 account：        自身 → 全默认
//	只有 scope：          自身 → 全默认
//	都没有：              自身（即全默认，不重复追加）
func (k RouteKey) ResolutionOrder() []RouteKey {
	keys := []RouteKey{k}

	defaultKey := RouteKey{Platform: k.Platform}

	switch {
	case k.AccountID != "" && k.Scope != "":
		keys = append(keys,
			RouteKey{Platform: k.Platform, AccountID: k.AccountID},
			RouteKey{Platform: k.Platform, Scope: k.Scope},
		)
	case k.AccountID != "":
		keys = append(keys, defaultKey)
	case k.Scope != "":
		keys = append(keys, defaultKey)
	}

	// 兜底键必须存在。都没有时 keys 只有自身，而自身就是 defaultKey，
	// 所以不会重复追加；有 account 或 scope 时已经追加过。
	if !containsKey(keys, defaultKey) {
		keys = append(keys, defaultKey)
	}
	return keys
}

// containsKey 判断切片里是否已有该键。
func containsKey(keys []RouteKey, target RouteKey) bool {
	for _, k := range keys {
		if k == target {
			return true
		}
	}
	return false
}

// String 实现 fmt.Stringer，便于日志输出。
func (k RouteKey) String() string {
	account := k.AccountID
	if account == "" {
		account = "*"
	}
	scope := k.Scope
	if scope == "" {
		scope = "*"
	}
	return k.Platform + ":" + account + ":" + scope
}

// DedupeScope 生成跨驱动共享的去重作用域。
//
// 对齐参考实现 types.py:RouteKey.to_dedupe_scope()，格式逐字一致：
// "<platform>:<account_id 或 *>:<scope 或 *>"。
//
// 用途：同一平台同一账号下，不同驱动不该重复处理同一条外部消息。
// 去重键按这个作用域拼，两个驱动看到的 scope 字符串才是同一个。
func (k RouteKey) DedupeScope() string {
	return k.String()
}

// DriverDescriptor 描述一个已注册的驱动。
//
// 对齐参考实现 types.py 的 DriverDescriptor。字段裁剪了一处：
// 参考实现有 plugin_id（插件提供的网关要知道归属哪个插件），
// 我们保留它是因为编译期插件正好也是这样 —— 插件提供的适配器
// 需要把 plugin_id 填上，内置驱动留空。
type DriverDescriptor struct {
	// DriverID 是全局唯一的驱动标识。
	DriverID string
	// Kind 是驱动实现类型。
	Kind DriverKind
	// Platform 是驱动负责的平台名，小写。
	Platform string
	// AccountID 是该驱动代表的机器人账号，空表示不限。
	AccountID string
	// Scope 是额外路由作用域，空表示不限。
	Scope string
	// PluginID 是提供该驱动的插件 ID，内置驱动为空。
	PluginID string
	// Metadata 是预留给路由策略或观测的额外元数据。
	Metadata map[string]string
}

// RouteKey 返回该驱动默认代表的路由键。
func (d DriverDescriptor) RouteKey() RouteKey {
	return RouteKey{Platform: d.Platform, AccountID: d.AccountID, Scope: d.Scope}
}

// normalize 规范化并校验描述字段。
//
// 对齐参考实现 DriverDescriptor.__post_init__：driver_id 去空白后不能为空，
// platform 转小写后不能为空。
func (d DriverDescriptor) normalize() (DriverDescriptor, error) {
	d.DriverID = strings.TrimSpace(d.DriverID)
	d.Platform = strings.ToLower(strings.TrimSpace(d.Platform))
	d.AccountID = strings.TrimSpace(d.AccountID)
	d.Scope = strings.TrimSpace(d.Scope)
	d.PluginID = strings.TrimSpace(d.PluginID)

	if d.DriverID == "" {
		return d, fmt.Errorf("%w: DriverID 不能为空", ErrInvalidDriver)
	}
	if d.Platform == "" {
		return d, fmt.Errorf("%w: 驱动 %q 的 Platform 不能为空", ErrInvalidDriver, d.DriverID)
	}
	if d.Kind == "" {
		return d, fmt.Errorf("%w: 驱动 %q 的 Kind 不能为空", ErrInvalidDriver, d.DriverID)
	}
	if !validKind(d.Kind) {
		return d, fmt.Errorf("%w: 驱动 %q 的类型 %q 不认识", ErrInvalidDriver, d.DriverID, d.Kind)
	}
	return d, nil
}

// validKind 判断驱动类型是否是已知取值。
func validKind(k DriverKind) bool {
	return k == KindNative || k == KindLocal
}

// InboundMessage 是一条由驱动产出的、已经规范化的入站消息。
//
// 对齐参考实现 types.py 的 InboundMessageEnvelope。
type InboundMessage struct {
	// RouteKey 是这条消息解析出的路由键。
	RouteKey RouteKey
	// DriverID 是产出该消息的驱动 ID。
	DriverID string
	// DriverKind 是产出该消息的驱动类型。
	DriverKind DriverKind
	// ExternalMessageID 是平台侧消息 ID，用于跨驱动去重。
	ExternalMessageID string
	// DedupeKey 是显式去重键。平台没有稳定消息 ID 时可以自己给一个幂等键。
	//
	// 对齐参考实现的约定：这里为空时只回退到 ExternalMessageID，
	// 不会根据消息内容去猜语义去重键 —— 猜错的后果是丢掉真实消息。
	DedupeKey string
	// Scene 是会话场景：group / private。
	Scene string
	// TargetID 是发送目标（群号或用户 OpenID）。
	TargetID string
	// Message 是平台驱动的原始消息载荷。
	//
	// 类型是 any 而不是 domain.Message，理由与 OutboundMessage.Segments 相同：
	// adapter 包不依赖任何具体平台的消息类型。
	//
	// 参考实现的做法是传 SessionMessage 整体，这里等价 ——
	// 上层拿到它之后自行断言成 domain.Message。
	Message any
}

// DedupeID 返回实际用于去重的标识。
//
// 优先级：显式 DedupeKey > ExternalMessageID。都没有时返回空串，
// 表示「这条消息无法去重」，由上层按不可去重处理。
func (m InboundMessage) DedupeID() string {
	if m.DedupeKey != "" {
		return m.DedupeKey
	}
	return m.ExternalMessageID
}

// InboundHandler 是驱动把入站消息交回上层的回调。
//
// 返回错误表示上层拒绝接收（例如过滤规则命中）。
type InboundHandler func(ctx context.Context, msg InboundMessage) error

// DeliveryReceipt 是一次出站投递的结果。
//
// 对齐参考实现 types.py 的 DeliveryReceipt。
type DeliveryReceipt struct {
	// InternalMessageID 是内部消息 ID。
	InternalMessageID string
	// RouteKey 是本次投递使用的路由键。
	RouteKey RouteKey
	// Status 是投递状态。
	Status DeliveryStatus
	// DriverID 是实际处理该投递的驱动 ID。
	DriverID string
	// DriverKind 是实际处理该投递的驱动类型。
	DriverKind DriverKind
	// ExternalMessageID 是驱动或平台返回的消息 ID。
	ExternalMessageID string
	// Error 是失败原因，成功时为空。
	Error string
}

// OK 判断这次投递是否成功。
func (r DeliveryReceipt) OK() bool { return r.Status.ok() }

// OutboundMessage 是一条要投递的出站消息。
//
// 与参考实现的差异：参考实现传 SessionMessage 整体，我们只传驱动真正
// 需要的字段。理由是我们已有 internal/agent.Sender 的签名（scene/target/
// segments/passiveTo/quote），适配器层不该比它知道得更多。
type OutboundMessage struct {
	// InternalMessageID 是内部消息 ID，用于回执关联。
	InternalMessageID string
	// Scene 是会话场景：group / private。
	Scene string
	// TargetID 是发送目标（群号或用户 OpenID）。
	TargetID string
	// Segments 是要发送的消息段。
	//
	// 用 any 而不是 []domain.Segment 是为了让 adapter 包不依赖 domain ——
	// 具体驱动在自己那一层做类型断言。这样 adapter 只依赖标准库。
	Segments any
	// PassiveTo 是要占用的被动回复目标（触发本轮的那条入站消息 ID）。
	PassiveTo string
	// Quote 是要挂的引用卡片。
	Quote any
}

// Driver 是平台适配器必须实现的最小契约。
//
// 对齐参考实现 drivers/base.py 的 PlatformIODriver：
//
//	descriptor            → Descriptor()
//	set_inbound_handler   → OnInbound()
//	emit_inbound          → 由驱动自己调用 OnInbound 注册的回调
//	start / stop          → Start() / Stop()
//	send_message          → Send()
//
// 接口刻意保持很小：参考实现的注释原文是「当前实现故意保持接口很小，
// 让中间层可以先落地，再逐步把真实收发能力迁入这套协议之下」。
type Driver interface {
	// Descriptor 返回驱动的静态描述。
	Descriptor() DriverDescriptor
	// Start 启动驱动，阻塞直到 ctx 取消或内部致命错误。
	//
	// 对齐参考实现：start 之后驱动的入站回调就已经注册好了，
	// 所以 Start 不应在返回前同步等待某件事完成（那会阻塞宿主启动）。
	Start(ctx context.Context) error
	// Stop 停止驱动并释放资源。必须幂等。
	Stop() error
	// OnInbound 注册入站回调。由 Registry 或宿主在 Start 之前注入。
	OnInbound(handler InboundHandler)
	// Send 通过该驱动投递一条出站消息。
	Send(ctx context.Context, msg OutboundMessage, route RouteKey) (DeliveryReceipt, error)
}

// Registration 是注册表里的一条记录。
type Registration struct {
	// Descriptor 是驱动描述。
	Descriptor DriverDescriptor
	// Driver 是驱动实例。
	Driver Driver
	// Binding 是该驱动在路由表上的绑定。
	Binding RouteBinding
}

// RouteBinding 表示一条从路由键到驱动的绑定。
//
// 对齐参考实现 types.py 的 RouteBinding。
type RouteBinding struct {
	// RouteKey 是该绑定覆盖的路由键。
	RouteKey RouteKey
	// DriverID 是拥有该路由的驱动 ID。
	DriverID string
	// DriverKind 是绑定驱动的类型。
	DriverKind DriverKind
	// Priority 是同一路由键上多条绑定时使用的相对优先级，数值越大越优先。
	Priority int
}

// Registry 是驱动注册表 + 路由表。
//
// 对齐参考实现把 registry.py（驱动登记）与 routing.py（路由解析）
// 分成两个类。我们合并成一个：Go 侧的驱动总是「注册即绑定」，
// 分成两个对象只会让调用方每次都要拿两把锁、走两次查找。
type Registry struct {
	mu      sync.RWMutex
	drivers map[string]*Registration
	order   []string
	// routes 是路由键 → 驱动 ID 列表。
	routes map[RouteKey][]string
	// deduper 是可选的入站去重器，见 dedupe.go。
	deduper *Deduper
}

// NewRegistry 创建空注册表。
func NewRegistry() *Registry {
	return &Registry{
		drivers: make(map[string]*Registration),
		routes:  make(map[RouteKey][]string),
	}
}

// Register 注册一个驱动。
//
// 注册即绑定：驱动的 Descriptor 决定它绑定到哪个路由键。
// 需要多条绑定时用 Bind 显式追加。
//
// 重复 driver_id 与非法描述都返回错误，不静默覆盖 ——
// 静默覆盖的表现是「后注册的适配器悄悄顶替了前一个」，
// 消息会发到不该发的账号上，且没有任何日志。
func (r *Registry) Register(d Driver, priority int) error {
	if d == nil {
		return fmt.Errorf("%w: 驱动为 nil", ErrInvalidDriver)
	}
	desc, err := d.Descriptor().normalize()
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.drivers[desc.DriverID]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateDriver, desc.DriverID)
	}

	binding := RouteBinding{
		RouteKey:   desc.RouteKey(),
		DriverID:   desc.DriverID,
		DriverKind: desc.Kind,
		Priority:   priority,
	}
	r.drivers[desc.DriverID] = &Registration{
		Descriptor: desc,
		Driver:     d,
		Binding:    binding,
	}
	r.order = append(r.order, desc.DriverID)
	r.routes[binding.RouteKey] = append(r.routes[binding.RouteKey], desc.DriverID)
	return nil
}

// MustRegister 注册并 panic，用于装配期。
func (r *Registry) MustRegister(d Driver, priority int) {
	if err := r.Register(d, priority); err != nil {
		panic(err)
	}
}

// Bind 给已注册的驱动追加一条路由绑定。
//
// 场景：一个 QQ 驱动想同时响应「qq:账号A」和「qq:账号B」两条路由。
// 目标驱动不存在时返回错误，避免写出「绑到不存在的驱动」这种死绑定。
func (r *Registry) Bind(route RouteKey, driverID string, priority int) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	reg, ok := r.drivers[driverID]
	if !ok {
		return fmt.Errorf("%w: 驱动 %q 不存在，无法绑定路由 %s", ErrNoDriver, driverID, route)
	}

	// 已绑过就更新优先级，不重复追加。
	ids := r.routes[route]
	for _, id := range ids {
		if id == driverID {
			reg.Binding.Priority = priority
			return nil
		}
	}
	r.routes[route] = append(ids, driverID)
	return nil
}

// Get 按 ID 取驱动。
func (r *Registry) Get(driverID string) (Driver, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	reg, ok := r.drivers[driverID]
	if !ok {
		return nil, false
	}
	return reg.Driver, true
}

// Registration 按 ID 取完整注册信息。
func (r *Registry) Registration(driverID string) (*Registration, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	reg, ok := r.drivers[driverID]
	if !ok {
		return nil, false
	}
	return reg, true
}

// IDs 返回全部驱动 ID，按注册顺序。
func (r *Registry) IDs() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append(make([]string, 0, len(r.order)), r.order...)
}

// Len 返回已注册驱动数。
func (r *Registry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.order)
}

// List 列出驱动描述，可按类型与平台过滤。
//
// 对齐参考实现 registry.py:list(kind=, platform=)。
func (r *Registry) List(kind DriverKind, platform string) []DriverDescriptor {
	r.mu.RLock()
	defer r.mu.RUnlock()

	platform = strings.ToLower(strings.TrimSpace(platform))
	out := make([]DriverDescriptor, 0, len(r.order))
	for _, id := range r.order {
		reg := r.drivers[id]
		if reg == nil {
			continue
		}
		if kind != "" && reg.Descriptor.Kind != kind {
			continue
		}
		if platform != "" && reg.Descriptor.Platform != platform {
			continue
		}
		out = append(out, reg.Descriptor)
	}
	return out
}

// Unregister 注销一个驱动，返回被移除的驱动实例。
//
// 对齐参考实现 registry.py:unregister，同时清掉它的全部路由绑定 ——
// 留着死绑定会让 Resolve 返回一个已经不存在的驱动。
func (r *Registry) Unregister(driverID string) (Driver, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	reg, ok := r.drivers[driverID]
	if !ok {
		return nil, false
	}
	delete(r.drivers, driverID)

	for i, id := range r.order {
		if id == driverID {
			r.order = append(r.order[:i], r.order[i+1:]...)
			break
		}
	}

	// 清掉所有指向它的绑定。
	for route, ids := range r.routes {
		kept := ids[:0]
		for _, id := range ids {
			if id != driverID {
				kept = append(kept, id)
			}
		}
		if len(kept) == 0 {
			delete(r.routes, route)
		} else {
			r.routes[route] = kept
		}
	}
	return reg.Driver, true
}

// Resolve 按路由键解析出候选驱动，从最具体到最宽泛。
//
// 对齐参考实现 routing.py:resolve_bindings：
// 沿 ResolutionOrder 逐级查找，同一驱动只出现一次（去重），
// 每一级内部按优先级降序。
//
// 没有匹配时返回 ErrNoDriver 包装，带上路由键 ——
// 「消息发不出去了，但不知道是哪个平台哪个账号」是最难排查的情况之一。
func (r *Registry) Resolve(route RouteKey) ([]Registration, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var out []Registration
	seen := make(map[string]bool)

	for _, key := range route.ResolutionOrder() {
		ids := r.routes[key]
		// 同一级内部按优先级降序，与参考实现 _sort_bindings 一致。
		sorted := append(make([]string, 0, len(ids)), ids...)
		sort.SliceStable(sorted, func(i, j int) bool {
			a, b := r.drivers[sorted[i]], r.drivers[sorted[j]]
			if a == nil || b == nil {
				return false
			}
			return a.Binding.Priority > b.Binding.Priority
		})

		for _, id := range sorted {
			if seen[id] {
				continue
			}
			reg := r.drivers[id]
			if reg == nil {
				continue
			}
			seen[id] = true
			out = append(out, *reg)
		}
	}

	if len(out) == 0 {
		return nil, fmt.Errorf("%w: 路由 %s", ErrNoDriver, route)
	}
	return out, nil
}

// Send 选一个驱动投递出站消息。
//
// 选择策略：按 Resolve 的顺序逐个尝试，第一个成功的就返回。
// 全部失败时返回最后一个回执 —— 它通常包含最有价值的具体原因
// （例如「被动回复窗口已耗尽」），而不是笼统的「全部失败」。
//
// 与参考 manager.py:525-613 的刻意偏离（已确认，见 docs/align/01-qq-adapter.md §4-6）：
// 参考向解析出的**全部**驱动各投一次并聚合 DeliveryBatch；我们逐个 fallback 取首个成功。
// 只有一个平台时两者等价，广播语义会导致「同一条回复在群里出现两次」。
func (r *Registry) Send(ctx context.Context, msg OutboundMessage, route RouteKey) (DeliveryReceipt, error) {
	candidates, err := r.Resolve(route)
	if err != nil {
		return DeliveryReceipt{RouteKey: route, Status: DeliveryFailed, Error: err.Error()}, err
	}

	var last DeliveryReceipt
	for _, reg := range candidates {
		if err := ctx.Err(); err != nil {
			return last, err
		}
		receipt, sendErr := reg.Driver.Send(ctx, msg, route)
		if receipt.DriverID == "" {
			receipt.DriverID = reg.Descriptor.DriverID
		}
		if receipt.DriverKind == "" {
			receipt.DriverKind = reg.Descriptor.Kind
		}
		if receipt.RouteKey == (RouteKey{}) {
			receipt.RouteKey = route
		}
		if sendErr == nil && receipt.OK() {
			return receipt, nil
		}
		if sendErr != nil && receipt.Error == "" {
			receipt.Error = sendErr.Error()
		}
		if receipt.Status == "" {
			receipt.Status = DeliveryFailed
		}
		last = receipt
	}

	if last.Status == "" {
		last = DeliveryReceipt{RouteKey: route, Status: DeliveryFailed}
	}
	return last, fmt.Errorf("%w: 路由 %s 的全部驱动都投递失败: %s",
		ErrNoDriver, route, last.Error)
}

// SendByRoute 按外部构造的路由键投递，先规范化再发。
//
// 这是「出站走适配器路由」的对外入口（报告 §2.15）。
// 与直接调 Send 的差别只有一处：**路由键在入口处规范化**
// （platform 转小写、去空白、空串校验）。
//
// 为什么需要它：生产出站此前一直是 agent.Sender 直连 qq.Adapter
// （router/hub.go:245-248），Registry.Send 全仓只有测试在调 ——
// 也就是说「加平台只需加一个驱动」只对入站成立，出站绕过路由键。
// 装配层（app.go 的 adapterSender）现在应当走这里。
//
// platform 为空时返回错误而不是兜底：路由键没有平台就无从决策，
// 静默接受会让消息永远投不出去且没有任何报错。
func (r *Registry) SendByRoute(ctx context.Context, route RouteKey, msg OutboundMessage) (DeliveryReceipt, error) {
	normalized, err := NewRouteKey(route.Platform, route.AccountID, route.Scope)
	if err != nil {
		return DeliveryReceipt{Status: DeliveryFailed, Error: err.Error()}, err
	}
	return r.Send(ctx, msg, normalized)
}

// SendByPlatform 是 SendByRoute 的字符串版本，省掉调用方自己构造 RouteKey。
//
// 出站路径里 platform/accountID/scope 三件套本来就是从会话信息里拼出来的，
// 让每个调用点重复 NewRouteKey 只会多一处可能写错的地方。
func (r *Registry) SendByPlatform(ctx context.Context, platform, accountID, scope string, msg OutboundMessage) (DeliveryReceipt, error) {
	return r.SendByRoute(ctx, RouteKey{Platform: platform, AccountID: accountID, Scope: scope}, msg)
}

// SetInboundHandler 给全部已注册驱动注入同一个入站回调。
//
// 对齐参考实现 drivers/base.py 的 set_inbound_handler：
// 由 Broker 统一注入，驱动自己不持有上层逻辑。
func (r *Registry) SetInboundHandler(handler InboundHandler) {
	r.mu.RLock()
	drivers := make([]Driver, 0, len(r.order))
	for _, id := range r.order {
		if reg := r.drivers[id]; reg != nil {
			drivers = append(drivers, reg.Driver)
		}
	}
	r.mu.RUnlock()

	// 锁外调用：驱动的 OnInbound 可能触碰自己的锁，
	// 持着 Registry 的锁调外部代码是死锁风险。
	for _, d := range drivers {
		d.OnInbound(handler)
	}
}

// StartAll 启动全部驱动。
//
// 每个驱动在自己的 goroutine 里跑，返回的 channel 在有驱动退出时
// 送出它的错误（正常退出送 nil）。调用方负责处理这些退出。
//
// 对齐参考实现 manager 的做法：一个驱动挂掉不该带走其余驱动，
// 所以这里不等待、不聚合，让调用方决定策略。
func (r *Registry) StartAll(ctx context.Context) <-chan DriverExit {
	out := make(chan DriverExit, r.Len())
	for _, id := range r.IDs() {
		reg, ok := r.Registration(id)
		if !ok {
			continue
		}
		go func(reg *Registration) {
			err := reg.Driver.Start(ctx)
			out <- DriverExit{DriverID: reg.Descriptor.DriverID, Err: err}
		}(reg)
	}
	return out
}

// DriverExit 是一个驱动退出的通知。
type DriverExit struct {
	// DriverID 是退出的驱动。
	DriverID string
	// Err 是退出原因，正常退出为 nil。
	Err error
}

// StopAll 停止全部驱动，按注册的逆序。
//
// 逆序理由与插件卸载一致：后启动的可能依赖先启动的。
// 单个驱动停止失败不阻止其余驱动停止 —— 退出阶段「尽量都关掉」
// 比「遇到第一个错误就停」安全，否则会把占用的端口/连接留在那里。
func (r *Registry) StopAll() *StopReport {
	report := &StopReport{Failed: make(map[string]string)}

	ids := r.IDs()
	for i := len(ids) - 1; i >= 0; i-- {
		id := ids[i]
		reg, ok := r.Registration(id)
		if !ok {
			continue
		}
		if err := reg.Driver.Stop(); err != nil {
			report.Failed[id] = err.Error()
			continue
		}
		report.Stopped = append(report.Stopped, id)
	}
	return report
}

// StopReport 是一次批量停止的结果。
type StopReport struct {
	// Stopped 是停止成功的驱动 ID，按停止（逆注册）顺序。
	Stopped []string
	// Failed 是停止失败的驱动及原因。
	Failed map[string]string
}

// OK 判断是否全部驱动都停止成功。
func (r *StopReport) OK() bool { return len(r.Failed) == 0 }
