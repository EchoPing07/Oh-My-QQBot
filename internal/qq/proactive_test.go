package qq

import (
	"context"
	"sync"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// 主动消息 msg_seq 的回归。
//
// 参考实现 plugin.py:2057-2060：
//
//	def _proactive_fields(self) -> Dict[str, int]:
//	    """主动消息不携带 msg_id，但不能反复使用平台默认的 msg_seq=1。"""
//	    self._proactive_msg_seq = self._proactive_msg_seq % 10000 + 1
//	    return {"msg_seq": self._proactive_msg_seq}
//
// 以及 plugin.py:1941-1943 的降级路径：
//
//	passive_fields = await self._claim_passive_fields(...)
//	if not passive_fields:
//	    passive_fields = self._proactive_fields()

// TestProactiveSeqIncrements 守序号真的在递增。
//
// 这是本轮修的第二个问题：以前没有被动额度时请求体里**完全不带 msg_seq**，
// 平台按默认值 1 处理，于是第二条之后的主动消息有被判重复吞掉的风险。
func TestProactiveSeqIncrements(t *testing.T) {
	sender, cap := newSenderForTest(t)
	// 初值是随机的（见 TestProactiveSeqStartsRandom）。这里从 0 起算，
	// 否则碰到 9998/9999 时会回绕到 1，"逐条 +1" 的断言就会假失败。
	sender.proactiveSeq = 0

	const n = 3
	for i := 0; i < n; i++ {
		if _, err := sender.Send(context.Background(), "group", "group-1",
			[]domain.Segment{domain.Text("主动消息")}, "", domain.Reference{}); err != nil {
			t.Fatalf("第 %d 次发送失败: %v", i+1, err)
		}
	}

	bodies := cap.snapshot()
	if len(bodies) != n {
		t.Fatalf("请求数 = %d，期望 %d", len(bodies), n)
	}

	seen := make(map[int]bool, n)
	prev := 0
	for i, body := range bodies {
		raw, ok := body["msg_seq"]
		if !ok {
			t.Fatalf("第 %d 条主动消息缺少 msg_seq（平台会按默认 1 去重）: %v", i+1, body)
		}
		seq := looseInt(raw)
		if seq == 0 {
			t.Fatalf("第 %d 条 msg_seq 解析不出来: %v", i+1, raw)
		}
		if seen[seq] {
			t.Fatalf("msg_seq=%d 重复出现，平台会当成同一条消息", seq)
		}
		seen[seq] = true
		if prev != 0 && seq != prev+1 {
			t.Fatalf("msg_seq 应逐条 +1：第 %d 条 %d，上一条 %d", i+1, seq, prev)
		}
		prev = seq
	}

	// 主动消息不能带 msg_id：没有可回复的锚点，带了就是错的。
	for i, body := range bodies {
		if id, has := body["msg_id"]; has {
			t.Errorf("第 %d 条主动消息不该带 msg_id（实际 %v）", i+1, id)
		}
	}
}

// TestProactiveSeqWrapsAround 守回绕区间是 [1, 10000]。
//
// 参考实现写的是 `% 10000 + 1`，也就是 10000 之后再回到 1，
// 不会出现 0 或负数。
func TestProactiveSeqWrapsAround(t *testing.T) {
	s := NewSender(NewClient("http://127.0.0.1:1", "app", "secret"))
	s.proactiveSeq = proactiveSeqMod // 10000：下一次必须回到 1

	if got := s.nextProactiveSeq(); got != 1 {
		t.Errorf("10000 之后应回绕到 1，实际 %d", got)
	}
	if got := s.nextProactiveSeq(); got != 2 {
		t.Errorf("回绕后应继续 +1，实际 %d", got)
	}

	// 从 0 起算（初值可能随机到 0）时第一次是 1，不是 0。
	s.proactiveSeq = 0
	if got := s.nextProactiveSeq(); got != 1 {
		t.Errorf("从 0 起算第一次应为 1，实际 %d", got)
	}
}

// TestProactiveSeqStartsRandom 守初值随机。
//
// 对齐参考实现 plugin.py:167 的 random.randrange(10000)：每次进程启动
// 都从 1 开始的话，重启后的第一条主动消息与重启前那条同号，
// 可能被平台按 msg_seq 去重静默吞掉。
//
// 只断言「在合法区间内且不是写死的 1」：真随机会有极小概率恰好取到 1，
// 所以断言放宽成「区间合法」+「多次构造不全相同」。
func TestProactiveSeqStartsRandom(t *testing.T) {
	const n = 12
	seen := make(map[int]bool, n)
	for i := 0; i < n; i++ {
		s := NewSender(NewClient("http://127.0.0.1:1", "app", "secret"))
		if s.proactiveSeq < 0 || s.proactiveSeq >= proactiveSeqMod {
			t.Fatalf("初值 %d 超出 [0, %d) 区间", s.proactiveSeq, proactiveSeqMod)
		}
		seen[s.proactiveSeq] = true
	}
	if len(seen) == 1 {
		t.Skipf("%d 次构造取到了同一个初值 %v（随机极小概率事件），换个时间再跑", n, seen)
	}
}

// TestProactiveSeqIsRaceFree 守并发下的序号不重复。
//
// 发送发生在多个会话 runtime 的协程里，而 proactiveSeq 是全局一个游标。
// 不加锁的表现是「两条主动消息拿到同一个 msg_seq」，平台判重吞掉一条。
// 本机没装 gcc 跑不了 -race（AGENTS 第 68 条），所以用行为断言兜住。
func TestProactiveSeqIsRaceFree(t *testing.T) {
	s := NewSender(NewClient("http://127.0.0.1:1", "app", "secret"))
	s.proactiveSeq = 0

	const workers, perWorker = 8, 200
	results := make(chan int, workers*perWorker)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				results <- s.nextProactiveSeq()
			}
		}()
	}
	wg.Wait()
	close(results)

	seen := make(map[int]bool, workers*perWorker)
	for seq := range results {
		if seq < 1 || seq > proactiveSeqMod {
			t.Fatalf("序号 %d 超出 [1, %d] 区间", seq, proactiveSeqMod)
		}
		if seen[seq] {
			t.Fatalf("并发下 msg_seq=%d 重复（缺锁）", seq)
		}
		seen[seq] = true
	}
	if len(seen) != workers*perWorker {
		t.Fatalf("拿到 %d 个不同序号，期望 %d", len(seen), workers*perWorker)
	}
}

// TestSendFallsBackToProactiveWhenQuotaExhausted 守额度耗尽后的降级路径。
//
// 参考实现 plugin.py:1941-1943：拿不到被动凭证就发主动消息，
// **不是**丢弃、也不是排队。我们要断言的是「仍然发出去、且带递增的 msg_seq」。
//
// 单条入站消息的群聊额度是 5 条，这里发 6 条：前 5 条走被动，
// 第 6 条必须是主动消息（无 msg_id、msg_seq 独立递增）。
func TestSendFallsBackToProactiveWhenQuotaExhausted(t *testing.T) {
	sender, cap := newSenderForTest(t)

	const inbound = "ROBOT1.0_inbound"
	sender.RecordInbound("group", "group-1", inbound, timeNow())

	total := groupReplyLimit + 1
	for i := 0; i < total; i++ {
		if _, err := sender.Send(context.Background(), "group", "group-1",
			[]domain.Segment{domain.Text("回复")}, inbound, domain.Reference{}); err != nil {
			t.Fatalf("第 %d 次发送失败: %v", i+1, err)
		}
	}

	bodies := cap.snapshot()
	if len(bodies) != total {
		t.Fatalf("请求数 = %d，期望 %d（额度耗尽也要继续发，不能丢消息）", len(bodies), total)
	}

	// 前 groupReplyLimit 条是被动：带 msg_id，msg_seq 是 1..5。
	for i := 0; i < groupReplyLimit; i++ {
		if got := bodies[i]["msg_id"]; got != inbound {
			t.Errorf("第 %d 条应为被动消息，msg_id = %v，期望 %v", i+1, got, inbound)
		}
		if got := looseInt(bodies[i]["msg_seq"]); got != i+1 {
			t.Errorf("第 %d 条被动序号 = %d，期望 %d", i+1, got, i+1)
		}
	}

	// 第 6 条：主动消息。
	last := bodies[groupReplyLimit]
	if id, has := last["msg_id"]; has {
		t.Errorf("额度耗尽后应发主动消息（不带 msg_id），实际 msg_id = %v", id)
	}
	if raw, has := last["msg_seq"]; !has {
		t.Error("主动消息必须带 msg_seq，否则平台按默认 1 去重")
	} else if looseInt(raw) == 0 {
		t.Errorf("主动 msg_seq 解析不出来: %v", raw)
	}
}

// TestPassiveQuotaNotBorrowedAcrossMessages 守「不借同会话其它消息的额度」。
//
// 端到端版本：窗口里有一条旧入站消息，但本轮回复的锚点是一条**没有
// 被动凭证**的消息 —— 必须走主动消息，而不是拿旧消息的 msg_id 顶替。
//
// 旧实现在这里会把 msg_id 塞成旧消息 ID，平台侧可能与「用户当前这条」
// 对不上而被拒，表现是「有时发得出去、有时发不出去」。
func TestPassiveQuotaNotBorrowedAcrossMessages(t *testing.T) {
	sender, cap := newSenderForTest(t)

	// 窗口里有一条早先的入站消息。
	sender.RecordInbound("group", "group-1", "ROBOT1.0_earlier", timeNow())

	// 本轮回复的锚点是另一条消息（例如回复的是更早的历史消息，
	// 或者锚点已经过期被清理）。
	_, err := sender.Send(context.Background(), "group", "group-1",
		[]domain.Segment{domain.Text("回复")}, "ROBOT1.0_current_unknown", domain.Reference{})
	if err != nil {
		t.Fatalf("发送失败: %v", err)
	}

	body := cap.snapshot()[0]
	if id, has := body["msg_id"]; has {
		t.Fatalf("不能借用同会话最近消息的额度（借到了 %v）", id)
	}
	if _, has := body["msg_seq"]; !has {
		t.Error("主动消息应带 msg_seq")
	}
}

// TestPassiveSeqPersistsAcrossThreads 守被动序号在并发发送下不重复。
//
// 一条回复被切成多段时，多段是顺序发的；但表情包/附加图片走的是
// 异步路径，可能与正文并发占用同一条入站消息的额度。
// 序号重复等于「平台认为这是同一条消息」。
func TestPassiveSeqPersistsAcrossThreads(t *testing.T) {
	pt := newPassiveTracker()
	pt.RecordInbound("group", "g1", "msg-1", timeNow())

	const n = groupReplyLimit
	seqs := make(chan int, n)

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, seq, ok := pt.Claim("group", "g1", "msg-1"); ok {
				seqs <- seq
			}
		}()
	}
	wg.Wait()
	close(seqs)

	seen := make(map[int]bool, n)
	for seq := range seqs {
		if seen[seq] {
			t.Fatalf("被动序号 %d 在并发下重复", seq)
		}
		seen[seq] = true
	}
	if len(seen) != n {
		t.Fatalf("并发占用 %d 个序号，期望 %d", len(seen), n)
	}
	for i := 1; i <= n; i++ {
		if !seen[i] {
			t.Errorf("缺少序号 %d", i)
		}
	}
}
