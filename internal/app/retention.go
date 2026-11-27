package app

import (
	"context"
	"time"
)

// 保留期清理与记忆裁剪。
//
// 只增不减的表需要定期收缩：
//   - reasoning_records：每轮 Planner 请求与响应，单条上限 64KB
//   - messages：聊天记录本体
//   - memory_summaries：聊天回想（见下方 summaryKeepCount）
//
// 不清理的后果不是「慢慢变慢」而是「某天突然写不进去」：
// 一个活跃群跑几个月，推理记录能到几 GB，而 SQLite 单文件
// 到几十 GB 之后 VACUUM 与索引重建都会变得不可行。
//
// 策略：启动时跑一次，之后每 6 小时跑一次。
// 不在这里做 VACUUM —— 它要独占整个库且耗时与文件大小成正比，
// 放后台定时任务里只会和正常收发抢锁。

const retentionSweepInterval = 6 * time.Hour

// summaryKeepCount 是每个会话保留的聊天回想条数。
//
// 硬编码而不做成配置项：config 包的字段清单不在本轮改动范围内，
// 而且这个值的语义很稳定 —— 参考实现 1.3.12 用 mid_term_memory_lenth
// 默认 10 来裁剪中期记忆（1.4.8 改成常驻摘要后历史里只保留最新一份，
// 见 context/compaction.py 与 reasoning_engine.py:1464-1467）。
// 我们保留 10 条是为了让向量检索还有历史可查，与参考实现的默认值一致。
//
// 如果以后要开放给用户改，加一个 config 字段并把这里换成读取即可；
// 但**不要**在没有配置项的情况下把它做成启动参数或环境变量，
// 那会变成第二个配置来源（AGENTS 第 50 条：配置项写了就要接线，
// 反过来，没接线的旋钮比没有更糟）。
const summaryKeepCount = 10

// startRetentionSweeper 启动保留期清理协程。
//
// 与旧实现的关键区别：**每一轮都重新读配置**，不再在启动时把
// days 读进局部变量然后被闭包捕获。
//
// 旧实现的后果是 document 里记的那条「database.retention_days 改了没反应」：
// 用户在网页上把 90 改成 7，界面上保存成功、日志里也没有任何提示，
// 但实际清理范围永远是启动时的那个值，直到重启为止。
//
// 参考实现是每次读配置的（LearningItem 的 use/learn 每轮都读，
// official_configs.py:4070；日志保留天数在热重载时推给 handler，
// logger.py:958-965）。我们这里保持「每轮重读」的同一口径。
//
// 配置为 0（或负数）时的语义是「暂停清理」而不是「删全部」：
// 协程继续跑，每轮判到 <= 0 就跳过这一轮。这样用户把 0 改成 7
// 之后下一轮就生效，不需要重启 —— 而旧实现是直接 return，
// 协程根本没启动，改配置只能重启。
func (a *App) startRetentionSweeper() {
	if a.cfg.Get().Database.RetentionDays <= 0 {
		a.log.Info("数据保留期清理当前关闭",
			"提示", "把 database.retention_days 设为正数后，下一轮清理（最迟 6 小时）自动生效，无需重启")
	}

	a.wg.Add(1)
	go func() {
		defer a.wg.Done()

		ticker := time.NewTicker(retentionSweepInterval)
		defer ticker.Stop()

		// 启动时先跑一次：可能是停了很久之后才重启的。
		a.sweepRetention()

		for {
			select {
			case <-a.ctx.Done():
				return
			case <-ticker.C:
				a.sweepRetention()
			}
		}
	}()
}

// sweepRetention 清理一次超出保留期的数据，并裁剪记忆摘要。
//
// 每轮重新读 cfg，见 startRetentionSweeper 的说明。
//
// days <= 0 直接跳过清理（但**仍然裁剪摘要**）：
// AddDate(0,0,-0) 得到的是「现在」，那样会把今天之前的所有数据全删掉 ——
// 一个参数越界就清库，必须在入口挡住，不能依赖调用方自觉（AGENTS 第 60 条）。
//
// 摘要裁剪不受 retention_days 控制：它按「每会话保留 N 条」,
// 与「保留多少天」是两个正交的策略。把摘要也挂到天数上会让
// 「retention_days = 0（永久保留）」变成「摘要永不裁剪」，
// 而摘要膨胀恰恰与天数无关 —— 一个话痨群一周就能攒几百条。
func (a *App) sweepRetention() {
	days := a.cfg.Get().Database.RetentionDays

	ctx, cancel := context.WithTimeout(a.ctx, 2*time.Minute)
	defer cancel()

	if days > 0 {
		cutoff := time.Now().AddDate(0, 0, -days)

		if n, err := a.db.Reasoning().Cleanup(ctx, cutoff.Unix()); err != nil {
			a.log.Warn("清理推理记录失败", "err", err)
		} else if n > 0 {
			a.log.Info("已清理过期推理记录", "count", n, "before", cutoff.Format(time.DateOnly))
		}

		if n, err := a.db.Messages().DeleteBefore(ctx, cutoff); err != nil {
			a.log.Warn("清理历史消息失败", "err", err)
		} else if n > 0 {
			a.log.Info("已清理过期消息", "count", n, "before", cutoff.Format(time.DateOnly))
		}
	}

	// 记忆摘要饱和裁剪：每个会话只留最近 summaryKeepCount 条，连 FTS 一起删。
	//
	// 为什么放在这里而不是 SaveSummary 之后：Save 是热路径（每轮对话
	// 裁切上下文时都可能写一条），在热路径上做窗口函数查询会拖慢每轮回复；
	// 而「多留几条旧摘要」对检索质量几乎没有影响（检索本来就是取最近 200 条）。
	// 放到 6 小时一次的清理里，成本可以忽略。
	if n, err := a.db.Memory().PruneSummaries(ctx, summaryKeepCount); err != nil {
		a.log.Warn("裁剪聊天回想失败", "err", err)
	} else if n > 0 {
		a.log.Info("已裁剪聊天回想", "count", n, "keep", summaryKeepCount)
	}
}
