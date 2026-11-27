package adapter

// 入站消息去重器。
//
// 参考实现 platform_io/dedupe.py:40-133 的 MessageDeduplicator：
// TTL 300 秒、上限 10000 条、dict + 小顶堆做懒清理。
// 消费点在 manager.py:489-493 —— 去重失败直接 return False，
// 也就是「这条消息不进 Core」。去重键由 manager.py:646-672 构造：
//   f"{driver_id}:{dedupe_key or external_message_id}"
// 并且**明确不按消息内容猜键**（猜错的后果是丢掉真实消息）。
//
// 我们为什么需要：InboundMessage.DedupeID()（adapter.go:288-297）
// 早就定义好了，但全仓零读取方。双路径、适配器重试、网关重连导致的
// 重复投递会走完整的处理链 —— 重复回复、重复入库、重复学习。
//
// 实现上用 map + 惰性清理而不是严格的小顶堆：
// 单次清理的代价是 O(n)，而 n 有 10000 上限、清理又是「插入时顺带做」，
// 摊还下来足够；堆版本要多维护一份 (过期时间, 键) 的索引，
// 在这里属于「为以后可能要」买单（AGENTS 第 4 条）。

import (
	"sync"
	"time"
)

// 去重器默认参数。与参考 dedupe.py:40-44 完全一致。
const (
	// DefaultDedupeTTL 是一条消息的去重保留时长。
	DefaultDedupeTTL = 300 * time.Second
	// DefaultDedupeMaxEntries 是缓存上限，超出后淘汰最早过期的一条。
	DefaultDedupeMaxEntries = 10000
)

// Deduper 是按 TTL 去重的内存缓存。
//
// 零值不可用，用 NewDeduper 构造。并发安全。
type Deduper struct {
	mu      sync.Mutex
	ttl     time.Duration
	maxSize int
	// seen 是「去重键 → 过期时间」。
	seen map[string]time.Time
	// now 是可注入的时钟，测试里用来跳过 TTL 等待。
	now func() time.Time
}

// NewDeduper 创建去重器。ttl 或 maxEntries 非正数时用默认值
// （参考对非正数是抛 ValueError，我们在装配期没有错误返回路径，
// 退化成默认值而不是 panic —— 去重器配错不该让机器人起不来）。
func NewDeduper(ttl time.Duration, maxEntries int) *Deduper {
	if ttl <= 0 {
		ttl = DefaultDedupeTTL
	}
	if maxEntries <= 0 {
		maxEntries = DefaultDedupeMaxEntries
	}
	return &Deduper{
		ttl:     ttl,
		maxSize: maxEntries,
		seen:    make(map[string]time.Time),
		now:     time.Now,
	}
}

// Accept 判断一条消息是否应当被接受（首次出现）。
//
// 语义对照参考 mark_seen：返回 true = 首次出现、继续处理；
// 返回 false = TTL 内重复、丢弃。
//
// 键为空的处理与参考一致：参考在 _build_inbound_dedupe_key 里
// 返回 None 时**跳过去重**（照常处理）。我们这里同样返回 true ——
// 「无法去重」不能等价于「丢掉」。InboundMessage.DedupeID() 为空
// 就是这种情况（既无 DedupeKey 也无 ExternalMessageID）。
func (d *Deduper) Accept(msg InboundMessage) bool {
	id := msg.DedupeID()
	if id == "" {
		return true
	}
	return d.MarkSeen(dedupeKeyFor(msg))
}

// dedupeKeyFor 构造去重键。
//
// 对齐参考 manager.py:672 的 f"{driver_id}:{normalized_dedupe_key}"。
// 带 driver_id 是必要的：同一个平台、同一条消息 ID 可能被两个驱动
// 各报一次（例如 OneBot 与官方适配器同时在线），
// 只按消息 ID 去重会让第二个驱动永远收不到消息。
func dedupeKeyFor(msg InboundMessage) string {
	return msg.DriverID + ":" + msg.DedupeID()
}

// MarkSeen 标记一个去重键出现过，返回是否首次。
//
// 与参考 mark_seen 同序：先懒清理过期项，再判重，最后按需淘汰。
func (d *Deduper) MarkSeen(key string) bool {
	if key == "" {
		return true
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	now := d.now()
	d.purgeExpired(now)

	if expiresAt, ok := d.seen[key]; ok && expiresAt.After(now) {
		return false
	}
	if len(d.seen) >= d.maxSize {
		d.evictEarliest(now)
	}
	d.seen[key] = now.Add(d.ttl)
	return true
}

// Len 返回当前缓存的有效键数（会先清理过期项）。
func (d *Deduper) Len() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.purgeExpired(d.now())
	return len(d.seen)
}

// Reset 清空缓存。参考 dedupe.py:112-117 的 clear。
func (d *Deduper) Reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seen = make(map[string]time.Time)
}

// purgeExpired 清理过期键。
//
// 必须真的删除而不是只判「未过期才复用」：不删的话 map 会一直涨，
// 而 max_entries 只挡住新增，挡不住「一万个早已过期但还在占位」的键。
func (d *Deduper) purgeExpired(now time.Time) {
	for key, expiresAt := range d.seen {
		if !expiresAt.After(now) {
			delete(d.seen, key)
		}
	}
}

// evictEarliest 淘汰最早过期的一条。
//
// 参考 dedupe.py:126-133 的 _evict_earliest_live 从堆顶弹，
// 也就是「最先过期的」那条。这里做全表找最小，同样是 O(n)；
// 上限一万条时一轮扫描是微秒级。
func (d *Deduper) evictEarliest(now time.Time) {
	var (
		oldestKey  string
		oldestTime time.Time
	)
	for key, expiresAt := range d.seen {
		if oldestKey == "" || expiresAt.Before(oldestTime) {
			oldestKey = key
			oldestTime = expiresAt
		}
	}
	if oldestKey != "" {
		delete(d.seen, oldestKey)
	}
}

// setClock 替换时钟，仅测试使用。
func (d *Deduper) setClock(now func() time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.now = now
}

// 把去重器挂到注册表上。
//
// 为什么挂在 Registry 而不是让每个驱动自己持有一个：
// 去重的目的是「同一条外部消息只处理一次」，而重复往往发生在
// 两个驱动之间（双路径并存）或重连之后。挂在注册表上能覆盖跨驱动场景，
// 且宿主只需要在 SetInboundHandler 之外再调一次 SetDeduper。
//
// 它同时满足报告 §2.12 要求的「Registry 级别的便捷入口」——
// Accept 在这里暴露给宿主与驱动。

// SetDeduper 给注册表挂一个去重器。传 nil 表示不去重（默认）。
func (r *Registry) SetDeduper(d *Deduper) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deduper = d
}

// Deduper 返回注册表上的去重器，没有时返回 nil。
func (r *Registry) Deduper() *Deduper {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.deduper
}

// Accept 用注册表上的去重器判断这条入站消息是否应当继续处理。
//
// 没有挂去重器时恒为 true（不去重 ≠ 全丢）。
// 驱动侧接入方式：造好 InboundMessage 之后、调 handler 之前
// `if !deduper.Accept(msg) { return }`。
func (r *Registry) Accept(msg InboundMessage) bool {
	d := r.Deduper()
	if d == nil {
		return true
	}
	return d.Accept(msg)
}
