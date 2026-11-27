package gate

// 逻辑回合额度（docs/align/04-gate-chat.md §3.18）。
//
// 参考：refs/MaiBot/src/maisaka/scenes/group/scheduling.py:96-105
//
//	def start_planner_turn(self, logical_turn_id: str) -> int:
//	    self.close()
//	    self._in_planner_turn = True
//	    if logical_turn_id != self._logical_turn_id:
//	        frequency = min(1.0, self._runtime._get_effective_reply_frequency())
//	        self._logical_turn_id = logical_turn_id
//	        self._completed_rounds = 0
//	        self._round_allowance = ceil(frequency * MAX_INTERNAL_ROUNDS)
//	        ...
//	    return self._completed_rounds
//
// 旧实现的缺陷：每次进 think() 都调 StartTurn → completed=0，
// 于是 think 的 continue 路径（CycleEndReplied 后还有 pending）
// 会让「想太久 → 欠债」永远积不起来。

import "testing"

// TestRoundBudgetSameTurnKeepsCompleted 守「同一逻辑回合不重置已用轮数」。
//
// 这是 §3.18 的核心：同一回合内多次 StartTurnWithID 必须保留 completed，
// 否则欠债永远积不起来。
func TestRoundBudgetSameTurnKeepsCompleted(t *testing.T) {
	var b RoundBudget

	b.StartTurnWithID("turn-1", 0.07) // 额度 ceil(0.07*16) = 2
	if b.Allowance() != 2 {
		t.Fatalf("额度 = %d，期望 2", b.Allowance())
	}

	b.RecordRun()
	b.RecordRun()
	b.RecordRun() // 超 1 轮 → 欠 1
	if b.Debt() != 1 {
		t.Fatalf("欠债 = %d，期望 1", b.Debt())
	}
	if b.Completed() != 3 {
		t.Fatalf("已用轮数 = %d，期望 3", b.Completed())
	}

	// 同一回合内再次进入 Planner（think 的 continue 路径）。
	b.StartTurnWithID("turn-1", 0.07)

	if b.Completed() != 3 {
		t.Errorf("同一逻辑回合内 completed 被重置为 %d，期望仍为 3 —— "+
			"这正是「欠债永远积不起来」的根因", b.Completed())
	}
	if b.Allowance() != 2 {
		t.Errorf("同一逻辑回合内额度 = %d，期望仍为 2", b.Allowance())
	}
	if b.Debt() != 1 {
		t.Errorf("同一逻辑回合内欠债 = %d，期望仍为 1", b.Debt())
	}

	// 再记两轮，欠债应继续累积到 3。
	b.RecordRun()
	b.RecordRun()
	if b.Debt() != 3 {
		t.Errorf("同回合继续跑 2 轮后欠债 = %d，期望 3", b.Debt())
	}
}

// TestRoundBudgetNewTurnResets 守「换逻辑回合时重置已用轮数」。
//
// 与上一条成对：只测「同回合保留」不测「换回合重置」，
// 把 StartTurnWithID 写成完全空实现也能过。
func TestRoundBudgetNewTurnResets(t *testing.T) {
	var b RoundBudget

	b.StartTurnWithID("turn-1", 0.07)
	for i := 0; i < 3; i++ {
		b.RecordRun()
	}
	if b.Completed() != 3 {
		t.Fatalf("构造失败：completed = %d，期望 3", b.Completed())
	}

	b.StartTurnWithID("turn-2", 0.07)

	if b.Completed() != 0 {
		t.Errorf("换逻辑回合后 completed = %d，期望 0", b.Completed())
	}
	if b.LogicalTurnID() != "turn-2" {
		t.Errorf("逻辑回合 ID = %q，期望 %q", b.LogicalTurnID(), "turn-2")
	}
	// 欠债**不该**被新回合清零（参考的 _round_debt 也不在 start_planner_turn 里重置）。
	if b.Debt() != 1 {
		t.Errorf("换回合后欠债 = %d，期望仍为 1（欠债跨回合存在才有意义）", b.Debt())
	}
}

// TestRoundBudgetNewTurnRecomputesAllowance 守「换回合时按新频率重算额度」。
//
// 对齐 scheduling.py:100-103：frequency 是在**回合切换时**读的，
// 所以频率变了必须换回合才生效。
func TestRoundBudgetNewTurnRecomputesAllowance(t *testing.T) {
	var b RoundBudget

	b.StartTurnWithID("turn-1", 0.07) // ceil(1.12) = 2
	if b.Allowance() != 2 {
		t.Fatalf("额度 = %d，期望 2", b.Allowance())
	}

	// 同一回合内频率变了也不重算（参考只在回合切换时读 frequency）。
	b.StartTurnWithID("turn-1", 1.0)
	if b.Allowance() != 2 {
		t.Errorf("同一回合内额度 = %d，期望仍为 2", b.Allowance())
	}

	// 换回合后按新频率重算。
	b.StartTurnWithID("turn-2", 1.0)
	if b.Allowance() != MaxInternalRounds {
		t.Errorf("换回合后额度 = %d，期望 %d", b.Allowance(), MaxInternalRounds)
	}
}

// TestRoundBudgetEmptyTurnIDAlwaysResets 守「空 turnID 视为每次新回合」。
//
// 这是兼容入口的安全默认：还没接线的调用点传空串，
// 行为与改动前一致（每次都清），不会因为误传空串而「永远不清」。
func TestRoundBudgetEmptyTurnIDAlwaysResets(t *testing.T) {
	var b RoundBudget

	b.StartTurnWithID("", 0.07)
	b.RecordRun()
	b.RecordRun()
	b.RecordRun()
	if b.Completed() != 3 {
		t.Fatalf("构造失败：completed = %d", b.Completed())
	}

	b.StartTurnWithID("", 0.07)

	if b.Completed() != 0 {
		t.Errorf("空 turnID 应每次都算新回合，completed = %d，期望 0", b.Completed())
	}
}

// TestRoundBudgetDeprecatedStartTurnMatchesOldBehavior 守兼容入口不变。
//
// internal/agent/runtime.go:820 仍在调 StartTurn(freq)（该文件不在
// 本次写作用域内）。这条测试保证那个调用点的行为与改动前**逐位一致**：
// 每次调用都重置 completed。
func TestRoundBudgetDeprecatedStartTurnMatchesOldBehavior(t *testing.T) {
	var b RoundBudget

	b.StartTurn(0.07)
	if b.Allowance() != 2 {
		t.Errorf("额度 = %d，期望 2", b.Allowance())
	}
	for i := 0; i < 5; i++ {
		b.RecordRun()
	}
	if b.Debt() != 3 {
		t.Errorf("欠债 = %d，期望 3", b.Debt())
	}

	// 兼容入口每次重置（旧行为），所以连续调两次都以最后一次为准。
	b.StartTurn(0.07)
	if b.Completed() != 0 {
		t.Errorf("兼容入口应每次重置 completed，实际 %d", b.Completed())
	}
	// 但欠债不被清。
	if b.Debt() != 3 {
		t.Errorf("兼容入口不该清欠债，实际 %d", b.Debt())
	}
}

// TestRoundBudgetDebtSurvivesAcrossTurns 守欠债跨回合累积。
//
// 场景来自参考 README：频率 0.07 → 额度 2。
//   回合 1：想 5 轮 → 欠 3
//   下一批抽中 → CanPayDebt 抵 1 → 欠 2
//   回合 2：额度重新算 2，欠债仍然是 2
//   回合 2 又想 5 轮 → 欠 2 + 3 = 5
func TestRoundBudgetDebtSurvivesAcrossTurns(t *testing.T) {
	var b RoundBudget

	b.StartTurnWithID("turn-1", 0.07)
	for i := 0; i < 5; i++ {
		b.RecordRun()
	}
	if b.Debt() != 3 {
		t.Fatalf("回合 1 欠债 = %d，期望 3", b.Debt())
	}

	if !b.TryPayDebt() {
		t.Fatal("有欠债时 TryPayDebt 应返回 true")
	}
	if b.Debt() != 2 {
		t.Fatalf("抵债后欠债 = %d，期望 2", b.Debt())
	}

	b.StartTurnWithID("turn-2", 0.07)
	for i := 0; i < 5; i++ {
		b.RecordRun()
	}
	if b.Debt() != 5 {
		t.Errorf("回合 2 后欠债 = %d，期望 5（2 + 3）", b.Debt())
	}
}