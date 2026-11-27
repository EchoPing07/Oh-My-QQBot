package gate

import (
	"fmt"
	"math/rand"
)

// 触发调度。
//
// 对应参考实现 refs/MaiBot/src/maisaka/turn_trigger/scheduler.py:87-115
// 的 `_evaluate()` 流水线。1.4.8 的判定顺序（严格串行，第一个给结论的就返回）：
//
//	1. 防抖未收齐        → delay（按整批判断，防止只凭半批估概率）
//	2. 静默频率          → trigger（静默消费：进上下文但不思考）
//	3. 强制触发（@/提及） → trigger（跳过抽签）
//	4. 场景判定          → 群聊抽签 / 私聊直通
//
// **这里的顺序不是随便排的。** 我们原来把「静默频率」放在最前、
// 把「强制触发」排在退避之后，两处都与参考实现不同：
//   - 静默放在最前会让 talk_value=0 的会话里 @ 也不回（应该还能回）
//   - 强制触发排在退避之后会让 @ 被退避拦住（应该跳过一切）
//
// 已删除的 1.3.12 遗留（上游 1.4.8 整文件删除，参数是 MaiBot 自家语料拟合的）：
//   - dynamic_gate.py  → dynamic.go（保留比例 / 静态插值表）
//   - reply_likelihood.py → likelihood.go（9 权重 logistic 回归）
//   - idle_backoff.py  → backoff.go（退避）
//   - gates.py 的 FrequencyThresholdTurnGate → frequency.go（攒条数）
//
// 替代品就是三样：每批一次抽签（sample.go）、批次去重（本文件）、
// 轮次额度与欠债（rounds.go）。

// Scheduler 决定外部消息何时进入内部循环。
//
// 一个 Scheduler 实例对应一个会话（群或私聊）—— 批次去重与轮次记账
// 都是**每会话**的状态，跨会话共用会互相污染。
type Scheduler struct {
	// isGroup 决定走抽签还是直通。
	isGroup bool

	// budget 是轮次额度与欠债。私聊不用。
	budget RoundBudget

	// lastBatch 是上一批被判定的消息 ID，用于「同一批不重复判定」。
	//
	// 对齐 scheduling.py:79-82：`batch == self._last_batch` → wait。
	// 不做这个去重的后果是同一批消息被反复抽签 —— 群里一条消息
	// 会因为它被重复评估而近似「抽 N 次，中一次就进」，
	// 概率被悄悄放大 N 倍，talk_value 形同虚设。
	lastBatch []string

	// rng 是抽签用的随机源。可注入以便测试复现。
	rng *rand.Rand
}

// NewScheduler 创建调度器。
//
// isGroup 决定场景判定分支；rng 传 nil 时用时间种子初始化一个独立源
// （不用 math/rand 全局源：全局源会被别的包并发消费，测试不可复现）。
func NewScheduler(isGroup bool, rng *rand.Rand) *Scheduler {
	if rng == nil {
		rng = rand.New(rand.NewSource(rand.Int63()))
	}
	return &Scheduler{isGroup: isGroup, rng: rng}
}

// Budget 返回轮次记账，供 runtime 记录每轮结果。
func (s *Scheduler) Budget() *RoundBudget { return &s.budget }

// Input 是调度所需的运行时快照。
type Input struct {
	// PendingCount 是待处理消息数。
	PendingCount int
	// PendingMessageIDs 是待处理消息的 ID，用于批次去重。
	PendingMessageIDs []string

	// Frequency 是当前会话生效的回复频率（talk_value / private_talk_value）。
	Frequency float64

	// HasForcedTrigger 表示这批消息里有 @ 或提及机器人。
	HasForcedTrigger bool

	// DebounceRemaining 是防抖窗口剩余的秒数，> 0 表示这一批还没收齐。
	DebounceRemaining float64
}

// Outcome 是调度结果。
type Outcome struct {
	// Enqueue 表示应投递一次内部循环。
	Enqueue bool
	// DeferSeconds 大于 0 表示应延迟这么久后重新检查。
	DeferSeconds float64
	// Silent 表示静默消费：消息进入上下文但不触发思考。
	Silent bool
	// Detail 是可读的判定说明，用于日志与调试面板。
	Detail string
}

// Schedule 按参考实现的流水线判断这批消息是否应触发内部循环。
func (s *Scheduler) Schedule(in Input) Outcome {
	// 1. 防抖未收齐 → 延迟。
	//
	// 对齐 scheduler.py:92-98。必须排在最前：后面的抽签要按**整批**判断，
	// 半批消息会让概率估计（以及「同一批」这个判定）都不成立。
	if in.DebounceRemaining > 0 {
		return Outcome{
			DeferSeconds: in.DebounceRemaining,
			Detail:       fmt.Sprintf("等待消息防抖收齐本批 剩余=%.3fs", in.DebounceRemaining),
		}
	}

	// 2. 静默频率 → 静默消费。
	//
	// 对齐 scheduler.py:111-113 与 100-102。注意它排在强制触发**之前**：
	// 参考实现里 talk_value=0 就是彻底闭嘴，连 @ 也不回
	// （要回就把 talk_value 调大，或用 inevitable_at_reply 之外的机制）。
	//
	// 早先我们把这个分支放在强制触发之后，结果是 talk_value=0 时
	// 被 @ 仍会回话 —— 与「完全闭嘴」的直觉不符，也不对齐参考。
	if in.Frequency <= 0 {
		return Outcome{
			Enqueue: true,
			Silent:  true,
			Detail:  fmt.Sprintf("调度=静默消费 频率=%.3f", in.Frequency),
		}
	}

	if in.PendingCount <= 0 {
		return Outcome{Detail: "没有待处理消息"}
	}

	// 3. 强制触发 → 跳过抽签。
	if in.HasForcedTrigger {
		// 强制触发也要更新 lastBatch，否则同一批消息在强制触发之后
		// 再被普通判定时会重复抽一次。
		s.rememberBatch(in.PendingMessageIDs)
		return Outcome{
			Enqueue: true,
			Detail:  fmt.Sprintf("调度=强制查看 外部频率=%.3f", in.Frequency),
		}
	}

	// 4. 场景判定。
	if !s.isGroup {
		// 私聊不设概率门控：每条消息都是对机器人说的。
		// 对齐 private/scheduling.py:36-37。
		s.rememberBatch(in.PendingMessageIDs)
		return Outcome{
			Enqueue: true,
			Detail:  "私聊不设动态门控 判定=进入Planner",
		}
	}

	return s.evaluateGroup(in)
}

// evaluateGroup 是群聊场景判定。
//
// 对齐 group/scheduling.py:72-94 的 `_evaluate_scene`。
func (s *Scheduler) evaluateGroup(in Input) Outcome {
	// 同一批不重复判定。
	//
	// 对齐 scheduling.py:79-82。返回 wait 而不是 delay：这一批已经
	// 判过了，要等**新消息**开新批，而不是等一段时间再判同一批。
	if s.isSameBatch(in.PendingMessageIDs) {
		return Outcome{Detail: "本批已判定，等待新批次或静默判定"}
	}
	s.rememberBatch(in.PendingMessageIDs)

	probability, accepted := SampleView(in.Frequency, s.rng)

	// 抽中但有欠债 → 用这次机会还债，本批不看。
	//
	// 对齐 scheduling.py:86-89。顺序很重要：先抽签再抵扣。
	// 如果先抵扣再抽签，欠债会被「没抽中」白白消耗掉，
	// 欠债就成了纯延迟而非「扣掉一次本该有的机会」。
	if accepted && s.budget.TryPayDebt() {
		return Outcome{
			Detail: fmt.Sprintf("本批查看抵扣 1 轮欠债 剩余=%d", s.budget.Debt()),
		}
	}

	label := "等待更多消息"
	if accepted {
		label = "进入Planner"
	}
	return Outcome{
		Enqueue: accepted,
		Detail: fmt.Sprintf("概率查看 外部频率=%.3f 放行概率=%.3f 判定=%s",
			in.Frequency, probability, label),
	}
}

// isSameBatch 判断这批消息是否与上批完全相同。
//
// 用「完全相等」而不是「有交集」：参考实现也是 `batch == self._last_batch`。
// 新消息进来就是一个新批次，哪怕它包含上一批的旧消息 ——
// 因为上下文已经变了，重新判定是合理的。
func (s *Scheduler) isSameBatch(ids []string) bool {
	if len(ids) == 0 || len(ids) != len(s.lastBatch) {
		return false
	}
	for i, id := range ids {
		if s.lastBatch[i] != id {
			return false
		}
	}
	return true
}

// rememberBatch 记下这一批的 ID。
func (s *Scheduler) rememberBatch(ids []string) {
	if len(ids) == 0 {
		s.lastBatch = nil
		return
	}
	s.lastBatch = append(s.lastBatch[:0], ids...)
}

// AcceptWaitTimeout 判断 wait 到期时是否重新进入 Planner。
//
// 对齐 group/scheduling.py:46-50 的 `accept_wait_timeout`：
// 群聊按当时生效的查看概率再抽一次签。
//
// 私聊恒为 true —— 对齐 private/scheduling.py 的默认实现
// （`MessageTurnScheduler.accept_wait_timeout` 返回 True，
//
//	私聊不覆盖它）。
//
// **这一条与 AGENTS.md 第 11 条「wait 到期后必须继续思考」有张力。**
// 参考实现的选择是群聊抽签、私聊必醒。我们照抄它：
// 群聊里 talk_value 低时，等到期确实可能「等完了也不看」，
// 那正是参考实现想要的「低频群别老是自己找话说」。
func (s *Scheduler) AcceptWaitTimeout(frequency float64) bool {
	if !s.isGroup {
		return true
	}
	_, accepted := SampleView(frequency, s.rng)
	return accepted
}
