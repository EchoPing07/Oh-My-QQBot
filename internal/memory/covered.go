package memory

// 本文件把 `covered_until` 这个原本只写不读的字段接上。
//
// 现状（改动前）：`Summarize` 写入 CoveredUntil（store.MemorySummary 的字段），
// `store.MemoryRepo.LastCoveredUntil` 定义好了却**生产零调用** ——
// 只有 store/memory_test.go 在用。也就是说「增量摘要」这件事看起来做了，
// 实际每轮都把同一批被裁切的消息从头总结一遍。
//
// 参考实现不用独立游标：它把上一次的摘要文本喂回去续写
// （context/compaction.py:196-207 `previous_summary`），天然增量。
// 我们的库里有 memory_summaries 表，游标是现成的一列，所以走游标路线：
//
//	参考：把上一个摘要的文本喂回提示词
//	我们：读上一个摘要覆盖到的时间点（covered_until），过滤掉已覆盖的消息
//	理由：我们只在裁切点生成摘要，消息之间有明确的时间顺序，用时间点判断
//	      「哪些已经总结过」比塞整份旧摘要更省 token，也不会让旧摘要的
//	      措辞污染新一轮（模型很会照抄上一轮的语气）。
//
// 注意 `covered_until` 是秒级（describeMessages 取 ReceivedAt.Unix()），
// 而 messages 表有毫秒列。同秒内的消息因此无法精确区分 ——
// 这里选择「宁可重复总结也不漏」：只过滤**严格早于**游标的整条消息，
// 同一秒的边界消息会再进一次摘要。这与学习游标的处理不同
// （那边用内部消息 ID 决胜），因为摘要的素材是按批次给的，
// 没有稳定的「上一轮最后一条」句柄。

import (
	"context"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// CoveredUntil 返回某会话已被聊天回想覆盖到的时间戳（Unix 秒）。
//
// 返回 0 表示「从未生成过回想」。这是 store.MemoryRepo.LastCoveredUntil
// 的包内包装：memory 包对外只暴露自己领域的概念，不让调用方先摸
// store.Memory() 再拼参数。
//
// 注意：`Summarize` 内部已经会调它做素材过滤（见 filterUncovered），
// 所以生产路径不需要额外调这个函数。它单独导出是为了：
//  1. 让调用方能判断「这个会话的回想是否已经追平最新消息」（比如 WebUI 展示）；
//  2. 让回归测试能直接断言游标真的在推进。
func (s *Summarizer) CoveredUntil(ctx context.Context, sessionID string) (int64, error) {
	if s == nil || s.store == nil {
		return 0, nil
	}
	return s.store.Memory().LastCoveredUntil(ctx, sessionID)
}

// filterUncovered 从一批候选消息里剔掉「已经被之前的回想覆盖过」的那些。
//
// covered 是游标（Unix 秒），<=0 表示没有游标（第一次摘要，全部保留）。
//
// 为什么按「严格小于」过滤而不是「小于等于」：
// 游标语义是「截至这个时刻的消息已经总结过」，但游标本身由
// describeMessages 取批次里最大的 ReceivedAt.Unix() 得到，
// 而同一秒里可能还有更晚的消息没进那一批。用「<=」会把它们永久排除；
// 用「<」则最多重复总结一次。摘要重复的代价是一次模型调用，
// 漏掉某条消息的代价是它永远进不了任何回想 —— 后者更严重
// （AGENTS 第 43 条：漏数据不是「差一点」，是功能不存在）。
func filterUncovered(msgs []*domain.Message, covered int64) []*domain.Message {
	if covered <= 0 || len(msgs) == 0 {
		return msgs
	}
	out := make([]*domain.Message, 0, len(msgs))
	for _, m := range msgs {
		if m == nil {
			continue
		}
		if m.ReceivedAt.Unix() < covered {
			continue
		}
		out = append(out, m)
	}
	return out
}
