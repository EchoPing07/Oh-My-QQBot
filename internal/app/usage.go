package app

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/llm"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// usageRecorder 把 LLM 调用统计写入数据库。
//
// 对应 MaiBot 的 model_task_usage_service + llm_cache_stats，
// 但只保留最核心的「谁、用了多少 token、花了多少钱、成没成」。
type usageRecorder struct {
	repo *store.UsageRepo
	cfg  *config.Store

	// mu 保护 sessionID。
	//
	// OnComplete 回调在多个 goroutine 里并发触发（每个会话的 Planner/Replyer
	// 各跑各的），而「当前会话」是一个 hint —— 它由 hub 在投递时设置。
	// 不加锁就是裸字段跨协程读写（AGENTS 第 68 条那类问题）。
	mu        sync.RWMutex
	sessionID string
}

func newUsageRecorder(db *store.DB, cfg *config.Store) *usageRecorder {
	return &usageRecorder{repo: db.Usage(), cfg: cfg}
}

// SetSession 记住「当前正在处理哪个会话」，供用量记录带上 session_id。
//
// **为什么用 setter 而不是加形参**（这一段解释了为什么不改调用方签名）：
//
// 调用方是 llm.Client.emit → Handler(task, resp, err)，而 Handler 的签名
// 定义在 internal/llm（`type Handler func(task string, resp *Response, err error)`），
// 本轮不在改动范围内；真正该传 session 的地方是 agent 的 Planner/Replyer
// 调用点，也不在本轮范围内。
//
// 所以退一步：store 层把 session_id 做成可写列（本来就是），
// app 层加这个可选 setter —— 谁有能力在投递时设置就设置，
// 没设置时记空串（与旧行为一致，统计不因此失真，只是少了会话维度）。
// 后续把 agent 的调用点接上时只需在投递处调一次 SetSession，
// 不需要改任何已有签名。
//
// 传空串表示「清掉当前会话」：会话跑完就该清，否则后续的
// 「探活 / 后台画像 / 学习」这些不属于任何会话的调用会被错记成上一个会话的。
func (u *usageRecorder) SetSession(sessionID string) {
	u.mu.Lock()
	u.sessionID = sessionID
	u.mu.Unlock()
}

// currentSession 读当前会话 hint。
func (u *usageRecorder) currentSession() string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.sessionID
}

// handle 是 llm.OnComplete 的回调。
//
// **失败调用也要入库**。旧实现是 `if err != nil || resp == nil { return }`，
// 于是「模型总是 400」「超时率多少」这类问题在界面上完全看不出来，
// 只能翻终端日志。参考实现把 request_count 与 failure_count 记在
// 同一张表里（model_task_usage_service.py:46,56），成功率才算得出来。
func (u *usageRecorder) handle(task string, resp *llm.Response, err error) {
	rec := &store.UsageRecord{
		Task:      task,
		SessionID: u.currentSession(),
		CreatedAt: time.Now(),
	}

	if err != nil {
		rec.Failed = true
		// 错误原文要留下：失败明细表里的 error 列是唯一能回答
		// 「为什么失败」的地方。截断一下，避免把几 KB 的响应体
		// 整段写进库（llm 的错误里可能带服务端返回的完整 body）。
		rec.Error = clipError(err.Error())
		if resp != nil {
			// 有些上游会返回 200 + 部分 usage 后才报错（例如流式被中断），
			// 这部分 token 是真实消耗过的，不能丢。
			rec.Model = resp.Model
			rec.PromptTokens = resp.Usage.PromptTokens
			rec.CompletionTokens = resp.Usage.CompletionTokens
			rec.TotalTokens = resp.Usage.TotalTokens
			rec.PromptCacheHitTokens = cacheHitTokens(resp)
			rec.DurationMS = resp.Duration.Milliseconds()
		}
		u.write(rec)
		return
	}
	if resp == nil {
		rec.Failed = true
		rec.Error = "llm: 返回了空响应且没有错误（上游异常）"
		u.write(rec)
		return
	}

	rec.Model = resp.Model
	rec.PromptTokens = resp.Usage.PromptTokens
	rec.CompletionTokens = resp.Usage.CompletionTokens
	rec.TotalTokens = resp.Usage.TotalTokens
	rec.PromptCacheHitTokens = cacheHitTokens(resp)
	rec.DurationMS = resp.Duration.Milliseconds()
	rec.Cost = u.cost(resp)
	u.write(rec)
}

// cacheHitTokens 取这次调用命中缓存的输入 token 数。
//
// 优先 CacheHitTokens（新口径，两种上游字段都认：cached_tokens 与
// DeepSeek 的 prompt_cache_hit_tokens），退回旧字段 CachedTokens。
//
// 这个兜底是必要的：llm.Usage 的两个字段由不同解析分支填充，
// 历史上只填 CachedTokens 的路径还存在（流式与非流式共用同一结构体）。
// 只读新字段会让流式调用的缓存命中量恒为 0，而它不报错 ——
// 表现是「缓存统计在真实流量下永远是 0」。
func cacheHitTokens(resp *llm.Response) int {
	if resp.Usage.CacheHitTokens > 0 {
		return resp.Usage.CacheHitTokens
	}
	return resp.Usage.CachedTokens
}

// cost 按模型价格算这次调用的花费。
//
// 三个关键点：
//
//  1. **cache 价格不再硬传 0**。旧代码是
//     `CostCalculator(..., PriceIn, PriceOut, 0)`，而 CostCalculator
//     对 cachePriceIn <= 0 的处理是「退回 priceIn」（llm/usage.go:11-14）——
//     于是缓存命中按**全价**计费，缓存一分钱都没省下来。
//
//  2. 现在读 `llm.models[].cache_price_in`（参考 model_configs.py:285-293）。
//     它是**指针**，因为「显式配 0」要表达「缓存命中免费」，与
//     「没配」（按 PriceIn 计）是两件事 —— 用 float64 的零值分不开。
//     配 0 时的处理见下面：把命中量从计费里剔掉，而不是让
//     CostCalculator 退回 PriceIn（那样免费会被算成全价）。
//
//  3. 没配时的兜底仍是 PriceIn 的一半，理由：主流服务商的缓存命中价
//     普遍落在输入价的 10%~50%（DeepSeek/Anthropic 约 10%、OpenAI 约 50%），
//     取一半是「宁可高估」的保守选择 —— 高估会让人去查配置，
//     低估会让人以为很便宜而一直用。
func (u *usageRecorder) cost(resp *llm.Response) float64 {
	model, mErr := u.cfg.Get().Model(resp.Model)
	if mErr != nil {
		// 查不到模型就记 0，不影响主流程：模型可能刚被改名/删除，
		// 而这次调用确实发生了，token 数仍然有价值。
		return 0
	}

	hit := cacheHitTokens(resp)

	// 显式配 `cache_price_in = 0` 表示「缓存命中免费」。
	//
	// 不能直接把 0 传给 CostCalculator：它对 cachePrice <= 0 的处理是
	// 「退回 priceIn」（llm/usage.go:17-19），免费会被算成全价。
	// 正确做法是把这部分 token 从计费口径里剔除。
	if model.CachePriceIn != nil && *model.CachePriceIn <= 0 {
		promptMinusHit := resp.Usage.PromptTokens - hit
		if promptMinusHit < 0 {
			promptMinusHit = 0
		}
		return llm.CostCalculator(promptMinusHit, resp.Usage.CompletionTokens, 0,
			model.PriceIn, model.PriceOut, 0)
	}

	return llm.CostCalculator(
		resp.Usage.PromptTokens,
		resp.Usage.CompletionTokens,
		hit,
		model.PriceIn,
		model.PriceOut,
		cachePriceIn(model),
	)
}

// cachePriceIn 取缓存命中的输入单价（调用前已排除「显式配 0」的情况）。
//
// 没配时用 PriceIn 的一半，见 cost 的第 3 点。
func cachePriceIn(m *config.ModelConfig) float64 {
	if m.CachePriceIn != nil {
		return *m.CachePriceIn
	}
	if m.PriceIn <= 0 {
		return 0
	}
	return m.PriceIn / 2
}

// maxUsageErrorChars 是失败原因落库的长度上限。
//
// llm 的错误里可能带服务端返回的完整响应体（有的中转站会回一整篇 HTML），
// 一段几百 KB 的文本会被反复读出来展示，而真正有用的只有前两百个字符左右。
const maxUsageErrorChars = 500

// clipError 截断错误文本，按 rune 退到合法边界。
//
// 不能按 byte 切：中文劈成半个 UTF-8 序列会让整行显示成乱码（AGENTS 第 21 条）。
func clipError(s string) string {
	r := []rune(s)
	if len(r) <= maxUsageErrorChars {
		return s
	}
	return strings.TrimSpace(string(r[:maxUsageErrorChars])) + "…"
}

// write 落库，失败只记日志不影响主流程。
//
// 用独立 context 而不是调用方的：OnComplete 是在请求结束时触发的，
// 而请求的 ctx 此时可能已经被取消（超时/打断正是我们最需要记录的情况）。
// 用调用方 ctx 会出现「恰恰是超时的那些调用，连失败记录都写不进去」。
func (u *usageRecorder) write(rec *store.UsageRecord) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := u.repo.Record(ctx, rec); err != nil {
		// 这里不能静默：用量写不进去意味着统计开始失真，
		// 而且「库挂了」这件事本身值得一条警告。
		logx.Get("app").Warn("写入用量记录失败", "err", err, "task", rec.Task)
	}
}
