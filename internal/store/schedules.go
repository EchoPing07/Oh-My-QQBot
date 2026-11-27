package store

// 日程的持久化。
//
// 对应参考实现 `src/services/schedules/store.py`（TodoStore，约 1.4 万字符）
// + `repository.py`（文件读写 + journal）+ `service.py`（到期扫描与投递）。
//
// # 与参考的形态差异
//
// 参考把日程存在 **JSON 文件**里（`data/schedules/*.json`），并用 journal
// 保证「批量删除」的原子性（`binding_store.py` 同款思路）。
// 我们用 SQLite 单表：
//   - `DELETE ... WHERE` / `UPDATE ... WHERE` 天然原子，不需要 journal；
//   - 到期扫描可以直接用索引（`idx_schedules_due`），不用每次把整个
//     JSON 读进内存再过滤 —— 参考的 `claim_due` 就是「读全表 + 筛」。
//
// 这是有意的偏离，理由与 `docs/align/01-qq-adapter.md` §4-5 同源：
// 单 Bot 部署下 SQLite 已经是我们唯一的状态载体，再引入一套文件存储
// 只会多一个「两边不同步」的失败模式。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// 日程状态。
const (
	// SchedulePending 是待触发（或待手动完成）。
	SchedulePending = "pending"
	// ScheduleDone 是已完成（含已触发并执行成功）。
	ScheduleDone = "done"
	// ScheduleCancelled 是被取消。
	ScheduleCancelled = "cancelled"
	// ScheduleFailed 是触发后执行失败。
	//
	// 与 cancelled 分开：失败要能被看见（否则「日程到期了但什么都没发生」
	// 无从解释），而取消是用户主动的、不需要追查。
	ScheduleFailed = "failed"
)

// 日程类型。
const (
	// ScheduleKindBot 是「到期唤醒机器人执行任务」。
	ScheduleKindBot = "bot"
	// ScheduleKindUser 是「到期给主人显示桌面提醒」。
	//
	// 我们不做桌宠，所以这个类型目前只用于「记一条无定时的待办」——
	// 参考的 `is_owner_chat` 权限判定在我们这里恒为 false
	// （没有「主人内部聊天」这个概念）。
	ScheduleKindUser = "user"
)

// ScheduleTriggerPerson 是日程的发起人。
//
// 对应参考 1.4.7 的「日程支持记录发起人的名称和平台用户 ID，
// 群聊到期提醒可使用记录的 ID @ 发起人」。
type ScheduleTriggerPerson struct {
	UserID string `json:"user_id"`
	Name   string `json:"name"`
}

// Schedule 是一条日程。
type Schedule struct {
	ID          int64  `json:"id"`
	SessionID   string `json:"session_id"`
	SessionName string `json:"session_name"`
	Text        string `json:"text"`
	// DueMS 是触发时刻（毫秒）。0 表示无定时（纯待办）。
	DueMS int64 `json:"due_ms"`
	Kind  string `json:"kind"`
	// Status 见 SchedulePending 等常量。
	Status string `json:"status"`
	// TriggerPeople 是发起人列表（到期时用它 @ 人）。
	TriggerPeople []ScheduleTriggerPerson `json:"trigger_people"`
	// Revision 是乐观并发控制版本。每次更新 +1。
	Revision int64 `json:"revision"`
	// CreatedAt / UpdatedAt 是秒级时间（展示用），CreatedMS / UpdatedMS 是
	// 毫秒级时间（排序用）—— 与其余表的约定一致（migration 0011）。
	CreatedAt int64 `json:"created_at"`
	CreatedMS int64 `json:"created_ms"`
	UpdatedAt int64 `json:"updated_at"`
	UpdatedMS int64 `json:"updated_ms"`
	// FiredMS 是实际触发时刻，0 表示还没触发过。
	FiredMS int64 `json:"fired_ms"`
}

// DB.Schedules 返回日程仓储。
func (d *DB) Schedules() *ScheduleRepo { return &ScheduleRepo{db: d} }

// ScheduleRepo 是日程的仓储。
type ScheduleRepo struct{ db *DB }

const scheduleColumns = `id, session_id, session_name, text, due_ms, kind, status,
	trigger_people, revision, created_at, created_ms, updated_at, updated_ms, fired_ms`

// Create 新建一条日程。
func (r *ScheduleRepo) Create(ctx context.Context, s *Schedule) (int64, error) {
	if s == nil || s.Text == "" {
		return 0, fmt.Errorf("日程内容不能为空")
	}
	now := time.Now()
	if s.CreatedAt == 0 {
		s.CreatedAt = now.Unix()
	}
	if s.CreatedMS == 0 {
		s.CreatedMS = now.UnixMilli()
	}
	s.UpdatedAt = s.CreatedAt
	s.UpdatedMS = s.CreatedMS
	if s.Status == "" {
		s.Status = SchedulePending
	}
	if s.Kind == "" {
		s.Kind = ScheduleKindBot
	}
	if s.Revision == 0 {
		s.Revision = 1
	}
	people, err := marshalPeople(s.TriggerPeople)
	if err != nil {
		return 0, err
	}

	res, err := r.db.sql.ExecContext(ctx, `
		INSERT INTO schedules (session_id, session_name, text, due_ms, kind, status,
			trigger_people, revision, created_at, created_ms, updated_at, updated_ms, fired_ms)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,0)
	`, s.SessionID, s.SessionName, s.Text, s.DueMS, s.Kind, s.Status,
		people, s.Revision, s.CreatedAt, s.CreatedMS, s.UpdatedAt, s.UpdatedMS)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	s.ID = id
	return id, nil
}

// Get 按 ID 取一条。
func (r *ScheduleRepo) Get(ctx context.Context, id int64) (*Schedule, error) {
	row := r.db.sql.QueryRowContext(ctx, `SELECT `+scheduleColumns+` FROM schedules WHERE id = ?`, id)
	s, err := scanSchedule(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s, nil
}

// List 列出某会话的日程（含已完成的，由 includeCompleted 控制）。
//
// 参考的 `list` action 只列**当前会话**的（schedule.py:88-92 传 session_id），
// 我们也一样 —— 跨群列出会让管理界面变成「所有群的日程混在一起」。
func (r *ScheduleRepo) List(ctx context.Context, sessionID string, includeCompleted bool, limit int) ([]*Schedule, error) {
	if limit <= 0 {
		limit = 50
	}
	query := `SELECT ` + scheduleColumns + ` FROM schedules WHERE session_id = ?`
	if !includeCompleted {
		query += ` AND status = '` + SchedulePending + `'`
	}
	query += ` ORDER BY CASE WHEN due_ms = 0 THEN 1 ELSE 0 END, due_ms ASC, id ASC LIMIT ?`

	rows, err := r.db.sql.QueryContext(ctx, query, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSchedules(rows)
}

// ListAll 列出全部日程（管理页用，不过滤会话）。
func (r *ScheduleRepo) ListAll(ctx context.Context, limit int) ([]*Schedule, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := r.db.sql.QueryContext(ctx, `
		SELECT `+scheduleColumns+` FROM schedules
		ORDER BY CASE WHEN due_ms = 0 THEN 1 ELSE 0 END, due_ms ASC, id ASC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSchedules(rows)
}

// ClaimDue 取走「已到期且仍待触发」的日程，并把它们标成 done。
//
// 对应参考 `store.py` 的 `claim_due`。**必须是原子的「取走并标记」**：
// 分两步做（先查再改）会让扫描协程与手动完成撞上，
// 结果是同一条日程被触发两次 —— 而「同一条提醒发两遍」用户一眼就能看见。
//
// 用事务 + `UPDATE ... WHERE status = 'pending'` 的受影响行数做裁决：
// 只有真的把行从 pending 改掉的调用方才算「抢到了」。
func (r *ScheduleRepo) ClaimDue(ctx context.Context, nowMS int64, limit int) ([]*Schedule, error) {
	if limit <= 0 {
		limit = 20
	}

	var claimed []*Schedule
	err := r.db.tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+scheduleColumns+` FROM schedules
			WHERE status = '`+SchedulePending+`' AND due_ms > 0 AND due_ms <= ?
			ORDER BY due_ms ASC, id ASC LIMIT ?
		`, nowMS, limit)
		if err != nil {
			return err
		}
		candidates, err := scanSchedules(rows)
		rows.Close()
		if err != nil {
			return err
		}

		for _, s := range candidates {
			// 逐条 CAS：受影响行数为 0 说明这条已被别人抢走（手动完成 / 上一轮扫描）。
			res, err := tx.ExecContext(ctx, `
				UPDATE schedules SET status = ?, fired_ms = ?, updated_at = ?, updated_ms = ?,
					revision = revision + 1
				WHERE id = ? AND status = ?
			`, ScheduleDone, nowMS, nowMS/1000, nowMS, s.ID, SchedulePending)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				continue
			}
			s.Status = ScheduleDone
			s.FiredMS = nowMS
			claimed = append(claimed, s)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// SchedulePatch 是一次日程更新。
//
// 用「指针 = 可选」而不是零值判断：`DueMS = 0` 是**有意义的取值**
// （改成无定时），与「不改」是两件事（AGENTS 第 15 条同款）。
type SchedulePatch struct {
	Text          *string
	DueMS         *int64
	TriggerPeople []ScheduleTriggerPerson
	// SetPeople 为 true 时才更新 TriggerPeople（空切片表示清空）。
	SetPeople bool
}

// Update 更新一条日程，返回受影响行数。
//
// 只允许改 pending 的：已完成的日程再改会让「它到底触发过没有」变得不可考。
func (r *ScheduleRepo) Update(ctx context.Context, id int64, p SchedulePatch) error {
	now := time.Now()
	sets := []string{"updated_at = ?", "updated_ms = ?", "revision = revision + 1"}
	args := []any{now.Unix(), now.UnixMilli()}

	if p.Text != nil {
		sets = append(sets, "text = ?")
		args = append(args, *p.Text)
	}
	if p.DueMS != nil {
		sets = append(sets, "due_ms = ?")
		args = append(args, *p.DueMS)
	}
	if p.SetPeople {
		people, err := marshalPeople(p.TriggerPeople)
		if err != nil {
			return err
		}
		sets = append(sets, "trigger_people = ?")
		args = append(args, people)
	}

	args = append(args, id, SchedulePending)
	query := `UPDATE schedules SET ` + joinComma(sets) + ` WHERE id = ? AND status = ?`
	res, err := r.db.sql.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetStatus 改状态（完成 / 取消 / 失败）。
func (r *ScheduleRepo) SetStatus(ctx context.Context, id int64, status string) error {
	now := time.Now()
	res, err := r.db.sql.ExecContext(ctx, `
		UPDATE schedules SET status = ?, updated_at = ?, updated_ms = ?,
			revision = revision + 1
		WHERE id = ? AND status = ?
	`, status, now.Unix(), now.UnixMilli(), id, SchedulePending)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		// 要么不存在，要么已经不是 pending。
		// 两种情况对调用方是同一件事：「这条日程现在不能这么操作」。
		return ErrNotFound
	}
	return nil
}

// Delete 永久删除一条日程。
//
// 参考的 `delete` 只对主人可用（schedule.py:26 的 actions 扩展），
// 我们不做主人概念，所以工具层不给模型这个动作 ——
// 这个方法留给 WebUI 的「删除」按钮。
func (r *ScheduleRepo) Delete(ctx context.Context, id int64) error {
	res, err := r.db.sql.ExecContext(ctx, `DELETE FROM schedules WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// CountPending 返回待触发的日程数（概览页用）。
func (r *ScheduleRepo) CountPending(ctx context.Context) (int64, error) {
	var n int64
	err := r.db.sql.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM schedules WHERE status = ?`, SchedulePending).Scan(&n)
	return n, err
}

// marshalPeople 把发起人列表序列化成 JSON。
//
// 空列表序列化成 `[]` 而不是 `null`：AGENTS 第 67 条 ——
// 数组字段返回 null 会让前端的 forEach 直接抛错。
func marshalPeople(people []ScheduleTriggerPerson) (string, error) {
	if len(people) == 0 {
		return "[]", nil
	}
	raw, err := json.Marshal(people)
	if err != nil {
		return "", fmt.Errorf("序列化发起人失败: %w", err)
	}
	return string(raw), nil
}

// scanSchedule 扫一行。
func scanSchedule(row *sql.Row) (*Schedule, error) {
	var (
		s       Schedule
		people  string
	)
	err := row.Scan(&s.ID, &s.SessionID, &s.SessionName, &s.Text, &s.DueMS, &s.Kind, &s.Status,
		&people, &s.Revision, &s.CreatedAt, &s.CreatedMS, &s.UpdatedAt, &s.UpdatedMS, &s.FiredMS)
	if err != nil {
		return nil, err
	}
	s.TriggerPeople = unmarshalPeople(people)
	return &s, nil
}

// scanSchedules 扫多行。
func scanSchedules(rows *sql.Rows) ([]*Schedule, error) {
	var out []*Schedule
	for rows.Next() {
		var (
			s      Schedule
			people string
		)
		if err := rows.Scan(&s.ID, &s.SessionID, &s.SessionName, &s.Text, &s.DueMS, &s.Kind, &s.Status,
			&people, &s.Revision, &s.CreatedAt, &s.CreatedMS, &s.UpdatedAt, &s.UpdatedMS, &s.FiredMS); err != nil {
			return nil, err
		}
		s.TriggerPeople = unmarshalPeople(people)
		out = append(out, &s)
	}
	return out, rows.Err()
}

// unmarshalPeople 反序列化发起人列表，脏数据退化成空列表。
//
// 不返回错误：一条脏 JSON 不该让整个列表查不出来
// （同 messages.additional 的处理，见 store/messages.go）。
func unmarshalPeople(raw string) []ScheduleTriggerPerson {
	if raw == "" {
		return nil
	}
	var out []ScheduleTriggerPerson
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

// joinComma 用 ", " 拼接（避免为一次调用引入 strings.Join 的导入面）。
func joinComma(items []string) string {
	out := ""
	for i, it := range items {
		if i > 0 {
			out += ", "
		}
		out += it
	}
	return out
}