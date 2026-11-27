// Package store 负责 SQLite 持久化。
// 对应 MaiBot 的 src/common/database，但只保留精简版需要的表。
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/tokenize"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// DB 是数据库句柄。
type DB struct {
	// mu 保护 closed，并让「关库 → 替换文件」与并发查询之间有一个明确的顺序。
	//
	// 用锁而不是纯 atomic：CloseForImport 要「先确认没人正在用、再关」，
	// 单纯一个 bool 挡不住「刚判断完没关、另一头就开始查」的窗口。
	mu sync.RWMutex
	// closed 表示连接池已因导入而关闭，此后任何查询都会失败。
	//
	// 这不是「进程退出」：导入后必须重启（或重新 Open）才能继续用库。
	closed bool

	sql *sql.DB
	// path 是数据库文件路径，导入导出与备份要用到。
	path string
}

// Open 打开数据库并执行迁移。
func Open(ctx context.Context, path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("创建数据目录失败: %w", err)
	}

	// 关键参数：
	//   _pragma=journal_mode(WAL)  并发读写更稳
	//   _pragma=busy_timeout(5000) 避免瞬时锁冲突直接报错
	//   _pragma=foreign_keys(1)    开启外键约束
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)", path)

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开数据库失败: %w", err)
	}

	// SQLite 写入是串行的，连接数不宜过大。
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("连接数据库失败: %w", err)
	}

	d := &DB{sql: db, path: path}
	if err := d.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return d, nil
}

// Close 关闭数据库。重复调用是安全的。
func (d *DB) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	return d.sql.Close()
}

// Closed 报告连接池是否已关闭（导入备份之后就是 true）。
//
// 调用方据此区分「库挂了」与「导入完成、等着重启」：
// 后者是预期状态，不该被当成故障处理。
func (d *DB) Closed() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.closed
}

// CloseForImport 为「覆盖主库文件」做准备：checkpoint WAL 并关闭连接池。
//
// 为什么必须单独一个方法，而不是让调用方自己 Close：
//
//	SQLite 在 WAL 模式下，已提交的数据可能还留在 -wal 文件里、没进主库。
//	直接把上传的文件覆盖到主库、却让连接池继续指向旧文件，会有两种结果
//	（docs/audit/07-store-config.md P0-2 在 Windows 上实测过）：
//	  - 小库：覆盖「成功」，但连接池读到的还是旧库 → 导入静默丢失
//	  - 大库/异构 schema：连接池拿着指向旧 inode 的句柄继续写，
//	    新库的 -wal 与旧主库混在一起 → 重启后 database disk image is malformed
//	所以顺序只能是：checkpoint（把 WAL 落进主库）→ 关连接池 → 才覆盖文件。
//
// 调用后连接池永久不可用（Closed() == true）。要重新用库，
// 调用方必须重启进程或重新 Open 一份新的 *DB —— 这里不自动重开，
// 因为自动重开会让「导入成功但迁移失败」隐式变成一个半可用状态。
func (d *DB) CloseForImport(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}

	// TRUNCATE 而不是 PASSIVE：要让 -wal 文件真正变空，
	// 否则关连接后残留的旧 WAL 仍然会在下次打开时被回放。
	if err := d.checkpointWALLocked(ctx); err != nil {
		return err
	}

	d.closed = true
	if err := d.sql.Close(); err != nil {
		return fmt.Errorf("导入前关闭数据库连接失败: %w", err)
	}
	return nil
}

// checkpointWALLocked 把 WAL 内容合并回主库。调用方必须已持有 d.mu。
func (d *DB) checkpointWALLocked(ctx context.Context) error {
	rows, err := d.sql.QueryContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	if err != nil {
		return fmt.Errorf("导入前 checkpoint 失败: %w", err)
	}
	defer rows.Close()

	// wal_checkpoint 返回三列 (busy, log, checkpointed)。
	// busy != 0 表示还有别的连接在读，checkpoint 没做完 —— 必须报错而不是继续：
	// 接着覆盖主库就是「用没落盘的旧页混新库」。
	if rows.Next() {
		var busy, logFrames, doneFrames int
		if err := rows.Scan(&busy, &logFrames, &doneFrames); err != nil {
			return fmt.Errorf("读取 checkpoint 结果失败: %w", err)
		}
		if busy != 0 {
			return fmt.Errorf("WAL checkpoint 未完成（busy=%d），仍有连接在使用数据库", busy)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("导入前 checkpoint 失败: %w", err)
	}
	return nil
}

// SQL 暴露底层句柄，供 repository 使用。
func (d *DB) SQL() *sql.DB { return d.sql }

// migrate 按文件名顺序执行未应用的迁移。
func (d *DB) migrate(ctx context.Context) error {
	if _, err := d.sql.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    TEXT PRIMARY KEY,
			applied_at INTEGER NOT NULL
		)
	`); err != nil {
		return fmt.Errorf("创建迁移表失败: %w", err)
	}

	applied, err := d.appliedVersions(ctx)
	if err != nil {
		return err
	}

	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return fmt.Errorf("读取迁移目录失败: %w", err)
	}

	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		version := strings.TrimSuffix(name, ".sql")
		if applied[version] {
			continue
		}

		raw, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return fmt.Errorf("读取迁移 %s 失败: %w", name, err)
		}

		tx, err := d.sql.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("开启迁移事务失败: %w", err)
		}
		if _, err := tx.ExecContext(ctx, string(raw)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("执行迁移 %s 失败: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`,
			version, time.Now().Unix(),
		); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("记录迁移 %s 失败: %w", name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("提交迁移 %s 失败: %w", name, err)
		}
	}

	// Go 代码迁移：像「按新分词规则重算 FTS tokens 列」这种要用 Go 函数的
	// 逻辑，SQL 文件表达不了。版本同样记录进 schema_migrations。
	// 约定：Go 迁移总在全部 SQL 迁移之后执行，版本号不与 .sql 文件重名。
	for _, m := range goMigrations {
		if applied[m.version] {
			continue
		}
		if err := d.runGoMigration(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

// goMigration 是一条需要 Go 代码执行的迁移。
type goMigration struct {
	version string
	fn      func(context.Context, *sql.Tx) error
}

// goMigrations 按 version 升序排列。
var goMigrations = []goMigration{
	{"0009_fts_normalize", migrateFTSNormalize},
}

// runGoMigration 在一个事务里执行 Go 迁移并记录版本，失败即回滚并报错。
func (d *DB) runGoMigration(ctx context.Context, m goMigration) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启迁移事务失败: %w", err)
	}
	if err := m.fn(ctx, tx); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("执行迁移 %s 失败: %w", m.version, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`,
		m.version, time.Now().Unix(),
	); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("记录迁移 %s 失败: %w", m.version, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交迁移 %s 失败: %w", m.version, err)
	}
	return nil
}

// migrateFTSNormalize 按新分词规则重算两张 FTS 表的 tokens 列。
//
// 背景：分词器加了全角→半角归一（internal/tokenize 的 normalizeWidth），
// 查询侧跟着归一，但已落库的 tokens 列还是旧规则切出来的形态 ——
// 跨形态（半角库文 vs 全角输入，或反过来）永远查不到。
// 两张 FTS 表都是普通 FTS5 表、自己存了原文（content / description 列），
// 所以可以按新规则重切。
//
// 为什么不能只写一条 `INSERT INTO memory_fts(memory_fts) VALUES('rebuild')`：
// rebuild 只按「已存的列值」重建倒排索引，不会重算 tokens 列的值 ——
// 归一必须在这里用 Go 代码做。重切完再各 rebuild 一次，保证倒排与
// 列值完全一致（对刚 UPDATE 过的普通表来说 rebuild 是冗余的，但便宜，
// 相当于顺手做了一次一致性校验）。
func migrateFTSNormalize(ctx context.Context, tx *sql.Tx) error {
	for _, t := range []struct{ table, textCol string }{
		{"memory_fts", "content"},
		{"emoji_fts", "description"},
	} {
		rows, err := tx.QueryContext(ctx, `SELECT rowid, `+t.textCol+` FROM `+t.table)
		if err != nil {
			return fmt.Errorf("读取 %s 失败: %w", t.table, err)
		}
		type retok struct {
			id     int64
			tokens string
		}
		// 先收集再更新：同一个事务里边遍历 rows 边 UPDATE，
		// 部分驱动会在同一连接上死锁。
		var pending []retok
		for rows.Next() {
			var (
				id   int64
				text sql.NullString
			)
			if err := rows.Scan(&id, &text); err != nil {
				rows.Close()
				return fmt.Errorf("读取 %s 行失败: %w", t.table, err)
			}
			pending = append(pending, retok{id: id, tokens: tokenize.TokenizeJoined(text.String)})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("遍历 %s 失败: %w", t.table, err)
		}
		rows.Close()

		for _, u := range pending {
			if _, err := tx.ExecContext(ctx,
				`UPDATE `+t.table+` SET tokens = ? WHERE rowid = ?`,
				u.tokens, u.id,
			); err != nil {
				return fmt.Errorf("重算 %s 的 tokens 失败（rowid=%d）: %w", t.table, u.id, err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO `+t.table+`(`+t.table+`) VALUES('rebuild')`,
		); err != nil {
			return fmt.Errorf("重建 %s 索引失败: %w", t.table, err)
		}
	}
	return nil
}

func (d *DB) appliedVersions(ctx context.Context) (map[string]bool, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("查询迁移记录失败: %w", err)
	}
	defer rows.Close()

	out := make(map[string]bool)
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out[v] = true
	}
	return out, rows.Err()
}

// tx 在事务中执行 fn。
func (d *DB) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// BackupTo 把当前数据库导出成一份一致的快照文件。
//
// 用 VACUUM INTO 而不是复制文件：直接 cp 一个正在写入的 SQLite
// 会拿到「前半页是新、后半页是旧」的损坏副本，而且不报错 ——
// 只在恢复时才发现数据烂了。VACUUM INTO 由 SQLite 保证一致性。
func (d *DB) BackupTo(ctx context.Context, path string) error {
	// VACUUM INTO 不接受参数占位符，路径必须拼进 SQL。
	// 这里的 path 由我们自己在临时目录里生成，不含用户输入；
	// 仍然把单引号转义掉，避免将来有人改成「用户指定路径」时被绕过。
	escaped := strings.ReplaceAll(path, "'", "''")
	_, err := d.sql.ExecContext(ctx, `VACUUM INTO '`+escaped+`'`)
	if err != nil {
		return fmt.Errorf("导出数据库快照失败: %w", err)
	}
	return nil
}

// ReplaceFrom 用给定文件覆盖当前主库，返回覆盖前的备份路径。
//
// **调用契约（改签名之前先读这段）**
//
// 本方法内部会先调 CloseForImport：checkpoint WAL → 关连接池 → 再覆盖文件。
// 也就是说 **它返回之后 s.store 上的这个 *DB 实例已经不可用了**
// （Closed() == true，任何查询都会返回 "sql: database is closed"）。
//
// 调用方（目前只有 web.importBackup，internal/web/prompts.go:398）必须：
//  1. 把「导入成功，需要重启」如实告诉用户，**不能**让用户以为当前库已经换了；
//  2. 之后不要再对这个 *DB 发任何查询 —— 包括写日志时的顺手统计；
//  3. 需要继续用库就只能重启进程，或重新 Open 一个新实例（本方法不自动重开，
//     因为自动重开会让「导入成功但迁移失败」隐式变成半可用状态）。
//
// 为什么不在这一步自动重开并换掉指针：
// 那需要 *DB 变成可替换的句柄容器，还要让所有已持有 *MessageRepo 之类的
// 调用方跟着换 —— 而 repo 里持有的是 db 指针（读的是 db.sql），
// 换 sql 字段会与正在跑的查询竞争。进程重启是最简单且不会错的路径。
//
// 失败语义：文件覆盖或 -wal/-shm 清理失败时，会用备份回滚主库，
// 并返回「已回滚」的错误。但连接池已关，调用方同样必须重启。
func (d *DB) ReplaceFrom(ctx context.Context, src string) (string, error) {
	if d.path == "" {
		return "", errors.New("数据库路径未知，无法导入")
	}

	// 先备份当前库。用 BackupTo 而不是 os.Rename：
	// 后者会把旧库从原地移走，导入失败时连接池指向的文件已经不见了。
	//
	// 备份必须在关连接之前做 —— 关了就没法 VACUUM INTO 了。
	backupPath := d.path + ".before-import-" + time.Now().Format("20060102-150405")
	if err := d.BackupTo(ctx, backupPath); err != nil {
		return "", fmt.Errorf("导入前备份失败（已中止）: %w", err)
	}

	// 关键一步：checkpoint + 关连接池。见 CloseForImport 的说明。
	if err := d.CloseForImport(ctx); err != nil {
		return backupPath, fmt.Errorf("导入前关闭数据库失败（已中止，当前库完好）: %w", err)
	}

	// 从这里开始连接池已经关了，任何失败都只能靠备份回滚 + 让用户重启。

	// -wal/-shm 是旧库的残留。必须先删再覆盖主库：
	// 反过来的话，覆盖完主库、删 -wal 失败，新主库旁边就躺着一份旧 WAL，
	// 下次打开时 SQLite 会把旧 WAL 回放到新库上 —— 那是 malformed 的典型成因。
	//
	// 错误**不能再吞**：以前是 `_ = os.Remove(...)`，
	// 于是「删不掉」（Windows 上文件被占用是最常见的原因）表现为
	// 「导入成功但重启后库打不开」。
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := removeIfExists(d.path + suffix); err != nil {
			// 主库还没动，直接返回即可，无需回滚。
			return backupPath, fmt.Errorf("清理旧 WAL 文件失败（已中止，当前库完好）: %w", err)
		}
	}

	// 复制上传的文件覆盖原库。
	if err := copyFile(src, d.path); err != nil {
		// 主库可能已被截断成半个文件，用备份回滚。
		if rbErr := copyFile(backupPath, d.path); rbErr != nil {
			return backupPath, fmt.Errorf(
				"覆盖数据库失败且回滚也失败（数据库不可用，请手工用备份 %s 恢复）: 覆盖错误=%v，回滚错误=%w",
				backupPath, err, rbErr)
		}
		return backupPath, fmt.Errorf("覆盖数据库失败，已用备份回滚: %w", err)
	}

	return backupPath, nil
}

// removeIfExists 删除文件，文件本来就不存在时视为成功。
//
// 与 `_ = os.Remove(path)` 的区别：那个写法把「文件被占用」和
// 「文件不存在」当成同一件事，于是真正的失败永远看不见。
func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// copyFile 复制文件内容。
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	// Sync 之后再关：否则断电可能留下截断的库文件。
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
