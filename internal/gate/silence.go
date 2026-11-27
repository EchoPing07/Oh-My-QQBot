package gate

// 按群聊消息的实际接收时间估算静默查看间隔。
//
// 对应参考实现 `src/maisaka/turn_trigger/view_frequency.py`（全文约 24 行）
// 与 `scheduling.py:161-211` 的 `_arm_silence_check` / `_check_silence`。
//
// # 它解决什么问题
//
// 群聊「安静下来了」是一个信号：平时每 30 秒有人说话，现在 3 分钟没动静，
// 可能是话题断了、可能是等他接话。参考用它做**静默唤醒**：
// 按上下文里消息的平均间隔预测「下次该来消息的时刻」，
// 过了这个时刻还没有新消息，就主动抽一次签决定要不要看一眼。
//
// 没有它时，机器人只会被「新消息」驱动 —— 话题断了就永远不接，
// 而人类在群里遇到沉默会主动找话说。
//
// # 两个纯函数，都不含状态
//
// 参考把它们单独放一个文件、无任何依赖，正是为了让它们可独立验证。
// 我们也照做：`MeanMessageInterval` 与 `PredictMessageInterval` 不碰
// 任何 Timer/goroutine，测试不需要等待真实时间。
//
// # 我们只做了「预测」这一半
//
// 参考的 `_arm_silence_check` 在**六个条件**同时成立时才布防：
// 运行中、不在 Planner 轮内、允许定时唤醒、非 Focus 模式、非 think 态、
// 当前批次未调度、且频率不是静默。
// 然后起一个 asyncio task 睡到 deadline 再复查一遍。
//
// 我们**没有**实现那个定时器。理由：本项目已经有两条时间驱动的路径
// （wait 到期、防抖到期），再加第三条「静默布防」会让
// 「这一刻到底是谁在触发思考」变得不可追 —— 而这条链路的失败表现是
// 「机器人偶尔自己说话」，那是最难归因的一类现象。
//
// 所以这里只落地**可独立验证的那部分**（间隔估算 + 预测），
// 并在文档里写明它当前是「供 wait 决策使用的纯函数」，
// 而不是假装静默唤醒已经接通。

import "sort"

// MeanMessageInterval 按真实接收时间计算平均间隔（秒）。
//
// 逐字对齐参考 `mean_message_interval`：
//   - 先排序去重（同一时刻的多条消息不算一个间隔）；
//   - 少于两个不同时刻时返回 ok=false（一条消息算不出间隔）。
//
// 为什么必须去重：一次防抖批次里的消息可能时间戳完全相同
// （尤其 rebase 到同一秒之后），不去重会让平均间隔被大量 0 稀释，
// 预测出的 deadline 立刻就到 —— 表现是「刚说完话就又被自己唤醒」。
func MeanMessageInterval(receivedUnixMS []int64) (float64, bool) {
	if len(receivedUnixMS) < 2 {
		return 0, false
	}

	// 排序 + 去重。
	sorted := make([]int64, 0, len(receivedUnixMS))
	seen := make(map[int64]struct{}, len(receivedUnixMS))
	for _, ms := range receivedUnixMS {
		if _, dup := seen[ms]; dup {
			continue
		}
		seen[ms] = struct{}{}
		sorted = append(sorted, ms)
	}
	if len(sorted) < 2 {
		return 0, false
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	spanMS := sorted[len(sorted)-1] - sorted[0]
	if spanMS <= 0 {
		return 0, false
	}
	return float64(spanMS) / 1000.0 / float64(len(sorted)-1), true
}

// PredictMessageInterval 结合当前与上一轮的间隔预测下一次间隔（秒）。
//
// 逐字对齐参考 `predict_message_interval`：
//
//	两者都有 → 取均值
//	只有一个 → 用它
//	都没有   → ok=false（不足两条消息时不预测）
//
// 为什么取均值而不是只用当前：当前间隔可能恰好被一次长静默拉长，
// 只用它会让预测越来越保守（deadline 越推越远），
// 最终静默唤醒永不触发。均值把上一轮的基线拉回来。
func PredictMessageInterval(current, previous float64, hasCurrent, hasPrevious bool) (float64, bool) {
	var sum float64
	var n int
	if hasCurrent && current > 0 {
		sum += current
		n++
	}
	if hasPrevious && previous > 0 {
		sum += previous
		n++
	}
	if n == 0 {
		return 0, false
	}
	return sum / float64(n), true
}

// minSilenceIntervalSeconds 是「算作安静」的最短间隔。
//
// 为什么需要这条下限：高频群里消息间隔可能只有 2 秒，
// 那么「按平均间隔预测的下次消息时刻」也只在 2 秒后 ——
// 于是每轮思考结束都马上再抽一次签，机器人变成自言自语。
//
// 参考没有这条下限，因为它的 `_arm_silence_check` 同时被六个状态
// 条件挡住（运行中、非 Planner 轮内、允许定时唤醒、非 Focus、
// 非 think 态、频率非静默）。我们没有那套状态机，
// 所以把保护放在这里最直接。
const minSilenceIntervalSeconds = 30.0

// SilenceDeadline 返回「按预测间隔，多久算安静下来了」。
//
// 这是对参考 `deadline = received_at + interval` 的封装。
//
// **当前生产代码没有调用它**，这是有意的，见文件头的说明：
// 静默唤醒需要一套定时器 + 六个互斥状态，而本项目已有两条时间驱动
// 路径（wait 到期、防抖到期），再加第三条会让「这一刻是谁在触发思考」
// 不可追。所以这里落地的是**可独立验证的估算部分**，
// 一旦决定接定时器，调用点就在这里，不必再设计一遍间隔口径。
func SilenceDeadline(interval float64) float64 {
	if interval < minSilenceIntervalSeconds {
		return minSilenceIntervalSeconds
	}
	return interval
}