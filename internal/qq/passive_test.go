package qq

import (
	"testing"
	"time"
)

// 被动回复额度的回归。
//
// 数字口径来自参考实现 plugin.py:48：
//
//	REPLY_LIMITS = {"group": (300, 5), "private": (3600, 4)}
//
// 这一整组测试守两件事：
//  1. 计时与计数真的按上面的数字算（群 300s/5 条、私聊 3600s/4 条）；
//  2. **不借用同会话最近消息的额度** —— 参考实现 plugin.py:2038 原文
//     「只使用宿主明确传入的回复锚点，不借用同会话最近消息的额度」，
//     而我们之前写过一个「replyTo 为空就取最近一条」的分支。

// TestPassiveLimitsMatchReference 把数字本身钉死。
//
// 只断言行为不断言常量的话，两边一起改错（比如都写成 4 条）也测不出来。
func TestPassiveLimitsMatchReference(t *testing.T) {
	if groupReplyTTL != 300*time.Second || groupReplyLimit != 5 {
		t.Errorf("群聊被动窗口 = %v/%d 条，期望 300s/5 条（plugin.py:48）",
			groupReplyTTL, groupReplyLimit)
	}
	if privateReplyTTL != 3600*time.Second || privateReplyLimit != 4 {
		t.Errorf("私聊被动窗口 = %v/%d 条，期望 3600s/4 条（plugin.py:48）",
			privateReplyTTL, privateReplyLimit)
	}
}

// TestPassiveWindowPrivate 守私聊的 4 条上限。
//
// 只用群聊测过的话，私聊上限写错（例如误用 5）是测不出来的。
func TestPassiveWindowPrivate(t *testing.T) {
	pt := newPassiveTracker()
	pt.RecordInbound("private", "u1", "msg-1", time.Now())

	for i := 1; i <= privateReplyLimit; i++ {
		msgID, seq, ok := pt.Claim("private", "u1", "msg-1")
		if !ok {
			t.Fatalf("私聊第 %d 次应能占用（上限 %d）", i, privateReplyLimit)
		}
		if msgID != "msg-1" || seq != i {
			t.Errorf("第 %d 次拿到 (%q, %d)，期望 (msg-1, %d)", i, msgID, seq, i)
		}
	}
	if _, _, ok := pt.Claim("private", "u1", "msg-1"); ok {
		t.Errorf("私聊第 %d 次应超出限制", privateReplyLimit+1)
	}
}

// TestPassivePrivateWindowNotExpiredAtFiveMinutes 守私聊窗口是 3600 秒而非 300 秒。
//
// 参考实现里群聊与私聊的 TTL 差 12 倍。若私聊误用群聊 TTL，
// 表现是「私聊第二个小时就再也发不出被动消息」，而群聊完全正常 ——
// 这种「只在某一类会话上失效」的偏差最难从日志里看出来。
func TestPassivePrivateWindowNotExpiredAtFiveMinutes(t *testing.T) {
	pt := newPassiveTracker()
	// 10 分钟前的入站消息：超过群聊 300 秒，但远未到私聊 3600 秒。
	pt.RecordInbound("private", "u1", "msg-1", time.Now().Add(-10*time.Minute))

	if _, seq, ok := pt.Claim("private", "u1", "msg-1"); !ok || seq != 1 {
		t.Fatalf("私聊 10 分钟内的入站消息仍应可用，实际 ok=%v seq=%d", ok, seq)
	}

	// 同一时刻的群聊消息早已过期。
	pt.RecordInbound("group", "g1", "msg-2", time.Now().Add(-10*time.Minute))
	if _, _, ok := pt.Claim("group", "g1", "msg-2"); ok {
		t.Fatal("群聊 10 分钟前的入站消息应已过期（上限 300 秒）")
	}
}

// TestPassiveClaimRequiresExplicitAnchor 守「不借用最近消息」。
//
// 这是本轮的核心回归：以前 Claim 在 replyTo 为空时会挑该目标最近的一条
// 入站消息，把它的 msg_id 拿去顶替。参考实现没有这个行为，
// 平台侧可能拒绝或按消息去重，表现是「有时发得出去、有时发不出去」。
func TestPassiveClaimRequiresExplicitAnchor(t *testing.T) {
	pt := newPassiveTracker()
	pt.RecordInbound("group", "g1", "msg-1", time.Now())

	// 窗口里有条目，但调用方没给锚点 —— 必须失败，不能借用 msg-1。
	if msgID, seq, ok := pt.Claim("group", "g1", ""); ok {
		t.Fatalf("没有明确锚点时必须失败，实际借用了 msg_id=%q seq=%d", msgID, seq)
	}

	// 而且这次失败不能消耗 msg-1 的额度：它仍是 1。
	if _, seq, ok := pt.Claim("group", "g1", "msg-1"); !ok || seq != 1 {
		t.Fatalf("显式锚点应拿到第 1 个序号，实际 ok=%v seq=%d", ok, seq)
	}
}

// TestPassiveClaimRejectsUnknownAnchor 守「锚点必须在窗口里」。
//
// 传一条本进程没收到过的消息 ID 时不能凭空发被动消息：
// 那不是我们的入站事件，平台侧对不上号。
func TestPassiveClaimRejectsUnknownAnchor(t *testing.T) {
	pt := newPassiveTracker()
	pt.RecordInbound("group", "g1", "msg-1", time.Now())

	if _, _, ok := pt.Claim("group", "g1", "msg-unknown"); ok {
		t.Fatal("未记录过的消息 ID 不该拿到被动凭证")
	}
}

// TestPassiveClaimUnknownTarget 守「完全没记录过的会话不出凭证」。
//
// 与 TestPassiveClaimRejectsUnknownAnchor 分开：那条是「会话在窗口里、
// 但锚点不在」，这条是「连会话都没记录过」。两条走的是不同分支，
// 合并成一条会漏掉其中之一。
func TestPassiveClaimUnknownTarget(t *testing.T) {
	pt := newPassiveTracker()
	pt.RecordInbound("group", "g1", "msg-1", time.Now())

	if _, _, ok := pt.Claim("group", "other-group", "msg-1"); ok {
		t.Fatal("从未记录过的会话不该拿到被动凭证")
	}
}

// TestPassiveEntriesAreIndependentPerMessage 守「每条入站消息各自计数」。
//
// 参考实现的 key 是 (scene, target, message_id)，额度属于单条入站消息。
// 若把它们合并成一个目标的计数器，一个活跃群里五条不同消息
// 也只能回五条，而正确语义是每条各五条。
func TestPassiveEntriesAreIndependentPerMessage(t *testing.T) {
	pt := newPassiveTracker()
	now := time.Now()
	pt.RecordInbound("group", "g1", "msg-a", now)
	pt.RecordInbound("group", "g1", "msg-b", now)

	// 把 msg-a 的额度用满。
	for i := 0; i < groupReplyLimit; i++ {
		if _, _, ok := pt.Claim("group", "g1", "msg-a"); !ok {
			t.Fatalf("msg-a 第 %d 次应能占用", i+1)
		}
	}
	if _, _, ok := pt.Claim("group", "g1", "msg-a"); ok {
		t.Fatal("msg-a 额度应已用尽")
	}

	// msg-b 的额度必须完全不受影响，且序号从 1 开始。
	if msgID, seq, ok := pt.Claim("group", "g1", "msg-b"); !ok || msgID != "msg-b" || seq != 1 {
		t.Fatalf("msg-b 应独立计数，实际 (%q, %d, %v)，期望 (msg-b, 1, true)", msgID, seq, ok)
	}
}

// TestPassiveDuplicateInboundDoesNotResetUsed 守「重复入站不重置已用序号」。
//
// 对齐参考实现 plugin.py:1113 的 setdefault 语义：同一个消息 ID 再次入站
// 不会把 used 清回 0。用赋值实现的话额度会被悄悄翻倍 ——
// 我们以为还能发，平台按自己的计数早就拒了。
func TestPassiveDuplicateInboundDoesNotResetUsed(t *testing.T) {
	pt := newPassiveTracker()
	now := time.Now()
	pt.RecordInbound("group", "g1", "msg-1", now)

	for i := 1; i <= 3; i++ {
		if _, seq, ok := pt.Claim("group", "g1", "msg-1"); !ok || seq != i {
			t.Fatalf("第 %d 次占用失败: ok=%v seq=%d", i, ok, seq)
		}
	}

	// 同一条消息再入站一次（网关重连补发/重复推送）。
	pt.RecordInbound("group", "g1", "msg-1", now)

	// 序号必须接着 3 往下，而不是回到 1。
	if _, seq, ok := pt.Claim("group", "g1", "msg-1"); !ok || seq != 4 {
		t.Fatalf("重复入站后序号应续到 4，实际 ok=%v seq=%d（额度被重置了）", ok, seq)
	}
}

// TestPassiveIgnoresEmptyMessageID 守空消息 ID 不入窗口。
//
// 空 ID 进了 map 之后，一次 replyTo 为空以外的空串查询就可能命中它，
// 拿到一个 msg_id="" 的「被动凭证」，请求体里就是一个空的 msg_id。
func TestPassiveIgnoresEmptyMessageID(t *testing.T) {
	pt := newPassiveTracker()
	pt.RecordInbound("group", "g1", "", time.Now())

	pt.mu.Lock()
	n := len(pt.windows)
	pt.mu.Unlock()
	if n != 0 {
		t.Errorf("空消息 ID 不该建窗口，实际 %d 个", n)
	}
}

// TestPassivePruneDropsExpiredWindows 守过期清理不会留下空窗口。
//
// 只清条目不清窗口的话，长期运行（尤其是换过很多群/用户之后）
// map 会一直涨；而「清掉最后一个条目后删窗口」让下一次 Claim
// 直接走不存在分支，语义也更干净。
func TestPassivePruneDropsExpiredWindows(t *testing.T) {
	pt := newPassiveTracker()
	// 先放一条很快过期的群消息。
	pt.RecordInbound("group", "g1", "old", time.Now().Add(-10*time.Minute))

	// 再记录一条新的（这一步会顺手清理过期条目）。
	pt.RecordInbound("private", "u1", "fresh", time.Now())

	pt.mu.Lock()
	_, groupStillThere := pt.windows[windowKey{scene: "group", target: "g1"}]
	_, privateThere := pt.windows[windowKey{scene: "private", target: "u1"}]
	pt.mu.Unlock()

	if groupStillThere {
		t.Error("过期条目清空后整个窗口应被删除，否则 map 无限增长")
	}
	if !privateThere {
		t.Error("刚记录的有效窗口不该被清掉")
	}
}

// TestPassiveScenesDoNotShareQuota 守群聊与私聊的窗口互不干扰。
//
// 同一个 target 字符串在两种场景下（异常但可能有人手改配置）
// 不能共用额度：TTL 与上限都不一样。
func TestPassiveScenesDoNotShareQuota(t *testing.T) {
	pt := newPassiveTracker()
	now := time.Now()
	pt.RecordInbound("group", "same-id", "msg-1", now)
	pt.RecordInbound("private", "same-id", "msg-2", now)

	// 群聊把 msg-1 用满。
	for i := 0; i < groupReplyLimit; i++ {
		if _, _, ok := pt.Claim("group", "same-id", "msg-1"); !ok {
			t.Fatalf("群聊第 %d 次占用失败", i+1)
		}
	}
	// 私聊的 msg-2 不受影响。
	if _, seq, ok := pt.Claim("private", "same-id", "msg-2"); !ok || seq != 1 {
		t.Fatalf("私聊额度应与群聊无关，实际 ok=%v seq=%d", ok, seq)
	}
}
