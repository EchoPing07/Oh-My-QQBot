package qq

// 入站分发与去重的回归（docs/align/01-qq-adapter.md §2.1 / §2.3）。
//
// 这两条以前都是缺口：
//   - 去重：adapter.InboundMessage.DedupeID() 有实现有测试但**零调用方**，
//     实际防线只有 store 的 ON CONFLICT(id) DO NOTHING ——
//     它只保证库里不重复，hub.Dispatch 照样再投一次、再回一条。
//   - 串行阻塞：读循环里同步调事件回调，而回调里含「逐张下载附件
//     + 查群名 + 拼头像」，一条 10 张图的消息最坏能把读循环按住几百秒。

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// TestInboundDeduperMarksFirstSeenOnly 是去重器的核心回归：
// 同一个键在 TTL 内只放行一次。
func TestInboundDeduperMarksFirstSeenOnly(t *testing.T) {
	d := newInboundDeduper(300*time.Second, 10000)
	now := time.Now()

	if !d.markSeen("msg-1", now) {
		t.Fatal("首次出现应放行")
	}
	if d.markSeen("msg-1", now.Add(time.Second)) {
		t.Error("TTL 内重复出现应被拦下")
	}
	// 不同的键互不影响。
	if !d.markSeen("msg-2", now) {
		t.Error("另一个键应放行")
	}
	// TTL 过期后重新放行：这正是「重连补发过了很久又回来」的场景，
	// 那时已经该当成新消息处理了。
	if !d.markSeen("msg-1", now.Add(301*time.Second)) {
		t.Error("TTL 过期后应重新放行")
	}
}

// TestInboundDeduperEmptyKeyAlwaysPasses 守「无法去重的消息一律放行」。
//
// 宁可重复处理一条，也不要因为算不出键就把真实消息丢掉。
func TestInboundDeduperEmptyKeyAlwaysPasses(t *testing.T) {
	d := newInboundDeduper(300*time.Second, 10)
	now := time.Now()
	for i := 0; i < 5; i++ {
		if !d.markSeen("", now) {
			t.Fatalf("第 %d 次：空键应一律放行", i+1)
		}
	}
}

// TestInboundDeduperRespectsMaxEntries 守容量上限。
//
// 不设上限的话，一个长期运行的进程会把每个消息 ID 都攒在内存里。
// 到上限后整体清空（与 group.go 的群名缓存同一取舍）：
// 代价是几十秒窗口内可能有几条重复进来，远小于维护 LRU 的复杂度。
func TestInboundDeduperRespectsMaxEntries(t *testing.T) {
	const max = 10
	d := newInboundDeduper(time.Minute, max)
	now := time.Now()

	for i := 0; i < max; i++ {
		d.markSeen(fmt.Sprintf("k-%d", i), now)
	}
	if got := len(d.seen); got > max {
		t.Fatalf("去重表大小 = %d，超过上限 %d", got, max)
	}

	// 再塞一个会触发整体清空，之后旧键都应重新放行（不 panic 是重点）。
	d.markSeen("k-overflow", now)
	if got := len(d.seen); got > max {
		t.Fatalf("清空后大小 = %d，仍超过上限 %d", got, max)
	}
}

// TestInboundDeduperPurgesExpiredLazily 守惰性清理真的删掉了过期项。
//
// 只判「过期就放行」而不删的话，map 会一直涨到上限然后整体清空 ——
// 那等于每 10000 条消息就把去重能力清零一次。
func TestInboundDeduperPurgesExpiredLazily(t *testing.T) {
	d := newInboundDeduper(10*time.Second, 10000)
	base := time.Now()

	d.markSeen("old", base)
	// 时间推进到全部过期之后，再塞一个新键触发清理。
	d.markSeen("new", base.Add(20*time.Second))

	d.mu.Lock()
	_, oldStillThere := d.seen["old"]
	size := len(d.seen)
	d.mu.Unlock()

	if oldStillThere {
		t.Error("过期项应被清理掉")
	}
	if size != 1 {
		t.Errorf("清理后大小 = %d，期望 1", size)
	}
}

// TestInboundDedupeKeyPrefersMessageID 守键的优先级与 adapter.DedupeID 等价。
//
// adapter 侧的语义是「显式 DedupeKey > ExternalMessageID」，都没有时算不出键。
// 我们这边 QQ 侧对应的是「MessageID > 会话+用户+接收时刻」。
func TestInboundDedupeKeyPrefersMessageID(t *testing.T) {
	msg := &domain.Message{
		MessageID:  "ROBOT1.0_abc",
		UserID:     "u1",
		ReceivedAt: time.Unix(1700000000, 123),
	}
	key := inboundDedupeKey(msg, "group", "g1")
	if key != "qq:msg:ROBOT1.0_abc" {
		t.Errorf("key = %q，期望以消息 ID 为准", key)
	}

	// 同一会话、同一用户、同一时刻的两条无 ID 消息键相同（等价于「视为同一条」）。
	noID := &domain.Message{UserID: "u1", ReceivedAt: time.Unix(1700000000, 123)}
	if k1, k2 := inboundDedupeKey(noID, "group", "g1"), inboundDedupeKey(noID, "group", "g1"); k1 != k2 {
		t.Errorf("无 ID 时同会话同用户同时刻的键应相同：%q vs %q", k1, k2)
	}
	// 不同会话必须不同键，否则一个群里的一条消息会误伤另一个群。
	if inboundDedupeKey(noID, "group", "g1") == inboundDedupeKey(noID, "group", "g2") {
		t.Error("不同会话的无 ID 消息不该算出同一个键")
	}
	if inboundDedupeKey(nil, "group", "g1") != "" {
		t.Error("nil 消息应返回空键")
	}
}

// TestHandleEventSkipsDuplicateInbound 是 §2.1 接上线的端到端回归。
//
// 同一个事件投两次，onMessage 只能被调一次。
//
// 这条防的是「去重器写了但没接线」—— 与 DedupeID() 之前的状态同类：
// 实现完整、有单测、零调用方。
func TestHandleEventSkipsDuplicateInbound(t *testing.T) {
	adapter, calls := newAdapterForInboundTest(t)

	payload := json.RawMessage(`{
		"id": "dup-1",
		"content": "在吗",
		"group_openid": "G1",
		"author": {"member_openid": "U1", "username": "小明"}
	}`)

	adapter.handleEvent(GatewayEvent{Type: GroupAtMessageEvent, Data: payload})
	adapter.handleEvent(GatewayEvent{Type: GroupAtMessageEvent, Data: payload})

	// 第二次是重复：必须被拦下，不能又触发一轮 Planner/回复，
	// 也不能再占一份被动回复额度。
	if got := calls.Load(); got != 1 {
		t.Errorf("onMessage 被调用 %d 次，期望 1（重复消息必须被去重）", got)
	}

	// 换个消息 ID 就该放行，证明拦的是「同一条」而不是「全都拦」。
	fresh := json.RawMessage(`{
		"id": "dup-2",
		"content": "在吗",
		"group_openid": "G1",
		"author": {"member_openid": "U1", "username": "小明"}
	}`)
	adapter.handleEvent(GatewayEvent{Type: GroupAtMessageEvent, Data: fresh})
	if got := calls.Load(); got != 2 {
		t.Errorf("新消息应放行，onMessage 累计 %d 次", got)
	}
}

// TestHandleEventRecordsInboundBeforeOnMessage 守顺序约束：
// RecordInbound 必须先于 onMessage。
//
// 反过来的后果是被动额度判定看到「还没登记的锚点」，
// 于是本该走被动回复的消息降级成主动消息 —— 不报错，
// 只是「明明在窗口内却消耗了主动额度」。
func TestHandleEventRecordsInboundBeforeOnMessage(t *testing.T) {
	adapter, _ := newAdapterForInboundTest(t)

	var senderCalledBeforeMessage bool
	adapter.OnMessage(func(msg *domain.Message, scene, target, _ string) {
		// 走到 onMessage 时，这条入站消息的被动窗口必须已经登记好。
		if _, _, ok := adapter.sender.passive.Claim(scene, target, msg.MessageID); ok {
			senderCalledBeforeMessage = true
		}
	})

	payload := json.RawMessage(`{
		"id": "order-1",
		"content": "在吗",
		"group_openid": "G1",
		"author": {"member_openid": "U1", "username": "小明"}
	}`)
	adapter.handleEvent(GatewayEvent{Type: GroupAtMessageEvent, Data: payload})

	if !senderCalledBeforeMessage {
		t.Error("onMessage 之前必须已经 RecordInbound（否则被动额度会莫名降级成主动）")
	}
}

// TestDispatcherDoesNotBlockSubmit 是 §2.3 的核心回归：
// 处理慢的时候 Submit 必须立刻返回。
//
// 改造前的行为是同步调用，一条 10 张图的消息（每张最长 20 秒下载）
// 能让读循环停几百秒 —— 期间事件全堆在 TCP 缓冲区，
// 而心跳是独立 goroutine，所以外部看起来机器人「还活着」。
func TestDispatcherDoesNotBlockSubmit(t *testing.T) {
	release := make(chan struct{})
	var entered atomic.Int64

	slow := func(GatewayEvent) {
		entered.Add(1)
		<-release
	}

	d := newInboundDispatcher(slow, nopLogger{})
	d.Start(t.Context())
	defer func() {
		close(release)
		d.Stop()
	}()

	// 等 worker 真的进去了，再开始计时。
	start := time.Now()
	d.Submit(GatewayEvent{Type: GroupAtMessageEvent, Data: json.RawMessage(`{"group_openid":"G1"}`)})
	for entered.Load() == 0 {
		if time.Since(start) > 2*time.Second {
			t.Fatal("worker 没有被调度")
		}
		time.Sleep(time.Millisecond)
	}

	// 处理方正在阻塞，Submit 仍必须立刻返回。
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.Submit(GatewayEvent{Type: GroupAtMessageEvent, Data: json.RawMessage(`{"group_openid":"G2"}`)})
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Submit 被处理逻辑阻塞了 —— 读循环又变成串行了")
	}
}

// TestDispatcherKeepsSessionOrder 守 §2.3 的关键约束：
// 同一会话的消息顺序不能乱。
//
// 顺序错了的后果不出现在这一层，而是下游：被动锚点判定、
// 引用关系、上下文顺序全部错位，而且**不报错**。
func TestDispatcherKeepsSessionOrder(t *testing.T) {
	const perSession = 40
	const sessions = 4

	var mu sync.Mutex
	got := make(map[string][]int, sessions)

	d := newInboundDispatcher(func(ev GatewayEvent) {
		var probe struct {
			GroupOpenID string `json:"group_openid"`
			Seq         int    `json:"seq"`
		}
		if err := json.Unmarshal(ev.Data, &probe); err != nil {
			return
		}
		mu.Lock()
		got[probe.GroupOpenID] = append(got[probe.GroupOpenID], probe.Seq)
		mu.Unlock()
	}, nopLogger{})

	d.Start(t.Context())
	defer d.Stop()

	// 按会话交替投递：如果分片算错，交错就会打乱同一会话的顺序。
	//
	// 队满是允许丢弃的（那是另一条测试的内容），所以这里重试到被接收为止 ——
	// 本测试只关心「被接收的那些，顺序对不对」。
	for i := 0; i < perSession; i++ {
		for s := 0; s < sessions; s++ {
			payload := fmt.Sprintf(`{"group_openid":"G%d","seq":%d}`, s, i)
			ev := GatewayEvent{Type: GroupAtMessageEvent, Data: json.RawMessage(payload)}
			deadline := time.Now().Add(2 * time.Second)
			for !d.Submit(ev) {
				if time.Now().After(deadline) {
					t.Fatalf("会话 G%d 的第 %d 条一直投不进去", s, i)
				}
				time.Sleep(time.Millisecond)
			}
		}
	}

	// 等全部处理完。
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		total := 0
		for _, v := range got {
			total += len(v)
		}
		mu.Unlock()
		if total == perSession*sessions {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("只处理了 %d/%d 条", total, perSession*sessions)
		}
		time.Sleep(5 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	for session, seqs := range got {
		for i, seq := range seqs {
			if seq != i {
				t.Fatalf("会话 %s 的第 %d 条拿到 seq=%d —— 同会话顺序被打乱了",
					session, i, seq)
			}
		}
	}
}

// TestDispatcherDropsWhenQueueFull 守背压：队满时丢弃并计数，不阻塞。
//
// 参考实现 plugin.py:988-996 在 MAX_PENDING_DISPATCHES = 32 时记 warn 丢掉，
// **不会**阻塞读循环。我们与之对齐。
func TestDispatcherDropsWhenQueueFull(t *testing.T) {
	release := make(chan struct{})
	var entered atomic.Int64

	blocking := func(ev GatewayEvent) {
		entered.Add(1)
		<-release
	}

	d := newInboundDispatcher(blocking, nopLogger{})
	d.Start(t.Context())
	defer func() {
		close(release)
		d.Stop()
	}()

	// 全部投同一个会话，保证落进同一个 worker 的队列。
	payload := json.RawMessage(`{"group_openid":"G1","seq":0}`)

	accepted, rejected := 0, 0
	// 队列 32 + 1 个被 worker 取走的 + 余量。
	for i := 0; i < inboundQueueSize+8; i++ {
		if d.Submit(GatewayEvent{Type: GroupAtMessageEvent, Data: payload}) {
			accepted++
		} else {
			rejected++
		}
	}

	if rejected == 0 {
		t.Fatalf("队列已满却没有丢弃任何事件（accepted=%d）—— 背压失效，内存会无限增长", accepted)
	}
	if d.dropped.Load() != int64(rejected) {
		t.Errorf("dropped 计数 = %d，与实际被拒次数 %d 不符", d.dropped.Load(), rejected)
	}
	// 队满不能把读循环卡住：整个循环能在瞬间跑完就说明这一点。
	//
	// worker 是独立 goroutine，`entered` 的递增可能在 Submit 循环结束后
	// 才被调度到 —— 直接读会偶发 0（这条断言曾经因此 flaky）。
	// 用一个短的轮询等它，而不是靠「碰巧已经跑起来了」。
	deadline := time.Now().Add(2 * time.Second)
	for entered.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if entered.Load() == 0 {
		t.Error("worker 应该已经开始处理第一条")
	}
}

// TestDispatcherIsolatesPanic 守「单条消息 panic 不影响后续消息」。
//
// 搬进 worker goroutine 之后，一个未捕获的 panic 会让整个进程退出 ——
// 而改造前它跑在读循环里，至少还能看到堆栈。参考实现的做法是
// 捕获 task 异常后只记一条 error 日志（plugin.py:1009-1012）。
func TestDispatcherIsolatesPanic(t *testing.T) {
	var processed atomic.Int64

	d := newInboundDispatcher(func(ev GatewayEvent) {
		var probe struct {
			Boom bool `json:"boom"`
		}
		_ = json.Unmarshal(ev.Data, &probe)
		if probe.Boom {
			panic("模拟处理逻辑崩了")
		}
		processed.Add(1)
	}, nopLogger{})

	d.Start(t.Context())
	defer d.Stop()

	// 同一条会话里：先一条会 panic 的，再一条正常的。
	// 分片保证它们落进同一个 worker，所以第二条能跑通就证明 panic 被隔离开了。
	d.Submit(GatewayEvent{Type: GroupAtMessageEvent, Data: json.RawMessage(`{"group_openid":"G1","boom":true}`)})

	deadline := time.Now().Add(3 * time.Second)
	for processed.Load() == 0 {
		d.Submit(GatewayEvent{Type: GroupAtMessageEvent, Data: json.RawMessage(`{"group_openid":"G1"}`)})
		if time.Now().After(deadline) {
			t.Fatal("panic 之后 worker 死了，后续事件无法处理")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestDispatcherBeforeStartRunsSync 守「未 Start 时同步执行」。
//
// 单测直接调 Adapter.handleEvent 时不希望起一整套 goroutine；
// 而生产路径一定先 Run（Run 里 Start dispatcher）。
func TestDispatcherBeforeStartRunsSync(t *testing.T) {
	var called int
	d := newInboundDispatcher(func(GatewayEvent) { called++ }, nopLogger{})

	d.Submit(GatewayEvent{Type: GroupAtMessageEvent})
	if called != 1 {
		t.Errorf("未启动时应同步执行，called = %d", called)
	}
}

// TestDispatcherStopIsIdempotent 守 Stop 可重复调（Adapter.Stop 可能被调两次）。
func TestDispatcherStopIsIdempotent(t *testing.T) {
	d := newInboundDispatcher(func(GatewayEvent) {}, nopLogger{})
	d.Start(t.Context())
	d.Stop()
	d.Stop()
}

// TestShardOfIsStableForSameSession 守分片函数对同一会话稳定。
//
// 不稳定的话同一会话的两条消息可能落进不同 worker，顺序就乱了。
func TestShardOfIsStableForSameSession(t *testing.T) {
	key := "group:G12345"
	want := shardOf(key)
	for i := 0; i < 100; i++ {
		if got := shardOf(key); got != want {
			t.Fatalf("第 %d 次算出 shard=%d，期望 %d", i, got, want)
		}
	}
	if want < 0 || want >= inboundWorkers {
		t.Errorf("shard = %d，越界 [0,%d)", want, inboundWorkers)
	}
}

// TestEventSessionKeySplitsGroupAndPrivate 守会话键区分群聊与私聊。
//
// 不区分的话「同一个人的 openid 恰好等于某个 group_openid」时
// 两个会话会被当成一个，顺序与分片都错。
func TestEventSessionKeySplitsGroupAndPrivate(t *testing.T) {
	group := GatewayEvent{Data: json.RawMessage(`{"group_openid":"G1","author":{"member_openid":"U1"}}`)}
	if got := eventSessionKey(group); got != "group:G1" {
		t.Errorf("群聊键 = %q，期望 group:G1", got)
	}

	private := GatewayEvent{Data: json.RawMessage(`{"author":{"user_openid":"U1"}}`)}
	if got := eventSessionKey(private); got != "private:U1" {
		t.Errorf("私聊键 = %q，期望 private:U1", got)
	}

	// 解不出来时退化成空键（全部落进 worker 0，顺序仍然正确，
	// 只是失去并行度 —— 安全方向的降级）。
	if got := eventSessionKey(GatewayEvent{Data: json.RawMessage(`not json`)}); got != "" {
		t.Errorf("无法解析时应返回空键，实际 %q", got)
	}
}

// TestAdapterStopStopsDispatcher 守 Adapter.Stop 会把 worker 收掉。
//
// 不收的话 Stop 之后仍有 goroutine 在跑，进程退出时会出现
// 「日志还在刷入站消息」的诡异现象。
func TestAdapterStopStopsDispatcher(t *testing.T) {
	adapter, _ := newAdapterForInboundTest(t)

	ctx, cancel := context.WithCancel(t.Context())
	adapter.dispatcher.Start(ctx)
	_ = cancel

	adapter.Stop()
	adapter.Stop() // 幂等
}

// newAdapterForInboundTest 造一个网关「已就绪」的适配器，并统计 onMessage 次数。
//
// 不需要真连网关：handleEvent 只依赖 gateway.BotID()。
func newAdapterForInboundTest(t *testing.T) (*Adapter, *atomic.Int64) {
	t.Helper()

	client := NewClient("http://127.0.0.1:1", "app", "secret")
	adapter := NewAdapter(client, 0)

	// 伪造 READY 之后的账号身份。
	adapter.gateway.mu.Lock()
	adapter.gateway.botID = "bot-openid"
	adapter.gateway.botName = "木木"
	adapter.gateway.ready = true
	adapter.gateway.mu.Unlock()

	var calls atomic.Int64
	adapter.OnMessage(func(*domain.Message, string, string, string) {
		calls.Add(1)
	})

	return adapter, &calls
}
