package gate

// 思考轮数记账：轮次额度与欠债。
//
// 对应参考实现 refs/MaiBot/src/maisaka/scenes/group/scheduling.py:96-115。
//
// 这套机制替代了我们原来的「空闲退避」（1.3.12 的 idle_backoff.py，
// 在 1.4.8 已被上游整文件删除）。区别在于：
//
//   - 空闲退避：连续几次想完不说话 → 把下次检查推后（时间维度）
//   - 轮次欠债：一次思考用了超过额度的轮数 → 下一批该抽中的机会被抵扣（机会维度）
//
// 后者的好处是它不凭空制造延迟，只在「这一轮想太久了」时
// 让下一批少看一次 —— 语义上更贴「低频群不该连续霸屏」。

const (
	// MaxInternalRounds 是单次思考的内部轮次上限。
	// 对齐 refs/MaiBot/src/maisaka/turn_trigger/scheduler.py:14。
	MaxInternalRounds = 16

	// LowFrequencyRoundLimit 是低频群的轮次上限。
	// 对齐 refs/MaiBot/src/maisaka/scenes/group/scheduling.py:19。
	LowFrequencyRoundLimit = 8

	// lowFrequencyThreshold 是「算低频」的分界。
	// 对齐 scheduling.py:104 的 `frequency < 0.5`。
	lowFrequencyThreshold = 0.5
)

// RoundBudget 记录一个逻辑回合内的轮数消耗与欠债。
//
// 只在群聊使用：私聊的 record_reply / record_cycle_result 在参考实现里
// 都是空实现（private/scheduling.py:17-24）。
type RoundBudget struct {
	completed int
	allowance int
	debt      int

	// turnID 是本轮额度的「逻辑回合 ID」。
	//
	// 对齐参考 scheduling.py:99-104：
	//
	//	if logical_turn_id != self._logical_turn_id:   # ← 只在换了逻辑回合时才重算
	//	    self._logical_turn_id = logical_turn_id
	//	    self._completed_rounds = 0
	//	    self._round_allowance = ceil(frequency * MAX_INTERNAL_ROUNDS)
	//	return self._completed_rounds                   # ← 否则沿用已用轮数
	//
	// 为什么需要它：`think()` 是循环（runtime.go:793-921），
	// `CycleEndReplied` 后如果还有 pending 会 `continue` 再进一轮。
	// 如果每轮都重算额度，`completed` 每次被清零 →
	// 「completed > allowance」永远不成立 → 欠债永远积不起来 →
	// 「想太久 → 下批少看一次」这个约束形同不存在。
	// 参考用 logical_turn_id 区分「同一回合内继续」与「新回合」，
	// 我们这里保留同一个概念，让调用方传进来。
	turnID string
}

// StartTurnWithID 开启/延续一个逻辑回合，按当前频率重算额度。
//
// **只在 turnID 与上一次不同时重算**（对齐 scheduling.py:99-105）：
//
//	if logical_turn_id != self._logical_turn_id:
//	    frequency = min(1.0, ...)
//	    self._logical_turn_id = logical_turn_id
//	    self._completed_rounds = 0
//	    self._round_allowance = ceil(frequency * MAX_INTERNAL_ROUNDS)
//	return self._completed_rounds
//
// turnID 相同表示「同一逻辑回合内再次进入 Planner」，
// `completed` 与 `allowance` 原样保留 —— 这样超额轮数才能累积成欠债。
//
// 为什么要这个区分：`think()` 是循环（agent/runtime.go:793-921），
// `CycleEndReplied` 之后若还有 pending 会 `continue` 再进一轮。
// 每轮都重算额度的话 `completed` 每次被清零，
// 「completed > allowance」永远不成立，欠债永远积不起来 ——
// 「想太久 → 下一批少看一次」这个约束就不存在了。
//
// 调用方应传**稳定的逻辑回合 ID**：同一回合内多次调用传同一个值，
// 换了回合才换值。参考实现由 `reasoning_engine.py:1066-1067` 的
// `turn_start_context.logical_turn_id` 提供，「回复后继续接新消息」时
// 沿用同一个 id（`:897` 的 `continuation_logical_turn_id`）。
//
// 空 turnID 视为「每次都算新回合」（宁可多清一次，也不要因误传空串而不清）。
func (b *RoundBudget) StartTurnWithID(turnID string, frequency float64) {
	if turnID != "" && turnID == b.turnID {
		// 同一逻辑回合：额度与已用轮数都不动。
		return
	}
	b.turnID = turnID
	f := minFloat(1.0, frequency)
	b.completed = 0
	// ceil(f * MAX_INTERNAL_ROUNDS)，对齐 scheduling.py:103。
	b.allowance = int(ceilFloat(f * MaxInternalRounds))
}

// StartTurn 是「没有逻辑回合 ID」时的兼容入口。
//
// Deprecated: 每次调用都会当成新回合（`completed` 清零）。
// 同一逻辑回合内多次进 Planner（`think()` 的 `continue` 路径）
// 会让欠债永远积不起来 —— 正是 docs/align/04-gate-chat.md §3.18 记的缺陷。
//
// 保留它只是为了不打断还没改的调用点（internal/agent/runtime.go:820）。
// **调用方应改用 StartTurnWithID 传稳定的逻辑回合 ID**（参考
// `scheduling.py:99-104`）：一个回合内（含 `CycleEndReplied` 后的 continue）
// 用同一个 id，`onWaitFired` / `onDebounceFired` 之后进 think 才换新 id。
//
// TODO(config): 无需配置项；这是调用约定问题，改的是 runtime.go 的
// StartTurn 调用点（不在 chat/gate 的写作用域内）。
func (b *RoundBudget) StartTurn(frequency float64) {
	b.StartTurnWithID("", frequency)
}

// LogicalTurnID 返回当前逻辑回合 ID（测试与日志用）。
func (b *RoundBudget) LogicalTurnID() string { return b.turnID }

// RecordRun 记一次有效 Planner 运行。
//
// 对齐 scheduling.py:107-115：超过额度的部分转成欠债。
// 调用方必须先判断「这一次运行算不算数」（被中断/出错的不算）。
func (b *RoundBudget) RecordRun() {
	b.completed++
	if b.completed > b.allowance {
		b.debt++
	}
}

// TryPayDebt 在有欠债时抵扣一次，返回是否抵扣了。
//
// 对齐 scheduling.py:86-89：抽中且有欠债时，抵扣 1 次欠债
// 并**跳过本次查看** —— 也就是「本该看的那次被用来还债」。
func (b *RoundBudget) TryPayDebt() bool {
	if b.debt <= 0 {
		return false
	}
	b.debt--
	return true
}

// AllowsTimedWakeup 表示是否允许定时器在没新消息时唤醒。
//
// 对齐 scheduling.py:37-39 的 `allows_timed_wakeup = (self._round_debt == 0)`。
// 欠债期间不许定时唤醒：否则「想太久 → 欠债」会被「等下再看」
// 立刻绕过，欠债机制等于不存在。
func (b *RoundBudget) AllowsTimedWakeup() bool { return b.debt == 0 }

// MaxRounds 返回本次思考的内部轮次上限。
//
// 对齐 scheduling.py:104：`LOW_FREQUENCY_ROUND_LIMIT if frequency < 0.5 else MAX_INTERNAL_ROUNDS`。
func (b *RoundBudget) MaxRounds(frequency float64) int {
	if minFloat(1.0, frequency) < lowFrequencyThreshold {
		return LowFrequencyRoundLimit
	}
	return MaxInternalRounds
}

// Debt 返回当前欠债数（测试与日志用）。
func (b *RoundBudget) Debt() int { return b.debt }

// Completed 返回本回合已完成轮数（测试与日志用）。
func (b *RoundBudget) Completed() int { return b.completed }

// Allowance 返回本回合额度（测试与日志用）。
func (b *RoundBudget) Allowance() int { return b.allowance }

// ceilFloat 是 math.Ceil 的薄封装，避免为一处调用引入整个 math 导入面。
func ceilFloat(v float64) float64 {
	i := float64(int64(v))
	if v > i {
		return i + 1
	}
	return i
}
