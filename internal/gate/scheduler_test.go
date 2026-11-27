package gate

import (
	"math/rand"
	"strings"
	"testing"
)

// newTestScheduler 造一个可复现的调度器。
//
// 种子固定：抽签类测试必须可复现，否则「偶发失败」会被当成 flaky 忽略掉。
func newTestScheduler(isGroup bool) *Scheduler {
	return NewScheduler(isGroup, rand.New(rand.NewSource(20260101)))
}

// TestScheduleSilentBeforeForced 守「静默频率排在强制触发之前」。
//
// 这条是我上一轮读参考实现时纠正的：原来我们把静默判定放在
// 强制触发**之后**，导致 talk_value=0 时被 @ 仍会回话。
// 参考实现 scheduler.py:111-113 的静默分支在 `_evaluate_scene` 之前，
// 而 `_evaluate_scene` 才检查强制触发 —— 也就是「完全闭嘴」优先级最高。
func TestScheduleSilentBeforeForced(t *testing.T) {
	s := newTestScheduler(true)

	out := s.Schedule(Input{
		PendingCount:      3,
		PendingMessageIDs: []string{"a", "b", "c"},
		Frequency:         0,
		HasForcedTrigger:  true, // 被 @ 了
	})

	if !out.Silent {
		t.Errorf("frequency=0 时必须静默消费，实际 %+v", out)
	}
	if !out.Enqueue {
		t.Error("静默消费仍需投递（消息要进上下文）")
	}
}

// TestScheduleDebounceFirst 守「防抖未收齐时先延迟」。
//
// 对齐 scheduler.py:92-98：这是流水线第一步，连静默判定都要排在它之后。
func TestScheduleDebounceFirst(t *testing.T) {
	s := newTestScheduler(true)

	out := s.Schedule(Input{
		PendingCount:      3,
		PendingMessageIDs: []string{"a"},
		Frequency:         0, // 即使是静默频率
		DebounceRemaining: 1.5,
	})

	if out.DeferSeconds != 1.5 {
		t.Errorf("防抖未收齐时应延迟 1.5s，实际 %+v", out)
	}
	if out.Enqueue {
		t.Error("延迟时不该投递")
	}
}

// TestScheduleForcedSkipsSampling 守「强制触发跳过抽签」。
//
// 对齐 group/scheduling.py:74-75：强制查看直接 trigger，不抽签。
// 用 frequency=0.01（抽中概率 1%）构造：如果实现了抽签就会几乎必然失败。
func TestScheduleForcedSkipsSampling(t *testing.T) {
	s := newTestScheduler(true)

	for i := 0; i < 100; i++ {
		out := s.Schedule(Input{
			PendingCount:      1,
			PendingMessageIDs: []string{"m-forced-" + string(rune('a'+i%26))},
			Frequency:         0.01,
			HasForcedTrigger:  true,
		})
		if !out.Enqueue {
			t.Fatalf("强制触发必须放行（第 %d 次），实际 %+v", i, out)
		}
	}
}

// TestSchedulePrivateAlwaysTriggers 守「私聊不设概率门控」。
//
// 对齐 private/scheduling.py:36-37。私聊里每条消息都是对机器人说的。
func TestSchedulePrivateAlwaysTriggers(t *testing.T) {
	s := newTestScheduler(false)

	for i := 0; i < 50; i++ {
		out := s.Schedule(Input{
			PendingCount:      1,
			PendingMessageIDs: []string{"p-" + string(rune('a'+i%26))},
			Frequency:         0.01,
		})
		if !out.Enqueue {
			t.Fatalf("私聊必须放行（第 %d 次），实际 %+v", i, out)
		}
	}
}

// TestScheduleSameBatchJudgedOnce 守「同一批不重复判定」。
//
// 对齐 group/scheduling.py:79-82。这条不做的话，群里同一条消息会被
// 反复抽签 —— 相当于「抽 N 次，中一次就进」，概率被放大 N 倍，
// talk_value 形同虚设。用 frequency=0.1 构造：
// 抽 100 次同一批，必须只有第一次可能放行。
func TestScheduleSameBatchJudgedOnce(t *testing.T) {
	s := newTestScheduler(true)
	ids := []string{"x", "y"}

	first := s.Schedule(Input{
		PendingCount:      2,
		PendingMessageIDs: ids,
		Frequency:         0.1,
	})

	triggers := 0
	if first.Enqueue {
		triggers++
	}
	for i := 0; i < 100; i++ {
		out := s.Schedule(Input{
			PendingCount:      2,
			PendingMessageIDs: ids, // 同一批
			Frequency:         0.1,
		})
		if out.Enqueue {
			triggers++
		}
		if !strings.Contains(out.Detail, "本批已判定") {
			t.Errorf("同一批应提示「本批已判定」，实际 %q", out.Detail)
		}
	}
	if triggers > 1 {
		t.Errorf("同一批被放行了 %d 次，最多只该 1 次（概率被放大）", triggers)
	}
}

// TestScheduleNewBatchResamples 守「新消息开新批要重判」。
//
// 反向对照：如果批次去重写坏成「永远认为同批」，
// 机器人会永远不再说话，而上一条测试照样通过。
func TestScheduleNewBatchResamples(t *testing.T) {
	s := newTestScheduler(true)

	s.Schedule(Input{
		PendingCount:      1,
		PendingMessageIDs: []string{"a"},
		Frequency:         0.5,
	})

	out := s.Schedule(Input{
		PendingCount:      2,
		PendingMessageIDs: []string{"a", "b"}, // 多了 b
		Frequency:         0.5,
	})
	if strings.Contains(out.Detail, "本批已判定") {
		t.Errorf("新消息应开新批，实际被判为同批: %q", out.Detail)
	}
}

// TestScheduleDebtPaysInsteadOfTrigger 守「抽中但有欠债时用来还债」。
//
// 对齐 group/scheduling.py:86-89。frequency=1 时必中，
// 所以这个测试能确定地走到还债分支。
func TestScheduleDebtPaysInsteadOfTrigger(t *testing.T) {
	s := newTestScheduler(true)

	// 人为制造欠债：额度 2 轮，跑 3 轮 → 欠 1。
	s.Budget().StartTurn(0.07)
	s.Budget().RecordRun()
	s.Budget().RecordRun()
	s.Budget().RecordRun()
	if s.Budget().Debt() != 1 {
		t.Fatalf("构造失败：欠债 = %d", s.Budget().Debt())
	}

	out := s.Schedule(Input{
		PendingCount:      1,
		PendingMessageIDs: []string{"debt-batch"},
		Frequency:         1, // 必中
	})

	if out.Enqueue {
		t.Error("抽中但有欠债时不该放行（这次机会用来还债）")
	}
	if s.Budget().Debt() != 0 {
		t.Errorf("还债后欠债 = %d，期望 0", s.Budget().Debt())
	}
	if !strings.Contains(out.Detail, "抵扣") {
		t.Errorf("说明里应体现抵扣，实际 %q", out.Detail)
	}
}

// TestScheduleGroupSamplingRate 验证群聊放行率真的等于 frequency。
//
// 用大量「不同批次」抽签，统计放行比例。这是唯一能抓到
// 「抽签条件写反」或「概率被按批大小放大」的测试。
func TestScheduleGroupSamplingRate(t *testing.T) {
	const (
		trials = 20000
		freq   = 0.2
	)
	s := newTestScheduler(true)

	triggered := 0
	for i := 0; i < trials; i++ {
		// 每次用不同批次，避开批次去重。
		out := s.Schedule(Input{
			PendingCount:      1,
			PendingMessageIDs: []string{"batch-" + itoa(i)},
			Frequency:         freq,
		})
		if out.Enqueue {
			triggered++
		}
	}
	got := float64(triggered) / float64(trials)
	if diff := got - freq; diff > 0.02 || diff < -0.02 {
		t.Errorf("群聊放行率 = %.4f，期望 %.2f（偏差 %.4f）", got, freq, diff)
	}
}

// TestAcceptWaitTimeoutPrivateAlways 守「私聊 wait 到期必醒」。
func TestAcceptWaitTimeoutPrivateAlways(t *testing.T) {
	s := newTestScheduler(false)
	for i := 0; i < 50; i++ {
		if !s.AcceptWaitTimeout(0.01) {
			t.Fatalf("私聊 wait 到期必须唤醒（第 %d 次）", i)
		}
	}
}

// TestAcceptWaitTimeoutGroupSamples 守「群聊 wait 到期按概率」。
//
// 对齐 group/scheduling.py:46-50。
func TestAcceptWaitTimeoutGroupSamples(t *testing.T) {
	s := newTestScheduler(true)
	if s.AcceptWaitTimeout(1) != true {
		t.Error("frequency=1 时 wait 到期必须唤醒")
	}
	if s.AcceptWaitTimeout(0) != false {
		t.Error("frequency=0 时 wait 到期不该唤醒")
	}

	// 统计口径：frequency=0.2 应约 20%。
	const trials = 20000
	awoke := 0
	for i := 0; i < trials; i++ {
		if s.AcceptWaitTimeout(0.2) {
			awoke++
		}
	}
	got := float64(awoke) / float64(trials)
	if diff := got - 0.2; diff > 0.02 || diff < -0.02 {
		t.Errorf("wait 到期唤醒率 = %.4f，期望 0.20", got)
	}
}

// itoa 是小整数转字符串，避免为一处引入 strconv。
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [12]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[pos:])
}
