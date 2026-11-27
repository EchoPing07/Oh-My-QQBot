package app

// 本文件覆盖 §3.5（保留期每轮重读配置 + 记忆裁剪接线）与
// §3.6（用量记录：失败调用也入库、cache 价格、session_id 可写）。
//
// 只测 app 层自己的逻辑：store 层的列语义在 internal/store/integrity_test.go
// 里已经守过，这里守的是「接线是否正确」。

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/llm"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// usageTestEnv 造一个只含 cfg + db 的最小环境（默认模型 test-model）。
func usageTestEnv(t *testing.T) (*config.Store, *store.DB) {
	t.Helper()
	return usageTestEnvWithModel(t, config.ModelConfig{
		Name: "test-model", ModelIdentifier: "test-model", Provider: "test",
		// 价格刻意取整，方便断言。
		PriceIn:  100,
		PriceOut: 200,
	})
}

// usageTestEnvWithModel 同上，但允许指定模型（价格/缓存价各不相同）。
func usageTestEnvWithModel(t *testing.T, model config.ModelConfig) (*config.Store, *store.DB) {
	t.Helper()
	if err := logx.Init(logx.Options{Level: logx.LevelError, Console: false}); err != nil {
		t.Fatalf("初始化日志失败: %v", err)
	}

	cfg := config.Default()
	cfg.LLM.Providers = []config.ProviderConfig{{
		Name: "test", BaseURL: "http://127.0.0.1:1", APIKey: "sk-test",
	}}
	cfg.LLM.Models = []config.ModelConfig{model}

	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	return config.Wrap(cfg), db
}

// TestUsageRecorderRecordsFailure 是 §3.6 的核心回归：
// 失败调用必须产生一条记录，否则成功率永远算不出来。
//
// 旧实现 handle() 开头就是 `if err != nil || resp == nil { return }`，
// 于是「模型总是 400」在界面上看不出来（永远是 100% 成功），
// 只能翻终端日志。
func TestUsageRecorderRecordsFailure(t *testing.T) {
	cfg, db := usageTestEnv(t)
	rec := newUsageRecorder(db, cfg)

	rec.handle("planner", nil, errors.New("llm: 服务端返回错误 400 Bad Request"))

	sum, err := db.Usage().Summary(t.Context(), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("Summary 失败: %v", err)
	}
	if sum.Calls != 1 {
		t.Fatalf("失败调用没有入库：Calls = %d，期望 1", sum.Calls)
	}
	if sum.Failures != 1 || sum.Successes != 0 {
		t.Errorf("Successes/Failures = %d/%d，期望 0/1", sum.Successes, sum.Failures)
	}

	// 失败原因必须留在明细里，否则界面上只有「失败了 N 次」一个数字。
	fails, err := db.Usage().RecentFailures(t.Context(), 10)
	if err != nil {
		t.Fatalf("RecentFailures 失败: %v", err)
	}
	if len(fails) != 1 {
		t.Fatalf("失败明细 = %d 条，期望 1", len(fails))
	}
	if !strings.Contains(fails[0].Error, "400") {
		t.Errorf("失败原因丢了: %q", fails[0].Error)
	}
}

// TestUsageRecorderRecordsSuccessWithCache 守：
// 成功调用的 cache 命中 token 落库，cost 按价格算出来。
func TestUsageRecorderRecordsSuccessWithCache(t *testing.T) {
	cfg, db := usageTestEnv(t)
	rec := newUsageRecorder(db, cfg)

	rec.handle("planner", &llm.Response{
		Model: "test-model",
		Usage: llm.Usage{
			PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500,
			CacheHitTokens: 400, CachedTokens: 400,
		},
		Duration: 1200 * time.Millisecond,
	}, nil)

	sum, err := db.Usage().Summary(t.Context(), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("Summary 失败: %v", err)
	}
	if sum.Calls != 1 || sum.Successes != 1 {
		t.Errorf("Calls/Successes = %d/%d，期望 1/1", sum.Calls, sum.Successes)
	}
	if sum.PromptCacheHitTokens != 400 {
		t.Errorf("cache 命中 token = %d，期望 400", sum.PromptCacheHitTokens)
	}

	// 花费：未命中输入 600 × 100/M + 缓存 400 × 50/M + 输出 500 × 200/M
	//     = 0.06 + 0.02 + 0.1 = 0.18
	//
	// 关键点：没配 cache_price_in 时按 PriceIn 的**一半**算。
	// 旧实现 cachePriceIn 恒传 0，CostCalculator 会退回 priceIn，
	// 结果是 0.06+0.04+0.1 = 0.20 —— 缓存一分钱都没省。
	// 0.18 vs 0.20 就是这个修复的可观测差值。
	wantCost := 0.18
	if diff := sum.Cost - wantCost; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("Cost = %v，期望 %v（未配缓存价时按半价而非全价）", sum.Cost, wantCost)
	}
}

// TestUsageRecorderFallsBackToCachedTokens 守 cacheHitTokens 的兜底：
// 只填了旧字段 CachedTokens 的路径（流式与非流式共用结构体）。
//
// 只读新字段会让流式调用的缓存命中量恒为 0，而它不报错 ——
// 表现是「缓存统计在真实流量下永远是 0」。
func TestUsageRecorderFallsBackToCachedTokens(t *testing.T) {
	cfg, db := usageTestEnv(t)
	rec := newUsageRecorder(db, cfg)

	rec.handle("planner", &llm.Response{
		Model: "test-model",
		Usage: llm.Usage{
			PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110,
			// 只填旧字段。
			CachedTokens: 60,
		},
	}, nil)

	sum, err := db.Usage().Summary(t.Context(), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("Summary 失败: %v", err)
	}
	if sum.PromptCacheHitTokens != 60 {
		t.Errorf("cache 命中 token = %d，期望 60（CachedTokens 兜底没生效）",
			sum.PromptCacheHitTokens)
	}
}

// TestUsageRecorderUnknownModelCostsZero 守：模型被改名/删除后
// 仍然记录 token（调用确实发生了），只是花费记 0 而不是报错。
func TestUsageRecorderUnknownModelCostsZero(t *testing.T) {
	cfg, db := usageTestEnv(t)
	rec := newUsageRecorder(db, cfg)

	rec.handle("planner", &llm.Response{
		Model: "已经删掉的模型",
		Usage: llm.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}, nil)

	sum, err := db.Usage().Summary(t.Context(), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("Summary 失败: %v", err)
	}
	if sum.Calls != 1 {
		t.Errorf("Calls = %d，期望 1", sum.Calls)
	}
	if sum.TotalTokens != 15 {
		t.Errorf("TotalTokens = %d，期望 15（查不到模型也要记 token）", sum.TotalTokens)
	}
	if sum.Cost != 0 {
		t.Errorf("Cost = %v，期望 0", sum.Cost)
	}
}

// TestUsageRecorderSessionIDIsWritable 守 §3.6 的 SessionID 修复：
// 旧实现 UsageRecord.SessionID 恒为空（调用方不传，store 也不要求）。
// 现在通过 SetSession 可写。
func TestUsageRecorderSessionIDIsWritable(t *testing.T) {
	cfg, db := usageTestEnv(t)
	rec := newUsageRecorder(db, cfg)

	rec.SetSession("group-123")
	rec.handle("planner", &llm.Response{
		Model: "test-model", Usage: llm.Usage{TotalTokens: 1},
	}, nil)

	// 会话结束后清掉，后续「不属于任何会话」的调用不该被错记。
	rec.SetSession("")
	rec.handle("utils", &llm.Response{
		Model: "test-model", Usage: llm.Usage{TotalTokens: 1},
	}, nil)

	rows, err := db.SQL().QueryContext(t.Context(),
		`SELECT task, session_id FROM llm_usage ORDER BY id`)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	defer rows.Close()

	got := map[string]string{}
	for rows.Next() {
		var task, sid string
		if err := rows.Scan(&task, &sid); err != nil {
			t.Fatalf("扫描失败: %v", err)
		}
		got[task] = sid
	}
	if got["planner"] != "group-123" {
		t.Errorf("planner 的 session_id = %q，期望 group-123", got["planner"])
	}
	if got["utils"] != "" {
		t.Errorf("清空之后的调用 session_id 应为空，实际 %q", got["utils"])
	}
}

// TestUsageRecorderNilResponseWithNoError 守：上游返回 (nil, nil) 时
// 也要留一条失败记录而不是 panic。
//
// 这不是假想情况：流式请求被提前关闭时，客户端可能既没有错误也没有响应体。
func TestUsageRecorderNilResponseWithNoError(t *testing.T) {
	cfg, db := usageTestEnv(t)
	rec := newUsageRecorder(db, cfg)

	rec.handle("planner", nil, nil)

	sum, err := db.Usage().Summary(t.Context(), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("Summary 失败: %v", err)
	}
	if sum.Calls != 1 || sum.Failures != 1 {
		t.Errorf("Calls/Failures = %d/%d，期望 1/1", sum.Calls, sum.Failures)
	}
}

// TestClipErrorTruncatesByRune 守：错误文本按 rune 截断，
// 不能把中文劈成半个 UTF-8（AGENTS 第 21 条）。
func TestClipErrorTruncatesByRune(t *testing.T) {
	// 短文本原样返回。
	if got := clipError("短错误"); got != "短错误" {
		t.Errorf("短文本被改动: %q", got)
	}

	// 超长中文文本：截断后必须是合法 UTF-8。
	long := strings.Repeat("这是一个很长的错误原因", 200)
	got := clipError(long)
	if len([]rune(got)) > maxUsageErrorChars+1 {
		t.Errorf("截断后仍有 %d 个字符，上限 %d", len([]rune(got)), maxUsageErrorChars)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("截断标记缺失: %q", got[len(got)-10:])
	}
	// 合法 UTF-8 的判据：转回 rune 再转回 string 应该等值。
	if string([]rune(got)) != got {
		t.Error("截断产生了非法 UTF-8")
	}
}

// TestCachePriceInPrefersConfigured 守 cost 的缓存价取值顺序：
//   - 配了 cache_price_in（非 0）→ 用它；
//   - 配了 0（语义「缓存命中免费」）→ 原样返回 0，由 cost 单独处理；
//   - 没配（nil）→ 退回 PriceIn 的一半。
//
// 这个兜底是有意的：config 里不填 cache_price_in 的用户占绝大多数，
// 退回全价会让「缓存到底省了多少」永远看不出来。
func TestCachePriceInPrefersConfigured(t *testing.T) {
	ptr := func(v float64) *float64 { return &v }

	// 显式配置：原样返回。
	m := &config.ModelConfig{PriceIn: 100, CachePriceIn: ptr(10)}
	if got := cachePriceIn(m); got != 10 {
		t.Errorf("配了 cache_price_in=10 时 = %v，期望 10", got)
	}

	// 显式配 0：原样返回 0（由 cost 走「剔除命中量」的分支）。
	m0 := &config.ModelConfig{PriceIn: 100, CachePriceIn: ptr(0)}
	if got := cachePriceIn(m0); got != 0 {
		t.Errorf("配了 cache_price_in=0 时 = %v，期望 0", got)
	}

	// 没配：退回 PriceIn 的一半。
	unset := &config.ModelConfig{PriceIn: 100}
	if got := cachePriceIn(unset); got != 50 {
		t.Errorf("未配置时 = %v，期望 50（PriceIn 的一半）", got)
	}

	// PriceIn 为 0（免费/未配价格）：不能算出负价或 NaN。
	free := &config.ModelConfig{PriceIn: 0}
	if got := cachePriceIn(free); got != 0 {
		t.Errorf("PriceIn=0 时 = %v，期望 0", got)
	}
}

// TestCachePriceInZeroMeansFree 守参考实现的语义：
// `cache_price_in = 0` 表示「缓存命中免费」（model_configs.py:285-293）。
//
// 不能直接把 0 传给 CostCalculator —— 它对 cachePrice <= 0 的兜底是
// 「退回 priceIn」，免费会被算成全价。cost 的正确做法是把命中量
// 从计费口径里剔掉，这里用真实的 usageRecorder 验证那条分支。
func TestCachePriceInZeroMeansFree(t *testing.T) {
	zero := 0.0
	cfg, db := usageTestEnvWithModel(t, config.ModelConfig{
		Name: "free-cache", ModelIdentifier: "free-cache", Provider: "test",
		PriceIn: 100, PriceOut: 200,
		CachePriceIn: &zero,
	})
	rec := newUsageRecorder(db, cfg)

	// 1000 输入里 400 命中（免费）、输出 500。
	rec.handle("planner", &llm.Response{
		Model: "free-cache",
		Usage: llm.Usage{
			PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500,
			CacheHitTokens: 400, CachedTokens: 400,
		},
	}, nil)

	sum, err := db.Usage().Summary(t.Context(), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("Summary 失败: %v", err)
	}
	// 未命中 600 × 100/M = 0.06；命中免费；输出 500 × 200/M = 0.1 → 0.16。
	//
	// 如果按「全价」算（旧行为）会是 0.06 + 0.04 + 0.1 = 0.20。
	wantCost := 0.16
	if diff := sum.Cost - wantCost; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("缓存免费时 Cost = %v，期望 %v（命中量必须不计费）", sum.Cost, wantCost)
	}
}

// ============ 保留期与记忆裁剪（§3.5 / §3.4 接线）============

// retentionTestEnv 造一个够 sweepRetention 跑起来的 App。
//
// 只填 sweepRetention 真正用到的字段（cfg / db / ctx / log），
// 不走 New()：那会连 QQ 驱动一起装配，测试里不需要也不能连。
func retentionTestEnv(t *testing.T, retentionDays int) (*App, *store.DB) {
	t.Helper()
	if err := logx.Init(logx.Options{Level: logx.LevelError, Console: false}); err != nil {
		t.Fatalf("初始化日志失败: %v", err)
	}

	cfg := config.Default()
	cfg.Database.RetentionDays = retentionDays

	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "retention.db"))
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	a := &App{
		cfg: config.Wrap(cfg),
		db:  db,
		ctx: t.Context(),
		log: logx.Get("app-test"),
	}
	return a, db
}

// TestSweepRetentionRereadsConfig 是 §3.5 的核心回归：
// 改 database.retention_days 之后，下一轮 sweep 必须按新值生效。
//
// 旧实现把 days 读进 startRetentionSweeper 的局部变量后被闭包捕获，
// 于是网页上把 90 改成 7 完全没反应 —— 保存成功、日志里也没有提示，
// 直到重启为止。
func TestSweepRetentionRereadsConfig(t *testing.T) {
	// 先用「不清理」启动。
	a, db := retentionTestEnv(t, 0)

	// 播一条 100 天前的消息 + 一条 100 天前的推理记录。
	oldSec := time.Now().AddDate(0, 0, -100).Unix()
	if _, err := db.SQL().ExecContext(t.Context(), `
		INSERT INTO messages (id, session_id, message_id, platform, user_id,
			user_name, group_id, group_name, is_group, is_at, is_mentioned,
			is_command, is_self, account_id, additional, ref_msg_idx,
			segments, plain_text, created_at, created_at_ms)
		VALUES ('old','s1','old','qq','u1','','','',0,0,0,0,0,'','{}','','[]','老消息',?,?)
	`, oldSec, oldSec*1000); err != nil {
		t.Fatalf("播消息失败: %v", err)
	}
	if err := db.Reasoning().Save(t.Context(), &store.ReasoningRecord{
		SessionID: "s1", Kind: "planner", CreatedAt: oldSec,
	}); err != nil {
		t.Fatalf("播推理记录失败: %v", err)
	}

	// retention_days = 0 → 一条都不该动。
	a.sweepRetention()
	if n, _ := db.Messages().Count(t.Context()); n != 1 {
		t.Fatalf("days=0 时消息被删了：剩 %d 条，期望 1", n)
	}

	// 改成 7 天（模拟用户在网页上改配置，不重启）。
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Database.RetentionDays = 7
		return nil
	}); err != nil {
		t.Fatalf("改配置失败: %v", err)
	}

	// 下一轮 sweep 必须按新值清理。
	a.sweepRetention()

	if n, err := db.Messages().Count(t.Context()); err != nil {
		t.Fatalf("统计失败: %v", err)
	} else if n != 0 {
		t.Errorf("改配置后旧消息仍在：剩 %d 条，期望 0（改了 retention_days 没生效）", n)
	}
	if left, err := db.Reasoning().ListBySession(t.Context(), "s1", 10); err != nil {
		t.Fatalf("查推理失败: %v", err)
	} else if len(left) != 0 {
		t.Errorf("改配置后旧推理记录仍在：剩 %d 条，期望 0", len(left))
	}
}

// TestSweepRetentionSkipsCleanupButStillPrunesSummaries 守：
// retention_days = 0 时**跳过按天清理**，但摘要裁剪仍然执行。
//
// 两者是正交策略：「保留多少天」与「每个会话留几条摘要」。
// 把摘要也挂到天数上会让「永久保留数据」的用户永远不裁剪摘要，
// 而摘要膨胀与天数无关（一个话痨群一周就能攒几百条）。
func TestSweepRetentionSkipsCleanupButStillPrunesSummaries(t *testing.T) {
	a, db := retentionTestEnv(t, 0)

	// 播 summaryKeepCount+5 条摘要。
	total := summaryKeepCount + 5
	for i := 0; i < total; i++ {
		if err := db.Memory().SaveSummary(t.Context(), &store.MemorySummary{
			SessionID: "s1", Summary: "摘要", CreatedAt: int64(1000 + i),
		}); err != nil {
			t.Fatalf("播摘要失败: %v", err)
		}
	}

	a.sweepRetention()

	n, err := db.Memory().CountSummaries(t.Context())
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if n != summaryKeepCount {
		t.Errorf("days=0 时摘要剩 %d 条，期望 %d（摘要裁剪不该跟着 retention_days 停）",
			n, summaryKeepCount)
	}
	// FTS 必须同步，不能留孤儿。
	if orphans, err := db.Memory().CountOrphanFTS(t.Context()); err != nil {
		t.Fatalf("统计孤儿失败: %v", err)
	} else if orphans != 0 {
		t.Errorf("memory_fts 里有 %d 条孤儿，期望 0", orphans)
	}
}

// TestSummaryKeepCountIsTen 守常量值本身：改它必须是有意识的动作。
func TestSummaryKeepCountIsTen(t *testing.T) {
	if summaryKeepCount != 10 {
		t.Errorf("summaryKeepCount = %d，期望 10（对齐参考实现 mid_term_memory_lenth 默认值）",
			summaryKeepCount)
	}
}
