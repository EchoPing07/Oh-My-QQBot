package gate

// 静默间隔估算的测试。
//
// 对应参考 `src/maisaka/turn_trigger/view_frequency.py`。
// 两个函数都是纯函数，所以测试不需要伪造时间、不需要等 goroutine。
//
// 守的都是一类错：「预测出来的 deadline 太早或太晚」。
// 太早 → 刚说完话就又被自己唤醒（高频群变成自言自语）；
// 太晚 → 静默唤醒永不触发（等于这个功能不存在）。

import (
	"testing"
)

// TestMeanMessageIntervalBasic 守最基本的平均间隔。
func TestMeanMessageIntervalBasic(t *testing.T) {
	// 0s / 10s / 20s → 两个间隔，各 10 秒。
	got, ok := MeanMessageInterval([]int64{0, 10_000, 20_000})
	if !ok {
		t.Fatal("三个不同时刻应算出间隔")
	}
	if got != 10 {
		t.Errorf("平均间隔 = %v 秒，期望 10", got)
	}
}

// TestMeanMessageIntervalDedupes 守「同一时刻的多条消息不算一个间隔」。
//
// 不去重时的现象：一次防抖批次的消息时间戳可能完全相同
// （rebase 到同一毫秒），平均间隔被大量 0 稀释，
// deadline 立刻就到 —— 表现为「刚说完话就又被唤醒」。
func TestMeanMessageIntervalDedupes(t *testing.T) {
	// 五个时刻，但只有 0 与 10s 两个不同值。
	got, ok := MeanMessageInterval([]int64{0, 0, 0, 10_000, 10_000})
	if !ok {
		t.Fatal("应算出间隔")
	}
	if got != 10 {
		t.Errorf("平均间隔 = %v 秒，期望 10（去重后只算一个间隔，不是 2.5）", got)
	}
}

// TestMeanMessageIntervalSortsInput 守「输入不要求有序」。
//
// 消息列表可能被清理、补录打乱顺序；假设有序的话会算出负数间隔。
func TestMeanMessageIntervalSortsInput(t *testing.T) {
	got, ok := MeanMessageInterval([]int64{20_000, 0, 10_000})
	if !ok {
		t.Fatal("应算出间隔")
	}
	if got != 10 {
		t.Errorf("乱序输入的平均间隔 = %v 秒，期望 10", got)
	}
}

// TestMeanMessageIntervalInsufficient 守「不足两个时刻时 ok=false」。
func TestMeanMessageIntervalInsufficient(t *testing.T) {
	for _, input := range [][]int64{
		nil,
		{},
		{12345},
		{12345, 12345, 12345}, // 全是同一时刻
	} {
		if _, ok := MeanMessageInterval(input); ok {
			t.Errorf("输入 %v 不该算出间隔", input)
		}
	}
}

// TestPredictMessageIntervalAverages 守「两者都有时取均值」。
//
// 只用当前间隔的话，一次长静默会把预测越推越远，
// 最终静默唤醒永不触发。均值把上一轮的基线拉回来。
func TestPredictMessageIntervalAverages(t *testing.T) {
	got, ok := PredictMessageInterval(60, 30, true, true)
	if !ok {
		t.Fatal("两者都有应能预测")
	}
	if got != 45 {
		t.Errorf("预测间隔 = %v 秒，期望 45（(60+30)/2）", got)
	}
}

// TestPredictMessageIntervalSingleSide 守「只有一侧时用它」。
func TestPredictMessageIntervalSingleSide(t *testing.T) {
	if got, ok := PredictMessageInterval(60, 0, true, false); !ok || got != 60 {
		t.Errorf("只有当前时 = (%v, %v)，期望 (60, true)", got, ok)
	}
	if got, ok := PredictMessageInterval(0, 30, false, true); !ok || got != 30 {
		t.Errorf("只有上一轮时 = (%v, %v)，期望 (30, true)", got, ok)
	}
}

// TestPredictMessageIntervalNone 守「都没有时 ok=false」。
func TestPredictMessageIntervalNone(t *testing.T) {
	if _, ok := PredictMessageInterval(0, 0, false, false); ok {
		t.Error("都没有时不该预测")
	}
	// 标了 has 但值为 0 也不算（0 秒间隔没有意义）。
	if _, ok := PredictMessageInterval(0, 0, true, true); ok {
		t.Error("间隔为 0 时不该预测")
	}
}

// TestSilenceDeadlineFloor 守「间隔有下限」。
//
// 高频群里间隔可能只有 2 秒，deadline 立刻就到 ——
// 每轮思考结束都马上再抽一次签，机器人会变成自言自语。
func TestSilenceDeadlineFloor(t *testing.T) {
	if got := SilenceDeadline(2); got != minSilenceIntervalSeconds {
		t.Errorf("2 秒间隔的 deadline = %v，期望被抬到 %v", got, minSilenceIntervalSeconds)
	}
	// 正常间隔原样返回。
	if got := SilenceDeadline(120); got != 120 {
		t.Errorf("120 秒间隔的 deadline = %v，期望 120", got)
	}
	// 恰好等于下限时也原样返回。
	if got := SilenceDeadline(minSilenceIntervalSeconds); got != minSilenceIntervalSeconds {
		t.Errorf("等于下限时 = %v，期望原值", got)
	}
}

// TestSilencePipeline 端到端串一遍两个函数。
//
// 这条测的是「两个函数接起来」而不是各自正确 ——
// 各自都对但接错（比如把 has 参数传反）的情况，
// 单函数测试看不出来。
func TestSilencePipeline(t *testing.T) {
	// 上一轮上下文：每 40 秒一条。
	prev, ok := MeanMessageInterval([]int64{0, 40_000, 80_000})
	if !ok {
		t.Fatal("应算出上一轮间隔")
	}

	// 当前上下文：每 60 秒一条（话题慢下来了）。
	cur, ok := MeanMessageInterval([]int64{0, 60_000, 120_000})
	if !ok {
		t.Fatal("应算出当前间隔")
	}

	predicted, ok := PredictMessageInterval(cur, prev, true, true)
	if !ok {
		t.Fatal("应能预测")
	}
	if predicted != 50 {
		t.Errorf("预测 = %v 秒，期望 50（(40+60)/2）", predicted)
	}

	// 50 秒高于下限，原样生效。
	if got := SilenceDeadline(predicted); got != 50 {
		t.Errorf("deadline = %v，期望 50", got)
	}
}