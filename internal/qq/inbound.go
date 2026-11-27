package qq

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// 入站事件的分发与去重。
//
// # 为什么要把「收到事件」与「处理事件」拆开（§2.3）
//
// 参考实现 plugin.py:987-996 在读循环里只做解析，真正的处理
// （下载附件、查群名、拼头像）丢给 asyncio.create_task：
//
//	if len(self._dispatch_tasks) >= MAX_PENDING_DISPATCHES:   # 32
//	    self.ctx.logger.warning("QQ 官方消息处理队列已满，丢弃事件: %s", ...)
//	else:
//	    task = asyncio.create_task(self._receive_message(...))
//
// 我们原来在 gateway.go 的读循环里**同步**调事件回调，而回调里含
// 「逐张下载附件（最长 20s × 最多 10 个）+ 引用图下载 + 查群名（3s）+ 拼头像」。
// 一条 10 张图的消息最坏能让整个 WS 读循环停几百秒 ——
// 期间所有事件都堆在 TCP 缓冲区，而心跳是独立 goroutine，
// 所以外部看起来机器人「还活着」。
//
// # 顺序约束
//
// 同一会话的消息顺序不能乱：入站顺序错了会让被动回复锚点判定、
// 引用关系、上下文顺序全部错位，而且不报错。
// 所以按「会话键哈希取模」分片：同一会话永远落进同一个 worker 的队列，
// 队列本身是 FIFO。不同会话之间才能真正并行。
const (
	// inboundWorkers 是分发 worker 数。
	//
	// 取 4：一条消息的处理主要是等网络（下载），4 并发够用；
	// 再大的话并发下载会把上行/下行带宽与 QQ 侧限流一起打满。
	inboundWorkers = 4
	// inboundQueueSize 是每个 worker 的队列上限。
	//
	// 数值对齐参考实现的 MAX_PENDING_DISPATCHES = 32（plugin.py:53 附近）。
	// 队满时按参考实现记 warn 并丢弃 —— 宁可丢新消息，
	// 也不要让队列无限增长把内存吃干（那时消息早就过期了，处理它没有意义）。
	inboundQueueSize = 32

	// inboundDedupeTTL 是入站去重窗口。
	//
	// 数值对齐参考实现 dedupe.py:40 的 ttl_seconds=300。
	inboundDedupeTTL = 300 * time.Second
	// inboundDedupeMax 是去重表上限。
	//
	// 数值对齐参考实现 dedupe.py:40 的 max_entries=10000。
	inboundDedupeMax = 10000
)

// eventSessionKey 从原始事件里挤出「这条消息属于哪个会话」。
//
// 为什么不先 Decode 再算键：Decode 在 worker 里做（那是它的归属），
// 而分片必须在**入队之前**完成。所以这里只解出两个最关键的小字段，
// 解不出来就退化成空键（全部落到同一个 worker，顺序仍然正确，
// 只是失去并行度 —— 安全方向的降级）。
func eventSessionKey(ev GatewayEvent) string {
	var probe struct {
		GroupOpenID string `json:"group_openid"`
		Author      struct {
			MemberOpenID string `json:"member_openid"`
			UserOpenID   string `json:"user_openid"`
			ID           string `json:"id"`
		} `json:"author"`
	}
	if err := json.Unmarshal(ev.Data, &probe); err != nil {
		return ""
	}
	user := firstNonEmptyStr(probe.Author.MemberOpenID, probe.Author.UserOpenID, probe.Author.ID)
	if probe.GroupOpenID != "" {
		return "group:" + probe.GroupOpenID
	}
	if user != "" {
		return "private:" + user
	}
	return ""
}

// shardOf 把会话键映射到 worker 下标。
//
// 用 fnv 而不是取字节和：会话 ID 前缀相同（都是 group: 或 private:），
// 简单求和会把大量会话挤进同一个桶。
func shardOf(key string) int {
	if key == "" {
		return 0
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum32() % inboundWorkers)
}

// inboundDispatcher 是有界入站事件分发器。
//
// 生命周期：Adapter.Run 里 Start，Adapter.Stop 里 Stop。
// 未 Start 时 handleEvent 同步执行 —— 单测直接调 handleEvent 不需要
// 起一整套 goroutine，而生产路径一定先 Run。
type inboundDispatcher struct {
	handler func(GatewayEvent)
	log     inboundLogger
	queues  []chan GatewayEvent

	mu      sync.Mutex
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	started bool

	// dropped 记录因队满丢弃的事件数，便于排查「消息偶尔完全没反应」。
	dropped atomic.Int64
}

// inboundLogger 是分发器需要的最小日志能力。
type inboundLogger interface {
	Warn(msg string, kv ...any)
}

func newInboundDispatcher(handler func(GatewayEvent), log inboundLogger) *inboundDispatcher {
	queues := make([]chan GatewayEvent, inboundWorkers)
	for i := range queues {
		queues[i] = make(chan GatewayEvent, inboundQueueSize)
	}
	return &inboundDispatcher{handler: handler, log: log, queues: queues}
}

// Start 启动 worker。重复调用无副作用。
func (d *inboundDispatcher) Start(ctx context.Context) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.started {
		return
	}
	dctx, cancel := context.WithCancel(ctx)
	d.cancel = cancel
	d.started = true

	for i := range d.queues {
		q := d.queues[i]
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			for {
				select {
				case <-dctx.Done():
					return
				case ev := <-q:
					d.runOne(ev)
				}
			}
		}()
	}
}

// runOne 执行一条事件，并把 panic 收在 worker 里。
//
// 为什么要 recover：改造前处理逻辑跑在网关读循环里，panic 会直接崩进程
// （至少还能看到堆栈）。搬进 worker goroutine 后，一个 panic 会让**整个进程**
// 因为未捕获的 goroutine panic 退出，而日志上看只剩「某条消息处理到一半进程没了」。
//
// 参考实现对应 asyncio 的 task 回调（plugin.py:1009-1012 的 _on_dispatch_done）：
//
//	if not task.cancelled() and (error := task.exception()) is not None:
//	    self.ctx.logger.error("QQ 官方消息路由失败", ...)
//
// 即「单条消息处理失败只记日志，不影响其它消息」。
func (d *inboundDispatcher) runOne(ev GatewayEvent) {
	defer func() {
		if r := recover(); r != nil {
			d.log.Warn("QQ 官方消息处理失败（已隔离，不影响后续消息）",
				"type", ev.Type, "seq", ev.Sequence, "panic", r)
		}
	}()
	d.handler(ev)
}

// Stop 停止 worker 并等它们退出。
//
// 取消 ctx 就够了：worker 在 select 里看到 Done 立刻返回，
// 不需要关 channel（关 channel 时还在跑的那条消息会写回一个已关闭的队列，
// 那是 panic 的经典来源）。
func (d *inboundDispatcher) Stop() {
	d.mu.Lock()
	cancel := d.cancel
	started := d.started
	d.cancel = nil
	d.started = false
	d.mu.Unlock()

	if started && cancel != nil {
		cancel()
	}
	d.wg.Wait()
}

// Submit 尝试入队；队满返回 false 并计数。
//
// 非阻塞：这是 gateway 读循环直接调的地方，任何阻塞都会把
// 「不阻塞读循环」这个改造白做。
func (d *inboundDispatcher) Submit(ev GatewayEvent) bool {
	d.mu.Lock()
	started := d.started
	d.mu.Unlock()
	if !started {
		// 未启动（单测路径）：同步执行，语义与改造前一致。
		d.handler(ev)
		return true
	}

	q := d.queues[shardOf(eventSessionKey(ev))]
	select {
	case q <- ev:
		return true
	default:
		n := d.dropped.Add(1)
		d.log.Warn("QQ 官方消息处理队列已满，丢弃事件",
			"type", ev.Type, "seq", ev.Sequence, "dropped_total", n)
		return false
	}
}

// inboundDeduper 是基于 TTL 的入站去重器。
//
// 参考实现 plugin.py:1129 把 message_id 作为 dedupe_key 交给宿主的
// dedupe.py（dict + heapq，TTL 300s、上限 10000），语义是
// 「同一条外部消息在 TTL 内只进 Core 一次」。
//
// # 我们为什么把它放在 internal/qq
//
// docs/align/01-qq-adapter.md 原本建议放在宿主层（qqdriver / app），
// 理由是「换驱动时行为一致」。但这个仓库只有 QQ 一个驱动，
// 且本次改动的作用域限定在 internal/qq —— 放在这里同样能生效，
// 将来真要抽到宿主层时，把 dedupeKey 的算法一起搬走即可。
//
// 与 store.MessageRepo.Save 的 ON CONFLICT(id) DO NOTHING 不重叠：
// 那只保证「库里不重复」，而 router.Hub.Dispatch 照样会再投一次
// （再触发一轮 Planner/回复）。去重必须发生在投递之前。
type inboundDeduper struct {
	mu   sync.Mutex
	seen map[string]time.Time
	ttl  time.Duration
	max  int
}

func newInboundDeduper(ttl time.Duration, max int) *inboundDeduper {
	if ttl <= 0 {
		ttl = inboundDedupeTTL
	}
	if max <= 0 {
		max = inboundDedupeMax
	}
	return &inboundDeduper{seen: make(map[string]time.Time), ttl: ttl, max: max}
}

// markSeen 标记一条去重键；返回 true 表示「首次出现，应当处理」。
//
// 惰性清理：每次调用先按当前时刻扫掉过期项。map 遍历是 O(n)，
// 但 n 上限 10000 且只在入站时跑一次，比维护一个堆简单得多
// （参考实现用 heapq 是为了高吞吐 Python 场景，Go 这边没必要）。
func (d *inboundDeduper) markSeen(key string, now time.Time) bool {
	if key == "" {
		// 无法去重的消息一律放行：宁可重复处理一条，也不要丢掉真实消息。
		return true
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	for k, expiresAt := range d.seen {
		if !now.Before(expiresAt) {
			delete(d.seen, k)
		}
	}

	if expiresAt, ok := d.seen[key]; ok && now.Before(expiresAt) {
		return false
	}

	// 清完过期项仍到上限，就整体清空。
	//
	// 对齐 group.go 的金群名缓存同款取舍：精确淘汰最久未用的条目要维护
	// LRU，而「到上限整体清空」在 300 秒窗口下最多让几条重复消息漏进来 ——
	// 代价远小于维护一个 LRU（参考实现是淘汰「最早过期的有效键」）。
	if len(d.seen) >= d.max {
		clear(d.seen)
	}

	d.seen[key] = now.Add(d.ttl)
	return true
}

// inboundDedupeKey 计算一条入站消息的去重键。
//
// 语义等价于 adapter.InboundMessage.DedupeID()：
// 优先平台消息 ID，拿不到时退化成「会话 + 用户 + 接收时刻纳秒」。
// 那两处类型不在本次写作用域内（internal/adapter），所以按同样语义
// 在这里独立算一份 —— 两处必须保持等价，改一处要同步另一处。
func inboundDedupeKey(msg *domain.Message, scene, target string) string {
	if msg == nil {
		return ""
	}
	if id := msg.MessageID; id != "" {
		return "qq:msg:" + id
	}
	// msg.SessionID 由 router.Hub 在投递时才算出来，这一层通常是空的，
	// 所以用 scene + target 当会话标识（两者合起来就是会话键）。
	return fmt.Sprintf("qq:dup:%s|%s|%s|%d",
		scene, target, msg.UserID, msg.ReceivedAt.UnixNano())
}
