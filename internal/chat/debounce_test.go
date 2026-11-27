package chat

import (
	"testing"
)

// TestDebounceNaturalQuiet 验证「安静开批」的等待时间与 MaiBot 一致。
//
// natural 档安静开批应为 2 秒。
func TestDebounceNaturalQuiet(t *testing.T) {
	d := NewDebouncer()

	// 第一批消息，之前没有任何消息 → 安静开批。
	// receivedAt = wallTime 表示没有预处理延迟。
	now := 1000.0
	reason := d.Observe("alice", false, false, false, false, now, now, now, DebounceNatural)

	deadline, ok := d.Deadline()
	if !ok {
		t.Fatal("应该有截止时间")
	}

	// 安静开批 2 秒。
	if want := now + 2.0; deadline != want {
		t.Errorf("截止时间 = %v，期望 %v（安静开批 2 秒）", deadline, want)
	}
	if reason == "" {
		t.Error("应返回规则说明")
	}
}

// TestDebounceActiveBatch 验证「活跃开批」。
//
// 距上一条消息 30 秒内 = 活跃，natural 档应为 5 秒。
func TestDebounceActiveBatch(t *testing.T) {
	d := NewDebouncer()

	// 上一条消息在 now-10 秒（10 < 30，属于活跃）。
	d.Observe("alice", false, false, false, false, 990.0, 990.0, 990.0, DebounceNatural)
	d.Consume()

	// 新批次。
	now := 1000.0
	d.Observe("bob", false, false, false, false, now, now, now, DebounceNatural)

	deadline, _ := d.Deadline()
	// 活跃开批 5 秒，但整批上限是第一条第 8 秒。
	// 这里 first 是 1000，所以 1000+5 = 1005，未触及上限。
	if want := 1005.0; deadline != want {
		t.Errorf("截止时间 = %v，期望 %v（活跃开批 5 秒）", deadline, want)
	}
}

// TestDebounceSameAuthor 验证「同人续发」。
func TestDebounceSameAuthor(t *testing.T) {
	d := NewDebouncer()

	now := 1000.0
	d.Observe("alice", false, false, false, false, now, now, now, DebounceNatural)

	// 同人续发：natural 档 2 秒。
	now2 := 1001.0
	d.Observe("alice", false, false, false, false, now2, now2, now2, DebounceNatural)

	deadline, _ := d.Deadline()
	// candidate = arrival(1001) + 2 = 1003；上限 = first(1000) + 8 = 1008。
	if want := 1003.0; deadline != want {
		t.Errorf("截止时间 = %v，期望 %v（同人续发 2 秒）", deadline, want)
	}
}

// TestDebounceDifferentAuthor 验证「换人」。
func TestDebounceDifferentAuthor(t *testing.T) {
	d := NewDebouncer()

	now := 1000.0
	d.Observe("alice", false, false, false, false, now, now, now, DebounceNatural)

	// 换人：natural 档 0.5 秒。
	now2 := 1001.0
	d.Observe("bob", false, false, false, false, now2, now2, now2, DebounceNatural)

	deadline, _ := d.Deadline()
	if want := 1001.5; deadline != want {
		t.Errorf("截止时间 = %v，期望 %v（换人 0.5 秒）", deadline, want)
	}
}

// TestDebounceBatchLimit 验证 8 秒硬上限。
//
// 即便不断有同人续发，整批也不能超过第一条第 8 秒。
func TestDebounceBatchLimit(t *testing.T) {
	d := NewDebouncer()

	first := 1000.0
	d.Observe("alice", false, false, false, false, first, first, first, DebounceSteady)

	// steady 同人续发是 4 秒，连续续发会很快撞上限。
	for i := 1; i <= 5; i++ {
		at := first + float64(i)
		d.Observe("alice", false, false, false, false, at, at, at, DebounceSteady)
	}

	deadline, _ := d.Deadline()
	limit := waitTimesFor(DebounceSteady, false).BatchLimit
	if deadline > first+limit {
		t.Errorf("截止时间 = %v 超过整批上限 %v", deadline, first+limit)
	}
}

// TestDebounceMentionLimit 验证 @ 的上限。
//
// 被 @ 后最多等该档位的 mention_limit，优先于其他等待规则。
// 私聊 steady 档是 1 秒（对齐参考实现 WAIT_PROFILES）。
func TestDebounceMentionLimit(t *testing.T) {
	d := NewDebouncer()

	now := 1000.0
	d.Observe("alice", false, false, true, false, now, now, now, DebounceSteady)

	deadline, _ := d.Deadline()
	// steady 安静开批 4 秒，但 @ 上限 1 秒。
	if want := now + waitTimesFor(DebounceSteady, false).MentionLimit; deadline != want {
		t.Errorf("截止时间 = %v，期望 %v（@ 上限 1 秒）", deadline, want)
	}
}

// TestDebounceSteadyGroupMentionLimit 验证群聊 steady 档的 @ 上限是 3.5 秒。
//
// 这条是 1.4.6「放宽自然和宽松档位下的防抖时限」的核心：
// 群聊上限比私聊宽，否则沉稳档刚放宽的单条等待会被 1 秒硬上限吃掉。
func TestDebounceSteadyGroupMentionLimit(t *testing.T) {
	d := NewDebouncer()

	now := 1000.0
	d.Observe("alice", false, false, true, true, now, now, now, DebounceSteady)

	deadline, _ := d.Deadline()
	want := now + waitTimesFor(DebounceSteady, true).MentionLimit
	if deadline != want {
		t.Errorf("截止时间 = %v，期望 %v（群聊 steady 的 @ 上限 3.5 秒）", deadline, want)
	}
	if want-now != 3.5 {
		t.Errorf("群聊 steady 的 @ 上限 = %v，期望 3.5", want-now)
	}
}

// TestDebounceBareImage 验证裸图开批至少 4 秒。
func TestDebounceBareImage(t *testing.T) {
	d := NewDebouncer()

	now := 1000.0
	// fast 档安静开批 1 秒，但裸图至少 4 秒。
	d.Observe("alice", true, false, false, false, now, now, now, DebounceFast)

	deadline, _ := d.Deadline()
	if want := now + bareImageMinWait; deadline != want {
		t.Errorf("截止时间 = %v，期望 %v（裸图至少 4 秒）", deadline, want)
	}
}

// TestDebouncePureEmojiNoExtend 验证纯表情包不延长等待。
//
// 纯表情包可以把截止时间提前，但不能在已有批次上继续续长。
func TestDebouncePureEmojiNoExtend(t *testing.T) {
	d := NewDebouncer()

	now := 1000.0
	d.Observe("alice", false, false, false, false, now, now, now, DebounceNatural)

	before, _ := d.Deadline()

	// 纯表情包，间隔较大本来会把 deadline 推后，但规则要求不能延长。
	at := now + 1.0
	d.Observe("alice", false, true, false, false, at, at, at, DebounceNatural)

	after, _ := d.Deadline()
	if after > before {
		t.Errorf("纯表情包把截止时间从 %v 延长到 %v，不应延长", before, after)
	}
}

// TestDebounceExpiredNotExtended 验证已到期批次不被新消息延长。
//
// 这是原版一个很重要的细节：模型忙的时候批次会过期，
// 此时新消息不应该重新排队，而是直接进入下一次消费。
func TestDebounceExpiredNotExtended(t *testing.T) {
	d := NewDebouncer()

	now := 1000.0
	d.Observe("alice", false, false, false, false, now, now, now, DebounceNatural)
	expired, _ := d.Deadline()

	// 时间已经越过截止点。
	later := expired + 5.0
	reason := d.Observe("bob", false, false, false, false, later, later, later, DebounceNatural)

	after, _ := d.Deadline()
	if after != expired {
		t.Errorf("已到期批次被延长：%v -> %v", expired, after)
	}
	if reason != "批次已到期，不再延长等待" {
		t.Errorf("说明 = %q，期望提示已到期", reason)
	}
}

// TestDebounceConsumeResets 验证 Consume 后批次状态清空。
func TestDebounceConsumeResets(t *testing.T) {
	d := NewDebouncer()

	now := 1000.0
	d.Observe("alice", false, false, false, false, now, now, now, DebounceNatural)
	d.Consume()

	if _, ok := d.Deadline(); ok {
		t.Error("Consume 后不应有截止时间")
	}
}

// TestDebounceOffModeNoWait 验证 off 档完全不等待。
//
// 对齐参考实现 runtime.py:1612-1623：
//
//	enabled = mode != "off"
//	...
//	if mode == "off":
//	    return
//
// 以及 runtime.py:1587-1592 的 `_get_message_quiet_period_remaining_seconds()`：
// off 时直接返回 0.0，调度流水线第一步不会 delay。
//
// 我们把它表达成「deadline = now」：调用方（agent/runtime.go:619-621）
// 读到截止时间后起一个 0 延迟定时器，立刻消费本批。
//
// **这条测试替换了旧版 `TestDebounceOffMode`** ——
// 旧版把「off 回退 natural、等 2 秒」写成了断言，等于把 bug 固化成规格。
func TestDebounceOffModeNoWait(t *testing.T) {
	d := NewDebouncer()

	now := 1000.0
	reason := d.Observe("alice", false, false, false, false, now, now, now, DebounceOff)

	deadline, ok := d.Deadline()
	if !ok {
		t.Fatal("off 档也应给出截止时间（deadline = now），否则调用方不会触发消费")
	}
	if deadline != now {
		t.Errorf("off 档截止时间 = %v，期望 %v（立刻可消费，不等待）", deadline, now)
	}
	if reason == "" {
		t.Error("应返回规则说明")
	}
}

// TestDebounceOffModeNotExtended 验证 off 档不会被后续消息延长。
//
// 与上一条成对：上一条守「第一次就不等」，这一条守「再来消息也不等」。
// 反过来说，如果 off 档错误地退回了 natural，这条会因为
// deadline 被推到 later+2.0 而失败。
func TestDebounceOffModeNotExtended(t *testing.T) {
	d := NewDebouncer()

	now := 1000.0
	d.Observe("alice", false, false, false, false, now, now, now, DebounceOff)

	// 同一批里又来一条（同人续发），off 档仍应立刻可消费。
	later := now + 1.5
	d.Observe("alice", false, false, false, false, later, later, later, DebounceOff)

	deadline, ok := d.Deadline()
	if !ok {
		t.Fatal("应仍有截止时间")
	}
	if deadline != later {
		t.Errorf("off 档在 %v 观察后截止时间 = %v，期望 %v（不等待、不被延长）",
			later, deadline, later)
	}
}

// TestDebounceSwitchToOffClearsBatch 守「热切换档位时清旧批」。
//
// 对齐参考实现 runtime.py:1619-1621：enabled 变化时先 consume()。
//
// 不这么做的后果：WebUI 在群里聊得正热闹时把防抖从 natural 改成 off，
// 旧批的 first / batch_deadline 还在，新消息（off 档）本应立即消费，
// 却因为旧批状态残留而继续受原整批上限约束。
func TestDebounceSwitchToOffClearsBatch(t *testing.T) {
	d := NewDebouncer()

	// 先用群聊 steady 开批（整批上限 12 秒，安静开批 5 秒）。
	now := 1000.0
	d.Observe("alice", false, false, false, true, now, now, now, DebounceSteady)
	before, _ := d.Deadline()
	if before <= now {
		t.Fatalf("natural/steady 档应产生未来的截止时间，实际 %v", before)
	}

	// 切到 off：旧批被清掉，立刻可消费。
	at := now + 1.0
	d.Observe("alice", false, false, false, true, at, at, at, DebounceOff)

	deadline, ok := d.Deadline()
	if !ok {
		t.Fatal("切到 off 后应立刻可消费")
	}
	if deadline != at {
		t.Errorf("切到 off 后截止时间 = %v，期望 %v（旧批应被清掉）", deadline, at)
	}
}

// TestDebounceSwitchBackFromOffReopensBatch 守「从 off 切回正常档要重新开批」。
//
// 与上一条对称。如果切回时不清批，`d.first` 还停在 off 期间那批的时刻，
// 新批的整批上限会从一个早已过去的 first 起算 ——
// 表现是「刚打开防抖，第一批消息几乎不等待」。
func TestDebounceSwitchBackFromOffReopensBatch(t *testing.T) {
	d := NewDebouncer()

	now := 1000.0
	d.Observe("alice", false, false, false, true, now, now, now, DebounceOff)

	// 80 秒后切回 natural（中间没有任何消息），这应该是全新的一批。
	at := now + 80.0
	d.Observe("alice", false, false, false, true, at, at, at, DebounceNatural)

	deadline, ok := d.Deadline()
	if !ok {
		t.Fatal("应有截止时间")
	}
	// 安静开批（距上一条 80s > 30s）2.5 秒，整批上限 10 秒，故 deadline = at+2.5。
	if want := at + 2.5; deadline != want {
		t.Errorf("从 off 切回 natural 后截止时间 = %v，期望 %v（应按新批重算）", deadline, want)
	}
}

// TestGroupWaitProfilesMatchReference 逐值核对群聊档位表。
//
// 数值来自 refs/MaiBot v1.4.8 的 src/chat/debounce/controller.py:26-30：
//
//	GROUP_WAIT_PROFILES = {
//	    "fast": WAIT_PROFILES["fast"],
//	    "natural": WaitTimes(2.5, 6.0, 2.5, 1.0, batch_limit=10.0, mention_limit=2.0),
//	    "steady":  WaitTimes(5.0, 9.0, 5.0, 3.0, batch_limit=12.0, mention_limit=3.5),
//	}
//
// 这是 1.4.6「放宽自然和宽松档位下的防抖时限」的全部内容。
// 抄错一位的表现是「群聊里机器人抢话/接不上后半句」，没有任何报错。
func TestGroupWaitProfilesMatchReference(t *testing.T) {
	cases := []struct {
		mode DebounceMode
		want WaitTimes
	}{
		{DebounceFast, WaitTimes{1.0, 3.0, 1.0, 0.5, 8.0, 1.0}},
		{DebounceNatural, WaitTimes{2.5, 6.0, 2.5, 1.0, 10.0, 2.0}},
		{DebounceSteady, WaitTimes{5.0, 9.0, 5.0, 3.0, 12.0, 3.5}},
	}
	for _, c := range cases {
		if got := waitTimesFor(c.mode, true); got != c.want {
			t.Errorf("群聊 %s 档 = %+v，期望 %+v", c.mode, got, c.want)
		}
	}

	// fast 档在参考实现里直接复用私聊表（同一个对象），不是同值的另一份。
	// 这里断言它们相等 —— 将来改 fast 只改一处。
	if waitTimesFor(DebounceFast, true) != waitTimesFor(DebounceFast, false) {
		t.Error("群聊 fast 档应与私聊 fast 档完全相同（参考实现直接复用）")
	}
}

// TestPrivateWaitProfilesMatchReference 逐值核对私聊档位表。
//
// 来自 controller.py:22-26 的 WAIT_PROFILES。
func TestPrivateWaitProfilesMatchReference(t *testing.T) {
	cases := []struct {
		mode DebounceMode
		want WaitTimes
	}{
		{DebounceFast, WaitTimes{1.0, 3.0, 1.0, 0.5, 8.0, 1.0}},
		{DebounceNatural, WaitTimes{2.0, 5.0, 2.0, 0.5, 8.0, 1.0}},
		{DebounceSteady, WaitTimes{4.0, 7.0, 4.0, 2.0, 8.0, 1.0}},
	}
	for _, c := range cases {
		if got := waitTimesFor(c.mode, false); got != c.want {
			t.Errorf("私聊 %s 档 = %+v，期望 %+v", c.mode, got, c.want)
		}
	}
}

// TestGroupWaitsLongerThanPrivate 验证「群聊等得更久」这个方向。
//
// 只核对单值容易漏掉「整张表抄反了」这种错误 —— 方向性断言能兜住。
func TestGroupWaitsLongerThanPrivate(t *testing.T) {
	for _, mode := range []DebounceMode{DebounceNatural, DebounceSteady} {
		pub := waitTimesFor(mode, true)
		pri := waitTimesFor(mode, false)

		if pub.Quiet <= pri.Quiet {
			t.Errorf("%s 档：群聊安静开批 %v 应不少于私聊 %v", mode, pub.Quiet, pri.Quiet)
		}
		if pub.Active <= pri.Active {
			t.Errorf("%s 档：群聊活跃开批 %v 应不少于私聊 %v", mode, pub.Active, pri.Active)
		}
		if pub.SameAuthor <= pri.SameAuthor {
			t.Errorf("%s 档：群聊同人续发 %v 应不少于私聊 %v", mode, pub.SameAuthor, pri.SameAuthor)
		}
		if pub.BatchLimit <= pri.BatchLimit {
			t.Errorf("%s 档：群聊整批上限 %v 应不少于私聊 %v", mode, pub.BatchLimit, pri.BatchLimit)
		}
		if pub.MentionLimit <= pri.MentionLimit {
			t.Errorf("%s 档：群聊 @ 上限 %v 应不少于私聊 %v", mode, pub.MentionLimit, pri.MentionLimit)
		}
	}
}

// TestFinishEndsBatchImmediately 验证 Finish 把截止时间压到 now。
//
// 参考实现 controller.py:118-122：
//
//	「立即结束当前批次等待，保留已到期状态，避免后续消息重新延长本批。」
func TestFinishEndsBatchImmediately(t *testing.T) {
	d := NewDebouncer()

	now := 1000.0
	d.Observe("alice", false, false, false, false, now, now, now, DebounceNatural)

	deadline, _ := d.Deadline()
	if deadline <= now {
		t.Fatalf("首次观察后截止时间应在未来，实际 %v", deadline)
	}

	// 在批次中途调用 Finish，截止时间应立刻变成 now。
	at := now + 1
	d.Finish(at)

	got, ok := d.Deadline()
	if !ok {
		t.Fatal("Finish 后不该丢失批次状态（只压时间，不 Consume）")
	}
	if got != at {
		t.Errorf("Finish 后截止时间 = %v，期望 %v", got, at)
	}

	// 关键：后续消息不能再把这一批延长。
	reason := d.Observe("alice", false, false, false, false, at+1, at+1, at+1, DebounceNatural)
	if reason != "批次已到期，不再延长等待" {
		t.Errorf("Finish 后再观察应当不延长，实际 reason = %q", reason)
	}
	got, _ = d.Deadline()
	if got != at {
		t.Errorf("Finish 后截止时间被延长到 %v，期望仍为 %v", got, at)
	}
}

// TestBatchDeadlineNeverWidens 验证整批上限取所有观察值的最小值。
//
// 参考实现 controller.py:78-81 用 _batch_deadline 记住最小值，
// 理由是「后来的消息不该把整批时限放宽」。
//
// 场景：natural 档开批后，如果有消息按更小上限的档位进来
// （例如配置热切换），整批时限不能因此变长。
func TestBatchDeadlineNeverWidens(t *testing.T) {
	d := NewDebouncer()

	first := 1000.0
	// 先用群聊 steady 开批（整批上限 12 秒）。
	d.Observe("alice", false, false, false, true, first, first, first, DebounceSteady)
	deadline1, _ := d.Deadline()

	// 再用私聊 fast 续发（整批上限 8 秒，即 deadline 应被压到 first+8）。
	at := first + 1
	d.Observe("alice", false, false, false, false, at, at, at, DebounceFast)
	deadline2, _ := d.Deadline()

	if deadline1 <= 0 || deadline2 <= 0 {
		t.Fatal("截止时间应有效")
	}
	if deadline2 > first+8.0 {
		t.Errorf("切换后的截止时间 = %v，应受更小的整批上限 first+8=%v 约束",
			deadline2, first+8.0)
	}
}
