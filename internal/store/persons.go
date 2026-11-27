package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// PersonRepo 负责用户信息读写。
type PersonRepo struct {
	db *DB
}

// Persons 返回用户仓库。
func (d *DB) Persons() *PersonRepo { return &PersonRepo{db: d} }

// Upsert 插入或更新一个用户。
func (r *PersonRepo) Upsert(ctx context.Context, p *domain.Person) error {
	_, err := r.db.sql.ExecContext(ctx, `
		INSERT INTO persons (platform, user_id, nickname, card_name, first_seen, last_seen)
		VALUES (?,?,?,?,?,?)
		ON CONFLICT(platform, user_id) DO UPDATE SET
			nickname  = CASE WHEN excluded.nickname  <> '' THEN excluded.nickname  ELSE persons.nickname  END,
			card_name = CASE WHEN excluded.card_name <> '' THEN excluded.card_name ELSE persons.card_name END,
			last_seen = excluded.last_seen
	`,
		p.Platform, p.UserID, p.Nickname, p.CardName,
		p.FirstSeen.Unix(), p.LastSeenAt.Unix(),
	)
	return err
}

// Get 按平台与用户 ID 查用户。
func (r *PersonRepo) Get(ctx context.Context, platform, userID string) (*domain.Person, error) {
	row := r.db.sql.QueryRowContext(ctx, `
		SELECT platform, user_id, nickname, card_name, first_seen, last_seen
		FROM persons WHERE platform = ? AND user_id = ?
	`, platform, userID)

	var p domain.Person
	var first, last int64
	err := row.Scan(&p.Platform, &p.UserID, &p.Nickname, &p.CardName, &first, &last)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	p.FirstSeen = time.Unix(first, 0)
	p.LastSeenAt = time.Unix(last, 0)
	return &p, nil
}

// Count 返回用户总数。
func (r *PersonRepo) Count(ctx context.Context) (int64, error) {
	var n int64
	err := r.db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM persons`).Scan(&n)
	return n, err
}

// UsageRepo 负责模型调用记录。
type UsageRepo struct {
	db *DB
}

// Usage 返回用量仓库。
func (d *DB) Usage() *UsageRepo { return &UsageRepo{db: d} }

// Record 记录一次模型调用。
//
// **失败调用也要记**：参考实现把 request_count 与 failure_count
// 记在同一张表里（model_task_usage_service.py:46,56），所以
// 「成功率」是算得出来的。我们此前在 app/usage.go 里
// `if err != nil { return }` 直接丢掉失败记录 —— 于是「模型总是 400」
// 这类故障只能靠翻终端日志发现，界面上永远是 100% 成功。
//
// 失败记录的特征：Success=false、token 与 cost 全 0、Error 非空。
// 聚合时 Calls 含失败（这样「总请求数」是对的），
// 成功/失败分别用 Successes / Failures 取。
func (r *UsageRepo) Record(ctx context.Context, u *UsageRecord) error {
	// 秒列与毫秒列一起写：秒列保留给旧查询兼容，毫秒列给统计过滤用。
	createdMS := u.CreatedAt.UnixMilli()
	_, err := r.db.sql.ExecContext(ctx, `
		INSERT INTO llm_usage (
			task, model, session_id, prompt_tokens, completion_tokens,
			total_tokens, cost, duration_ms, created_at, created_at_ms,
			success, prompt_cache_hit_tokens, error
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
	`,
		u.Task, u.Model, u.SessionID, u.PromptTokens, u.CompletionTokens,
		u.TotalTokens, u.Cost, u.DurationMS, u.CreatedAt.Unix(), createdMS,
		boolInt(!u.Failed), u.PromptCacheHitTokens, u.Error,
	)
	return err
}

// UsageRecord 是一条调用记录。
type UsageRecord struct {
	Task             string
	Model            string
	SessionID        string
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	// PromptCacheHitTokens 是命中上游 prompt 缓存的输入 token 数。
	//
	// 参考实现的 llm_usage 有三类 cache token 列（database_model.py:110-143），
	// 我们只留「命中」这一类：另外两类（cache 写入量）多数 OpenAI 兼容
	// 端点根本不返回，存下来永远是 0，属于「加了没人读」。
	PromptCacheHitTokens int
	Cost                 float64
	DurationMS           int64
	CreatedAt            time.Time
	// Failed 表示这次调用失败。
	//
	// 用「失败」而不是「成功」：Go 的 bool 零值是 false，
	// 字段叫 Success 时「忘了设置」等于「失败」，一堆正常记录会被误标。
	// 叫 Failed 时「忘了设置」等于「成功」，这才是安全的默认。
	// reasoning_records 的 ok/Failed 也是同一个理由（AGENTS 类比）。
	Failed bool
	// Error 是失败原因原文，成功时为空串。
	Error string
}

// UsageSummary 是用量汇总。
type UsageSummary struct {
	// Calls 是**全部**调用次数，含失败。
	//
	// 这样「总请求数」与「按任务分组」的口径才一致；
	// 成功率用 Successes / Calls 算。
	Calls     int64 `json:"calls"`
	Successes int64 `json:"successes"`
	Failures  int64 `json:"failures"`
	// PromptCacheHitTokens 是命中上游 prompt 缓存的输入 token 总数。
	//
	// 单独一个字段而不是折进 PromptTokens：命中缓存的 token 计费更低
	// （参考实现 cache_price_in 可为 0 表示免费，model_configs.py:285-293），
	// 混在一起就看不出「缓存到底省了多少」。
	PromptCacheHitTokens int64   `json:"prompt_cache_hit_tokens"`
	PromptTokens         int64   `json:"prompt_tokens"`
	CompletionTokens     int64   `json:"completion_tokens"`
	TotalTokens          int64   `json:"total_tokens"`
	Cost                 float64 `json:"cost"`
}

// Summary 返回某时刻之后的用量汇总。
//
// 时间过滤用毫秒列 created_at_ms：用量统计是「最近 N 天」这种范围查询，
// 秒级列在「今天最后一秒」这个边界上会漏算或多算。
// 旧库（0010 迁移没回填到的极端情况）毫秒列为 0，此时退回秒×1000。
func (r *UsageRepo) Summary(ctx context.Context, since time.Time) (UsageSummary, error) {
	var s UsageSummary
	err := r.db.sql.QueryRowContext(ctx, `
		SELECT COUNT(*),
		       COALESCE(SUM(CASE WHEN success = 1 THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN success = 0 THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(prompt_cache_hit_tokens),0),
		       COALESCE(SUM(prompt_tokens),0),
		       COALESCE(SUM(completion_tokens),0),
		       COALESCE(SUM(total_tokens),0),
		       COALESCE(SUM(cost),0)
		FROM llm_usage WHERE COALESCE(NULLIF(created_at_ms,0), created_at * 1000) >= ?
	`, since.UnixMilli()).Scan(
		&s.Calls, &s.Successes, &s.Failures, &s.PromptCacheHitTokens,
		&s.PromptTokens, &s.CompletionTokens, &s.TotalTokens, &s.Cost,
	)
	return s, err
}

// ByTask 返回按任务分组的用量。
//
// Calls 含失败调用（与 Summary 口径一致），Failed 单列出来。
func (r *UsageRepo) ByTask(ctx context.Context, since time.Time) ([]TaskUsage, error) {
	rows, err := r.db.sql.QueryContext(ctx, `
		SELECT task, COUNT(*),
		       COALESCE(SUM(CASE WHEN success = 0 THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(total_tokens),0), COALESCE(SUM(cost),0)
		FROM llm_usage WHERE COALESCE(NULLIF(created_at_ms,0), created_at * 1000) >= ?
		GROUP BY task ORDER BY SUM(total_tokens) DESC
	`, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []TaskUsage
	for rows.Next() {
		var t TaskUsage
		if err := rows.Scan(&t.Task, &t.Calls, &t.Failed, &t.TotalTokens, &t.Cost); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TaskUsage 是单个任务的用量。
type TaskUsage struct {
	Task        string  `json:"task"`
	Calls       int64   `json:"calls"`
	Failed      int64   `json:"failed"`
	TotalTokens int64   `json:"total_tokens"`
	Cost        float64 `json:"cost"`
}

// RecentFailures 返回最近 limit 条失败调用，供排查「模型为什么报错」。
//
// 参考实现没有直接对应接口，但 llm_usage 里留了 error 列就是为了这个：
// 失败调用的明细只能在这里看，否则界面上只有「失败了 N 次」这一个数字。
func (r *UsageRepo) RecentFailures(ctx context.Context, limit int) ([]UsageDetail, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := r.db.sql.QueryContext(ctx, `
		SELECT task, model, session_id, COALESCE(NULLIF(created_at_ms,0), created_at * 1000), error
		FROM llm_usage
		WHERE success = 0
		ORDER BY COALESCE(NULLIF(created_at_ms,0), created_at * 1000) DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []UsageDetail
	for rows.Next() {
		var d UsageDetail
		if err := rows.Scan(&d.Task, &d.Model, &d.SessionID, &d.CreatedAtMS, &d.Error); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// UsageDetail 是一条失败调用的明细。
type UsageDetail struct {
	Task        string `json:"task"`
	Model       string `json:"model"`
	SessionID   string `json:"session_id"`
	CreatedAtMS int64  `json:"created_at_ms"`
	Error       string `json:"error"`
}

// KVRepo 是键值存储。
type KVRepo struct {
	db *DB
}

// KV 返回键值仓库。
func (d *DB) KV() *KVRepo { return &KVRepo{db: d} }

// ErrNotFound 表示要操作的记录不存在。
//
// 单独一个错误而不是返回 nil：删除接口把「删掉了」和「本来就没有」
// 混为一谈时，前端无法区分「操作成功」和「ID 传错了」。
var ErrNotFound = errors.New("记录不存在")

// ErrKVNotFound 表示键不存在。
//
// 以前 Get 未命中返回 ("", nil)，与「键存在但值为空串」完全分不清。
// 调用方拿空串当「没配过」是对的，但想区分「删除」和「清空」就没有办法。
// 现在把不存在做成显式错误，需要旧语义的调用方用 Lookup。
var ErrKVNotFound = errors.New("kv: 键不存在")

// Get 读取一个键，键不存在时返回 ErrKVNotFound。
func (r *KVRepo) Get(ctx context.Context, key string) (string, error) {
	var v string
	err := r.db.sql.QueryRowContext(ctx, `SELECT value FROM kv WHERE key = ?`, key).Scan(&v)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrKVNotFound
		}
		return "", err
	}
	return v, nil
}

// Delete 删除一个键。
func (r *KVRepo) Delete(ctx context.Context, key string) error {
	_, err := r.db.sql.ExecContext(ctx, `DELETE FROM kv WHERE key = ?`, key)
	return err
}

// Lookup 读取一个键，键不存在时返回 ("", false, nil)。
//
// 这是「没有就从头开始」这类调用方要的语义：游标、计数器、
// 首次运行时的空状态都属于这种，它们不该被当成错误。
func (r *KVRepo) Lookup(ctx context.Context, key string) (string, bool, error) {
	v, err := r.Get(ctx, key)
	if errors.Is(err, ErrKVNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

// Set 写入一个键。
func (r *KVRepo) Set(ctx context.Context, key, value string) error {
	_, err := r.db.sql.ExecContext(ctx, `
		INSERT INTO kv (key, value, updated_at) VALUES (?,?,?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
	`, key, value, time.Now().Unix())
	return err
}
