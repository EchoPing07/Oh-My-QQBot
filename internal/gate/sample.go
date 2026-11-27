package gate

import "math/rand"

// 概率查看。
//
// 对应参考实现 refs/MaiBot/src/maisaka/scenes/group/scheduling.py:41-44：
//
//	@staticmethod
//	def _sample_view(frequency: float) -> Tuple[float, bool]:
//	    probability = min(1.0, frequency)
//	    return probability, random.random() < probability
//
// 这就是 1.4.8 群聊开口决策的**全部实质**：每批消息抽一次签，
// 命中率等于 talk_value。没有阈值折算、没有回归概率、没有保留比例。
//
// 我们原来的实现（frequency.go 的「攒够 ceil(1/f) 条才放行」）
// 与这个语义完全不同：talk_value=0.1 时它要求攒 10 条，
// 而参考实现是「每条消息有 10% 机会被看见」。前者在安静群里
// 表现为「永远不说话」，后者才是「偶尔插一句」。
//
// r 必须可注入：用 math/rand 全局源的话测试无法复现，
// 「抽签逻辑对不对」就变成不可验证的事。
func SampleView(frequency float64, r *rand.Rand) (probability float64, accepted bool) {
	probability = minFloat(1.0, frequency)
	if probability <= 0 {
		return 0, false
	}
	if probability >= 1 {
		return 1, true
	}
	return probability, r.Float64() < probability
}

func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}
