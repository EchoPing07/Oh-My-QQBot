package agent

// 连续 wait 提醒。
//
// 对应参考实现 src/maisaka/mode_policy.py:21 的
// build_consecutive_wait_reminders。
//
// 背景：参考实现**没有**「连续 wait 到 N 次就强制结束」这种机制。
// runtime.py:1685 的注释写得很清楚：「增加连续等待计数，但绝不强制停止」。
// 它做的是连续 3 次之后，在每轮 Planner 请求尾部追加一句提醒，
// 让模型自己决定「延长等待」还是「结束本轮」，直到别的操作把计数清零。

// waitReminderThreshold 是开始追加提醒的连续 wait 次数。
//
// 3 这个数字逐字来自参考实现 mode_policy.py:24 的
// `if consecutive_wait_count < 3: return []`。不要改成 2 或 5 ——
// 它对应的语义是「已经明显在等了，该提醒一下」。
const waitReminderThreshold = 3

// buildTailUserMessages 拼出本轮要追加在「当前时间」之后的提醒。
//
// 返回 nil 表示不追加。参考实现返回空 list，Go 侧 nil 切片自然不追加，
// 两者等价但 nil 省一次分配。
func (l *Loop) buildTailUserMessages(st *State) []string {
	if st == nil || st.ConsecutiveWaits() < waitReminderThreshold {
		return nil
	}
	text := l.prompts.WaitReminderPrompt()
	if text == "" {
		// 模板缺失时静默跳过：这是一条软提醒，拿不到就不加。
		// 加一句「（提示词缺失）」反而会污染上下文。
		return nil
	}
	return []string{text}
}
