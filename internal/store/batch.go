package store

// 本文件收敛「按一批键做 IN 反查」的公共样板。
//
// 原来按 message_id / ref_msg_idx / file_hash 反查的三处各复制了一份
// 「分批 → 拼 placeholders → 查询 → 逐行扫 → 关闭」的循环，
// 三份的唯一区别是 SELECT 语句和每行的扫描方式。

import (
	"context"
	"database/sql"
	"strings"
)

// queryIN 按 500 一批执行 IN 查询，对每一行调用 scan。
//
// 为什么要分批：SQLite 默认的变量上限是 999，
// 一屏消息的引用预览可能带几十个键，表情包哈希批量查更多。
//
// query 收到本批的占位符串（"?,?..."），返回完整 SQL；
// keys 应已去重去空（调用方用 dedupeNonEmpty）。
func (db *DB) queryIN(
	ctx context.Context,
	keys []string,
	query func(placeholders string) string,
	scan func(rows *sql.Rows) error,
) error {
	const batch = 500
	for start := 0; start < len(keys); start += batch {
		end := min(start+batch, len(keys))
		chunk := keys[start:end]

		args := make([]any, len(chunk))
		for i, k := range chunk {
			args[i] = k
		}
		ph := strings.Repeat("?,", len(chunk))
		ph = ph[:len(ph)-1]

		rows, err := db.sql.QueryContext(ctx, query(ph), args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			if err := scan(rows); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	return nil
}
