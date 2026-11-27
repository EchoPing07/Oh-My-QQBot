package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// SessionRepo 负责聊天流读写。
type SessionRepo struct {
	db *DB
}

// Sessions 返回聊天流仓库。
func (d *DB) Sessions() *SessionRepo { return &SessionRepo{db: d} }

// Upsert 插入或更新一条聊天流。
//
// **message_count 的含义（改展示层之前先读这段）**
//
// 这一列是**投递计数**，不是「库里有多少条消息」：
// 每收到一条入站消息，router/hub.go 就 Upsert 一次并传 +1；
// 出站消息不经过这里，所以它天然不等于 messages 表的行数。
//
// 参考实现的 ChatSession（database_model.py:535-559）根本没有这一列，
// 条数一律查出来（message_service.py:168 count_new_messages）。
// 我们保留冗余计数是为了让会话列表不必为每个会话各查一次 COUNT(*)，
// 代价是**每条改动消息条数的路径都要维护它** ——
// store 层在每个删除路径上都会重算（见 SessionRepo.RefreshMessageCount）。
//
// 冲突分支按传入的 MessageCount 累加，不再硬编码 +1：
// 批量补录（例如出站落库补历史）传 10 就该加 10。
// 补录历史仍然要能累加，所以这里**保留加法语义**，减法由删除路径的重算负责。
//
// MessageCount <= 0 时按 1 处理：调用方只是「碰一下」会话，
// 没有具体的增量语义。
func (r *SessionRepo) Upsert(ctx context.Context, s *domain.Session) error {
	delta := s.MessageCount
	if delta <= 0 {
		delta = 1
	}
	_, err := r.db.sql.ExecContext(ctx, `
		INSERT INTO sessions (
			id, platform, account_id, scope, target_id, display_name,
			message_count, last_active_at, created_at, last_active_ms
		) VALUES (?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			display_name   = CASE WHEN excluded.display_name <> '' THEN excluded.display_name ELSE sessions.display_name END,
			message_count  = sessions.message_count + excluded.message_count,
			last_active_at = MAX(sessions.last_active_at, excluded.last_active_at),
			last_active_ms = MAX(sessions.last_active_ms, excluded.last_active_ms)
	`,
		s.ID, s.Platform, s.AccountID, s.Scope, s.TargetID, s.DisplayName,
		delta, s.LastActiveAt.Unix(), s.CreatedAt.Unix(), lastActiveMS(s.LastActiveAt),
	)
	return err
}

// lastActiveMS 把活跃时间转成毫秒，零值退化为「现在」。
//
// 零值落成 0 会让这个会话在「按最近活跃排序」里永远排最后，
// 看起来像「这条会话丢了」。
func lastActiveMS(t time.Time) int64 {
	if t.IsZero() {
		return time.Now().UnixMilli()
	}
	return t.UnixMilli()
}

// Get 按 ID 查聊天流。
//
// 时间优先读毫秒列 last_active_ms，为 0 时退回 last_active_at×1000：
// 毫秒列是 0011 迁移才加的，手工导入的旧库可能两者都缺。
func (r *SessionRepo) Get(ctx context.Context, id string) (*domain.Session, error) {
	row := r.db.sql.QueryRowContext(ctx, `
		SELECT id, platform, account_id, scope, target_id, display_name,
		       message_count, last_active_at, created_at, last_active_ms
		FROM sessions WHERE id = ?
	`, id)

	var s domain.Session
	var lastActive, created, lastActiveMS int64
	err := row.Scan(&s.ID, &s.Platform, &s.AccountID, &s.Scope, &s.TargetID,
		&s.DisplayName, &s.MessageCount, &lastActive, &created, &lastActiveMS)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	s.LastActiveAt = preferMillis(lastActiveMS, lastActive)
	s.CreatedAt = time.Unix(created, 0)
	return &s, nil
}

// preferMillis 优先用毫秒列，缺失（0）时退回秒×1000。
func preferMillis(ms, sec int64) time.Time {
	if ms > 0 {
		return time.UnixMilli(ms)
	}
	return time.Unix(sec, 0)
}

// SetDisplayName 更新展示名。
//
// QQ 官方事件通常不带群名，需要外部补齐。
// 名字为空、或与现有值相同时直接返回，不发无谓的 UPDATE。
//
// 对不存在的会话现在会报错而不是静默成功 —— 静默成功让调用方
// 完全无法发现「会话 ID 拼错了」这类问题（0 行受影响但不报错）。
func (r *SessionRepo) SetDisplayName(ctx context.Context, id, name string) error {
	name = strings.TrimSpace(name)
	if id == "" || name == "" {
		return nil
	}

	cur, err := r.Get(ctx, id)
	if err != nil {
		return err
	}
	if cur == nil {
		// 返回 ErrNotFound 而不是临时拼的字符串：
		// HTTP 层要靠 errors.Is 区分「会话不存在」(404)
		// 和「库挂了」(500)，字符串匹配会把两者混在一起。
		return ErrNotFound
	}
	if cur.DisplayName == name {
		return nil
	}

	_, err = r.db.sql.ExecContext(ctx,
		`UPDATE sessions SET display_name = ? WHERE id = ?`, name, id)
	return err
}

// List 返回聊天流列表，按最近活跃倒序。
//
// 排序用毫秒列：会话列表是用户可见的，同一秒内建的多个会话
// 若只按秒排，顺序随查询计划变化，看起来像「列表自己在跳」。
// id 作次级键保证稳定。
func (r *SessionRepo) List(ctx context.Context, limit int) ([]*domain.Session, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := r.db.sql.QueryContext(ctx, `
		SELECT id, platform, account_id, scope, target_id, display_name,
		       message_count, last_active_at, created_at, last_active_ms
		FROM sessions ORDER BY last_active_ms DESC, last_active_at DESC, id ASC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*domain.Session
	for rows.Next() {
		var s domain.Session
		var lastActive, created, lastActiveMS int64
		if err := rows.Scan(&s.ID, &s.Platform, &s.AccountID, &s.Scope, &s.TargetID,
			&s.DisplayName, &s.MessageCount, &lastActive, &created, &lastActiveMS); err != nil {
			return nil, err
		}
		s.LastActiveAt = preferMillis(lastActiveMS, lastActive)
		s.CreatedAt = time.Unix(created, 0)
		out = append(out, &s)
	}
	return out, rows.Err()
}

// Count 返回聊天流总数。
func (r *SessionRepo) Count(ctx context.Context) (int64, error) {
	var n int64
	err := r.db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&n)
	return n, err
}

// Delete 删除一个会话及其全部消息。
//
// 参考实现的 delete_chat_session 会连带清理这个会话的学习数据
// （chat/routes.py:1165 `_delete_chat_session_scope`）：表达、黑话、
// 记忆摘要、画像。不清理的话，会话删了、记忆页里还挂着一堆
// 属于不存在会话的条目，看起来像删不掉。
//
// 整个删除放在一个事务里：中间失败会留下「消息删了、会话还在」
// 的半截状态，而前端只看到一次报错，完全无法察觉数据已经不完整。
func (r *SessionRepo) Delete(ctx context.Context, sessionID string) error {
	return r.db.tx(ctx, func(tx *sql.Tx) error {
		// 先确认存在，避免「删了个拼错的 ID 也返回成功」。
		var n int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sessions WHERE id = ?`, sessionID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}

		// 会话删除要连带的东西，按依赖顺序清理。
		//
		// memory_summaries 必须在**同一个事务里**先删 memory_fts 再删主表：
		// memory_fts 是外部内容模式的 FTS5 表，不会随主表行删除而同步
		// （AGENTS 第 31 条）。旧实现直接裸删 memory_summaries，
		// 于是每删一个会话都在 memory_fts 里留一堆孤儿 rowid：
		// JOIN 之后这些行被静默丢掉（看起来「删成功」），
		// 但 COUNT(*) FROM memory_fts 一直涨，越用越脏。
		summaryIDs, err := memorySummaryIDs(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		for _, stmt := range []string{
			`DELETE FROM messages WHERE session_id = ?`,
			`DELETE FROM expressions WHERE session_id = ?`,
			`DELETE FROM person_profiles WHERE session_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, stmt, sessionID); err != nil {
				return err
			}
		}
		for _, id := range summaryIDs {
			if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE rowid = ?`, id); err != nil {
				return err
			}
		}
		for _, stmt := range []string{
			`DELETE FROM memory_summaries WHERE session_id = ?`,
			`DELETE FROM sessions WHERE id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, stmt, sessionID); err != nil {
				return err
			}
		}
		return nil
	})
}

// memorySummaryIDs 取某会话的全部记忆摘要 ID，供事务内清理 FTS 用。
func memorySummaryIDs(ctx context.Context, tx *sql.Tx, sessionID string) ([]int64, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM memory_summaries WHERE session_id = ?`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
