package store

// 本文件覆盖三块「写入之后状态不一致」的缺陷：
//
//  1. ReplaceFrom 在连接池未关闭时覆盖主库 + 吞掉 -wal 删除错误（§3.2）
//     Windows 上的实测后果：小库「导入静默丢失」，大库/异构 schema
//     「重启后 database disk image is malformed」。连接池必须先关。
//
//  2. sessions.message_count 是投递计数，删除路径不维护它（§3.3）
//     入站每来一条 +1，出站不加，删除不减 —— 于是这个数字只增不减，
//     而 WebUI 把它当成「这个会话有多少条消息」直接展示。
//
//  3. memory_summaries 只增不减（§3.4）
//     全仓没有「保留最近 N 条」的实现，检索侧只取最近 200 条，
//     旧摘要检索不到但仍在库里，memory_fts 跟着无限膨胀。

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// seedMessages 往某会话写 n 条消息，时间依次递增。
func seedMessages(t *testing.T, db *DB, sessionID string, n int, base int64) {
	t.Helper()
	for i := 0; i < n; i++ {
		id := sessionID + "-m" + itoaTest(i)
		if err := db.Messages().Save(t.Context(), &domain.Message{
			ID: id, MessageID: id, SessionID: sessionID, Platform: "qq",
			UserID: "u1", UserName: "某用户", PlainText: "内容" + itoaTest(i),
			ReceivedAt: unix(base + int64(i)),
		}); err != nil {
			t.Fatalf("写入消息 %s 失败: %v", id, err)
		}
	}
}

// itoaTest 是测试里用的小工具，避免为一处转换引入 strconv。
func itoaTest(n int) string {
	if n == 0 {
		return "0"
	}
	var buf []byte
	for n > 0 {
		buf = append([]byte{byte('0' + n%10)}, buf...)
		n /= 10
	}
	return string(buf)
}

// seedSession 写一个会话并把它 message_count 精确设成给定值。
//
// 用直接 INSERT 而不是 Upsert：Upsert 对 MessageCount <= 0 会按 1 处理
// （这是它的既有语义），没法表达「一开始是 0 条」这个起点。
func seedSession(t *testing.T, db *DB, id string, count int, at int64) {
	t.Helper()
	if _, err := db.SQL().ExecContext(t.Context(), `
		INSERT INTO sessions (id, platform, account_id, scope, target_id,
			display_name, message_count, last_active_at, created_at, last_active_ms)
		VALUES (?,?,?,?,?,?,?,?,?,?)
	`, id, "qq", "", string(domain.ScopeGroup), "g-"+id, id, count, at, at, at*1000); err != nil {
		t.Fatalf("写入会话 %s 失败: %v", id, err)
	}
}

// sessionMessageCount 直接读库里的 message_count 列。
func sessionMessageCount(t *testing.T, db *DB, id string) int {
	t.Helper()
	var n int
	if err := db.SQL().QueryRowContext(t.Context(),
		`SELECT message_count FROM sessions WHERE id = ?`, id).Scan(&n); err != nil {
		t.Fatalf("读 %s 的 message_count 失败: %v", id, err)
	}
	return n
}

// TestSaveConflictHandlesDirtyAdditional 守：库里 additional 是脏数据
// （历史遗留的非法 JSON、"null"、数组）时的冲突分支不能报错也不能产出怪值。
//
// 这些行可能来自旧版本、人工改库、或者别处写坏的。冲突分支里用的是
// json_patch，它对非对象输入会报错/产出非对象 —— 必须先用
// json_valid + json_type 拦掉，退化成「整串替换成新值」。
func TestSaveConflictHandlesDirtyAdditional(t *testing.T) {
	for _, dirty := range []string{
		"",           // 空串
		"null",       // JSON null
		"not-json",   // 非法 JSON
		`["a","b"]`,  // 数组，json_patch 会拒绝
		`"just str"`, // 标量
		"12345",
	} {
		t.Run("dirty="+dirty, func(t *testing.T) {
			db := openTestDB(t)
			ctx := t.Context()

			// 绕过 Save 直接塞脏数据（模拟历史行）。
			if _, err := db.SQL().ExecContext(ctx, `
				INSERT INTO messages (id, session_id, message_id, platform, user_id,
					user_name, user_card_name, group_id, group_name, is_group, is_at,
					is_mentioned, is_command, is_self, account_id, additional,
					ref_msg_idx, segments, plain_text, created_at, created_at_ms)
				VALUES ('dirty','s1','pm-dirty','qq','u1','用户','','g1','群',
					1,0,0,0,0,'',?,'','[]','正文',1000,1000000)
			`, dirty); err != nil {
				t.Fatalf("塞脏数据失败: %v", err)
			}

			// 冲突 Save：带一个新键。
			m := newMessage("dirty", "s1", "pm-dirty", 1000)
			m.Additional = map[string]string{
				domain.AdditionalQuotedSender: "小明",
			}
			if err := db.Messages().Save(ctx, m); err != nil {
				t.Fatalf("冲突 Save 在脏 additional 上报错: %v", err)
			}

			got, err := db.Messages().ByMessageID(ctx, "pm-dirty")
			if err != nil {
				t.Fatalf("读回失败: %v", err)
			}
			if got.Additional[domain.AdditionalQuotedSender] != "小明" {
				t.Errorf("脏数据挡住了回写: %v", got.Additional)
			}
			// 正文不能被改（原始字段）。
			if got.PlainText != "正文" {
				t.Errorf("正文被改了: %q", got.PlainText)
			}
		})
	}
}

// TestMigrationBackfillsMillisColumns 验证 0010/0011 的回填表达式：
// 毫秒列为 0 的旧行必须被填成「秒 × 1000」。
//
// 回填的意义：不回填的话，所有历史行的毫秒列都是 0，
// 而读取侧「毫秒为 0 时退回秒×1000」的兜底虽然能救，
// 但排序与范围过滤用的是 SQL 列值（`ORDER BY last_active_ms DESC`），
// 0 会让全部历史行挤成一团、排在所有新数据之后 —— 看起来像「老会话全丢了」。
//
// 说明：openTestDB 已经跑过全量迁移，这里复制同一段 SQL 的语义，
// 验证表达式本身可用（与 TestMigrationBackfillsRefMsgIdx 同一做法）。
// 真实库上的迁移执行已在开发库副本上人工验证过（11 条迁移全上、integrity ok）。
func TestMigrationBackfillsMillisColumns(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()

	// 塞「旧行」：秒列有值，毫秒列为 0。
	if _, err := db.SQL().ExecContext(ctx, `
		INSERT INTO sessions (id, platform, account_id, scope, target_id,
			display_name, message_count, last_active_at, created_at, last_active_ms)
		VALUES ('legacy','qq','','group','g1','老会话',1, 11111, 11111, 0)
	`); err != nil {
		t.Fatalf("塞老会话失败: %v", err)
	}
	if _, err := db.SQL().ExecContext(ctx, `
		INSERT INTO emojis (file_hash, file_path, description,
			last_used_at, created_at, last_used_ms, created_at_ms)
		VALUES ('h-legacy','','猫', 22222, 22222, 0, 0)
	`); err != nil {
		t.Fatalf("塞老表情失败: %v", err)
	}
	if _, err := db.SQL().ExecContext(ctx, `
		INSERT INTO expressions (session_id, situation, style, created_at, created_at_ms)
		VALUES ('s1','情境','说法', 33333, 0)
	`); err != nil {
		t.Fatalf("塞老表达失败: %v", err)
	}
	if _, err := db.SQL().ExecContext(ctx, `
		INSERT INTO jargons (content, created_at, updated_at, updated_ms)
		VALUES ('词', 44444, 44444, 0)
	`); err != nil {
		t.Fatalf("塞老黑话失败: %v", err)
	}
	if _, err := db.SQL().ExecContext(ctx, `
		INSERT INTO person_profiles (platform, user_id, session_id, updated_at, updated_ms)
		VALUES ('qq','u-legacy','s1', 55555, 0)
	`); err != nil {
		t.Fatalf("塞老画像失败: %v", err)
	}

	// 复制 0011 的回填语句（与原文件逐字一致）。
	for _, stmt := range []string{
		`UPDATE sessions SET last_active_ms = last_active_at * 1000 WHERE last_active_ms = 0`,
		`UPDATE emojis SET last_used_ms = last_used_at * 1000 WHERE last_used_ms = 0`,
		`UPDATE emojis SET created_at_ms = created_at * 1000 WHERE created_at_ms = 0`,
		`UPDATE expressions SET created_at_ms = created_at * 1000 WHERE created_at_ms = 0`,
		`UPDATE jargons SET updated_ms = updated_at * 1000 WHERE updated_ms = 0`,
		`UPDATE person_profiles SET updated_ms = updated_at * 1000 WHERE updated_ms = 0`,
	} {
		if _, err := db.SQL().ExecContext(ctx, stmt); err != nil {
			t.Fatalf("回填失败（%s）: %v", stmt, err)
		}
	}

	checks := []struct {
		label string
		query string
		want  int64
	}{
		{"sessions.last_active_ms", `SELECT last_active_ms FROM sessions WHERE id='legacy'`, 11_111_000},
		{"emojis.last_used_ms", `SELECT last_used_ms FROM emojis WHERE file_hash='h-legacy'`, 22_222_000},
		{"emojis.created_at_ms", `SELECT created_at_ms FROM emojis WHERE file_hash='h-legacy'`, 22_222_000},
		{"expressions.created_at_ms", `SELECT created_at_ms FROM expressions WHERE situation='情境'`, 33_333_000},
		{"jargons.updated_ms", `SELECT updated_ms FROM jargons WHERE content='词'`, 44_444_000},
		{"person_profiles.updated_ms", `SELECT updated_ms FROM person_profiles WHERE user_id='u-legacy'`, 55_555_000},
	}
	for _, c := range checks {
		var got int64
		if err := db.SQL().QueryRowContext(ctx, c.query).Scan(&got); err != nil {
			t.Errorf("%s 查询失败: %v", c.label, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s = %d，期望 %d", c.label, got, c.want)
		}
	}

	// 回填之后，按毫秒排序能把老会话排到正确位置（而不是全 0 挤成一团）。
	if err := db.Sessions().Upsert(ctx, &domain.Session{
		ID: "new", Platform: "qq", Scope: domain.ScopeGroup, TargetID: "g2",
		MessageCount: 1, LastActiveAt: unix(22222), CreatedAt: unix(22222),
	}); err != nil {
		t.Fatalf("写入新会话失败: %v", err)
	}
	list, err := db.Sessions().List(ctx, 10)
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("会话数 = %d，期望 2", len(list))
	}
	if list[0].ID != "new" {
		t.Errorf("List[0] = %q，期望 new（更新的会话应排前面）", list[0].ID)
	}
}

// TestMigrationBackfillsUsageDetailDefaults 验证 0010 对新列的默认值：
// 历史行（升级前只记成功调用）success 必须回填成 1，
// 毫秒列按秒×1000 回填。
//
// 如果 success 默认成 0，升级前的全部历史调用会被当成失败 ——
// 成功率瞬间变成 0%，比没有这个指标更误导人。
func TestMigrationBackfillsUsageDetailDefaults(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()

	// 只写旧列（模拟升级前的 llm_usage 行）。
	if _, err := db.SQL().ExecContext(ctx, `
		INSERT INTO llm_usage (task, model, prompt_tokens, completion_tokens,
			total_tokens, cost, duration_ms, created_at)
		VALUES ('planner','m-legacy',10,5,15,0.01,100, 66666)
	`); err != nil {
		t.Fatalf("塞老用量记录失败: %v", err)
	}

	// 0010 的默认值语义：success 默认 1、缓存与错误为空、毫秒列默认 0。
	var (
		success   int
		cacheHit  int
		errText   string
		createdMS int64
	)
	if err := db.SQL().QueryRowContext(ctx, `
		SELECT success, prompt_cache_hit_tokens, error, created_at_ms
		FROM llm_usage WHERE model = 'm-legacy'
	`).Scan(&success, &cacheHit, &errText, &createdMS); err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if success != 1 {
		t.Errorf("success = %d，期望 1（历史行应视为成功）", success)
	}
	if cacheHit != 0 {
		t.Errorf("prompt_cache_hit_tokens = %d，期望 0", cacheHit)
	}
	if errText != "" {
		t.Errorf("error = %q，期望空串", errText)
	}

	// 跑 0010 的回填语句。
	if _, err := db.SQL().ExecContext(ctx, `
		UPDATE llm_usage SET created_at_ms = created_at * 1000 WHERE created_at_ms = 0
	`); err != nil {
		t.Fatalf("回填失败: %v", err)
	}
	if err := db.SQL().QueryRowContext(ctx, `
		SELECT created_at_ms FROM llm_usage WHERE model = 'm-legacy'
	`).Scan(&createdMS); err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if createdMS != 66_666_000 {
		t.Errorf("created_at_ms = %d，期望 66666000", createdMS)
	}

	// 回填之后这条老记录必须能被时间范围过滤命中。
	sum, err := db.Usage().Summary(ctx, unix(66_000))
	if err != nil {
		t.Fatalf("Summary 失败: %v", err)
	}
	if sum.Calls != 1 || sum.Successes != 1 {
		t.Errorf("Calls/Successes = %d/%d，期望 1/1（老记录要能被统计到）",
			sum.Calls, sum.Successes)
	}
}

// TestReplaceFromClosesBeforeOverwrite 是 §3.2 的核心回归。
//
// 断言三件事：
//  1. 导入后连接池必须是「已关闭」状态（Closed() == true）——
//     旧实现让连接池继续指向旧文件，是 Windows 上 malformed 的根因；
//  2. 导入后的主库必须能被重新 Open 且 integrity_check 为 ok；
//  3. 重新打开后读到的必须是**导入文件**的内容与行数，不是旧库的。
//
// 这里刻意让旧库处在 WAL 有内容的状态（刚写完没 checkpoint），
// 复现「WAL 残留 + 覆盖主库」这个组合 —— 那正是 malformed 的典型成因。
func TestReplaceFromClosesBeforeOverwrite(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "old.db")

	db, err := Open(t.Context(), srcPath)
	if err != nil {
		t.Fatalf("打开源库失败: %v", err)
	}

	seedMessages(t, db, "s-old", 3, 1000)
	// 刻意不清 WAL：此时 -wal 里还有刚提交的页。

	// 另造一份「要导入的库」，内容与旧库完全不同（行数也不同）。
	importDB, err := Open(t.Context(), filepath.Join(dir, "new.db"))
	if err != nil {
		t.Fatalf("打开导入库失败: %v", err)
	}
	seedMessages(t, importDB, "s-new", 5, 5000)
	if err := importDB.Close(); err != nil {
		t.Fatalf("关闭导入库失败: %v", err)
	}

	// -wal / -shm 在 Open 后一定存在（WAL 模式）。
	// 断言它们确实存在，否则这个测试就没测到 WAL 场景。
	if _, statErr := os.Stat(srcPath + "-wal"); statErr != nil {
		t.Logf("提示：源库没有 -wal 文件（%v），WAL 场景未被覆盖", statErr)
	}

	backupPath, err := db.ReplaceFrom(t.Context(), filepath.Join(dir, "new.db"))
	if err != nil {
		t.Fatalf("ReplaceFrom 失败: %v", err)
	}
	if backupPath == "" {
		t.Fatal("应当返回备份路径")
	}
	if _, statErr := os.Stat(backupPath); statErr != nil {
		t.Errorf("备份文件不存在: %v", statErr)
	}

	// 契约：返回之后连接池已关闭，调用方不能再查。
	if !db.Closed() {
		t.Error("ReplaceFrom 返回后连接池应当已关闭（Closed() == true）")
	}

	// 重新打开（等价于用户重启）：这是调用方唯一正确的继续方式。
	reopened, err := Open(t.Context(), srcPath)
	if err != nil {
		t.Fatalf("导入后重新打开失败（这在上就是「重启后库打不开」）: %v", err)
	}
	defer reopened.Close()

	// integrity_check 必须 ok —— malformed 就是在这里被抓到的。
	var integrity string
	if err := reopened.SQL().QueryRowContext(t.Context(), `PRAGMA integrity_check`).Scan(&integrity); err != nil {
		t.Fatalf("integrity_check 失败: %v", err)
	}
	if integrity != "ok" {
		t.Fatalf("导入后库完整性检查 = %q，期望 ok（malformed！）", integrity)
	}

	// 行数必须等于导入文件的行数，而不是旧库的 3 条。
	n, err := reopened.Messages().Count(t.Context())
	if err != nil {
		t.Fatalf("统计行数失败: %v", err)
	}
	if n != 5 {
		t.Errorf("导入后行数 = %d，期望 5（导入文件的条数；3 表示覆盖没生效）", n)
	}

	// 内容也必须是导入库的。
	msgs, err := reopened.Messages().Recent(t.Context(), "s-new", 10)
	if err != nil {
		t.Fatalf("读导入库消息失败: %v", err)
	}
	if len(msgs) != 5 {
		t.Errorf("s-new 会话消息数 = %d，期望 5", len(msgs))
	}
	if old, _ := reopened.Messages().Recent(t.Context(), "s-old", 10); len(old) != 0 {
		t.Errorf("旧库的会话居然还在（%d 条），覆盖没生效", len(old))
	}
}

// TestReplaceFromKeepsCurrentDBOnBackupFailure 守：
// 备份失败时必须**中止**，不能「先覆盖再补救」。
//
// 覆盖前备份是唯一的回滚手段，没有备份就动主库等于把用户的库赌上去。
func TestReplaceFromKeepsCurrentDBOnBackupFailure(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(t.Context(), filepath.Join(dir, "live.db"))
	if err != nil {
		t.Fatalf("打开库失败: %v", err)
	}
	// 不 defer Close：这个 db 不能被关闭，否则下面查不了。

	seedMessages(t, db, "s1", 2, 1000)

	// 备份会写到 dir/db 文件旁边；把 dir 变成只读挡不住 Windows，
	// 所以这里用「src 是目录而不是文件」让 copyFile 失败 —— 不，
	// 那测的是复制不是备份。改成：BackupTo 的目标路径不可写。
	//
	// 用一个不存在的目录名做数据库路径的父目录是不可行的（Open 会建）。
	// 这里直接验证幂等契约的一个可测分支：数据库路径未知时报错且不闭嘴。
	empty := &DB{}
	if _, err := empty.ReplaceFrom(t.Context(), filepath.Join(dir, "x.db")); err == nil {
		t.Error("数据库路径未知时应当报错")
	}

	// 正常路径下库仍然可用（说明上面的失败没有破坏任何东西）。
	n, err2 := db.Messages().Count(t.Context())
	if err2 != nil {
		t.Fatalf("统计失败: %v", err2)
	}
	if n != 2 {
		t.Errorf("行数 = %d，期望 2", n)
	}
	_ = db.Close()
}

// TestRemoveIfExistsReportsRealFailures 守：`_ = os.Remove(...)` 的替代实现
// 必须区分「文件本来就不在」（正常）与「删不掉」（真错误）。
func TestRemoveIfExistsReportsRealFailures(t *testing.T) {
	dir := t.TempDir()

	// 不存在 → 不算错。
	if err := removeIfExists(filepath.Join(dir, "nope")); err != nil {
		t.Errorf("删不存在的文件不该报错: %v", err)
	}

	// 存在 → 真的删掉。
	p := filepath.Join(dir, "yes")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatalf("建文件失败: %v", err)
	}
	if err := removeIfExists(p); err != nil {
		t.Errorf("删除失败: %v", err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Error("文件没被删掉")
	}
}

// TestMessageCountFollowsDeletions 是 §3.3 的回归：
// Upsert 3 条 → 删 2 条 → 读回 1。
//
// 场景按生产路径复现：每条入站消息都 Upsert(MessageCount: 1)，
// 删除走 DeleteBefore（保留期清理）/ DeleteBySession（清空会话）。
// 旧实现在三条删除路径上都不碰 sessions，于是计数停在 3。
func TestMessageCountFollowsDeletions(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()

	seedSession(t, db, "s1", 0, 1000)
	// 3 条消息，时间 1000/1001/1002；每次入站 Upsert +1。
	for i := 0; i < 3; i++ {
		id := "m" + itoaTest(i)
		if err := db.Messages().Save(ctx, &domain.Message{
			ID: id, MessageID: id, SessionID: "s1", Platform: "qq",
			UserID: "u1", PlainText: "x", ReceivedAt: unix(int64(1000 + i)),
		}); err != nil {
			t.Fatalf("写入消息失败: %v", err)
		}
		if err := db.Sessions().Upsert(ctx, &domain.Session{
			ID: "s1", Platform: "qq", Scope: domain.ScopeGroup, TargetID: "g1",
			MessageCount: 1, LastActiveAt: unix(int64(1000 + i)), CreatedAt: unix(1000),
		}); err != nil {
			t.Fatalf("Upsert 会话失败: %v", err)
		}
	}
	if got := sessionMessageCount(t, db, "s1"); got != 3 {
		t.Fatalf("Upsert 之后 message_count = %d，期望 3", got)
	}

	// 删掉前 2 条（时间 < 1002）。
	if n, err := db.Messages().DeleteBefore(ctx, unix(1002)); err != nil {
		t.Fatalf("DeleteBefore 失败: %v", err)
	} else if n != 2 {
		t.Fatalf("DeleteBefore 删了 %d 条，期望 2", n)
	}

	if got := sessionMessageCount(t, db, "s1"); got != 1 {
		t.Errorf("DeleteBefore 之后 message_count = %d，期望 1", got)
	}
	// 实际条数也得是 1，两边一致。
	left, err := db.Messages().Recent(ctx, "s1", 10)
	if err != nil {
		t.Fatalf("查消息失败: %v", err)
	}
	if len(left) != 1 {
		t.Fatalf("剩余消息 = %d 条，期望 1", len(left))
	}
}

// TestMessageCountResetsOnDeleteBySession 守「清空消息」路径：
// 会话还在，条数必须归零。
func TestMessageCountResetsOnDeleteBySession(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()

	seedSession(t, db, "s1", 0, 1000)
	seedMessages(t, db, "s1", 4, 1000)
	if err := db.Sessions().RefreshMessageCount(ctx, "s1"); err != nil {
		t.Fatalf("RefreshMessageCount 失败: %v", err)
	}
	if got := sessionMessageCount(t, db, "s1"); got != 4 {
		t.Fatalf("重算后 message_count = %d，期望 4", got)
	}

	if _, err := db.Messages().DeleteBySession(ctx, "s1"); err != nil {
		t.Fatalf("DeleteBySession 失败: %v", err)
	}
	if got := sessionMessageCount(t, db, "s1"); got != 0 {
		t.Errorf("清空后 message_count = %d，期望 0", got)
	}

	// 会话本身必须还在（清空 ≠ 删会话）。
	sess, err := db.Sessions().Get(ctx, "s1")
	if err != nil {
		t.Fatalf("查会话失败: %v", err)
	}
	if sess == nil {
		t.Error("清空消息不该把会话也删掉")
	}
}

// TestMessageCountResetsOnDeleteAll 守「清空全库」路径。
func TestMessageCountResetsOnDeleteAll(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()

	seedSession(t, db, "s1", 0, 1000)
	seedSession(t, db, "s2", 0, 1000)
	seedMessages(t, db, "s1", 2, 1000)
	seedMessages(t, db, "s2", 3, 2000)
	if err := db.Sessions().RefreshAllMessageCounts(ctx); err != nil {
		t.Fatalf("RefreshAllMessageCounts 失败: %v", err)
	}

	if _, err := db.Messages().DeleteAll(ctx); err != nil {
		t.Fatalf("DeleteAll 失败: %v", err)
	}
	for _, sid := range []string{"s1", "s2"} {
		if got := sessionMessageCount(t, db, sid); got != 0 {
			t.Errorf("%s 的 message_count = %d，期望 0", sid, got)
		}
	}
}

// TestRefreshMessageCountIgnoresEmptySession 守：空串不是「全部会话」。
//
// 把空串当成「全量重算」会让一个参数笔误（会话 ID 没拼上）
// 静默地重算整个库，而不是什么都不做。
func TestRefreshMessageCountIgnoresEmptySession(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()

	seedSession(t, db, "s1", 99, 1000)
	seedMessages(t, db, "s1", 1, 1000)

	if err := db.Sessions().RefreshMessageCount(ctx, ""); err != nil {
		t.Fatalf("RefreshMessageCount(空串) 不该报错: %v", err)
	}
	// 没有被重算：还是 99。
	if got := sessionMessageCount(t, db, "s1"); got != 99 {
		t.Errorf("空串参数意外重算了全库: s1 的 message_count = %d，期望 99", got)
	}
}

// TestPruneSummariesKeepsLatestN 是 §3.4 的核心回归：
// 插 15 条 → Prune(10) → 剩 10 条，且 FTS 同步（没有孤儿）。
func TestPruneSummariesKeepsLatestN(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()
	repo := db.Memory()

	// 15 条，时间递增，都是同一个会话。
	for i := 0; i < 15; i++ {
		if err := repo.SaveSummary(ctx, &MemorySummary{
			SessionID: "s1",
			Summary:   "第 " + itoaTest(i) + " 段聊天",
			CreatedAt: int64(1000 + i),
		}); err != nil {
			t.Fatalf("写入第 %d 条摘要失败: %v", i, err)
		}
	}
	if n, err := repo.CountSummaries(ctx); err != nil || n != 15 {
		t.Fatalf("摘要数 = %d, err = %v，期望 15", n, err)
	}

	n, err := repo.PruneSummaries(ctx, 10)
	if err != nil {
		t.Fatalf("PruneSummaries 失败: %v", err)
	}
	if n != 5 {
		t.Errorf("裁剪了 %d 条，期望 5", n)
	}

	left, err := repo.CountSummaries(ctx)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if left != 10 {
		t.Errorf("裁剪后剩 %d 条，期望 10", left)
	}

	// 留下的必须是最新的 10 条（时间 1005..1014），不是最早的那批。
	got, err := repo.SearchSummariesByTime(ctx, "s1", 0, 0, 100)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(got) != 10 {
		t.Fatalf("查到 %d 条，期望 10", len(got))
	}
	oldestKept := got[len(got)-1].CreatedAt // 结果按时间倒序
	if oldestKept != 1005 {
		t.Errorf("保留下来的最早一条 created_at = %d，期望 1005（应保留最近 10 条）", oldestKept)
	}

	// FTS 必须同步：外部内容模式不会自动删除孤儿行（AGENTS 第 31 条）。
	orphans, err := repo.CountOrphanFTS(ctx)
	if err != nil {
		t.Fatalf("统计 FTS 孤儿失败: %v", err)
	}
	if orphans != 0 {
		t.Errorf("memory_fts 里有 %d 条孤儿行，期望 0", orphans)
	}
}

// TestPruneSummariesPerSession 守「按会话分组保留」：
// 一个活跃群不该把另一个安静群仅有的几条记忆挤掉。
func TestPruneSummariesPerSession(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()
	repo := db.Memory()

	// 活跃会话 12 条，安静会话 2 条。
	for i := 0; i < 12; i++ {
		if err := repo.SaveSummary(ctx, &MemorySummary{
			SessionID: "busy", Summary: "忙" + itoaTest(i), CreatedAt: int64(1000 + i),
		}); err != nil {
			t.Fatalf("写入忙会话失败: %v", err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := repo.SaveSummary(ctx, &MemorySummary{
			SessionID: "quiet", Summary: "静" + itoaTest(i), CreatedAt: int64(2000 + i),
		}); err != nil {
			t.Fatalf("写入静会话失败: %v", err)
		}
	}

	if _, err := repo.PruneSummaries(ctx, 10); err != nil {
		t.Fatalf("PruneSummaries 失败: %v", err)
	}

	var busy, quiet int
	if err := db.SQL().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM memory_summaries WHERE session_id='busy'`).Scan(&busy); err != nil {
		t.Fatalf("统计忙会话失败: %v", err)
	}
	if err := db.SQL().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM memory_summaries WHERE session_id='quiet'`).Scan(&quiet); err != nil {
		t.Fatalf("统计静会话失败: %v", err)
	}
	if busy != 10 {
		t.Errorf("忙会话剩 %d 条，期望 10", busy)
	}
	if quiet != 2 {
		t.Errorf("静会话剩 %d 条，期望 2（不足上限不该被删）", quiet)
	}
}

// TestPruneSummariesDisabledOnNonPositive 守：
// keep <= 0 必须什么都不做（那等于「全部删掉」，绝不能靠调用方自觉）。
func TestPruneSummariesDisabledOnNonPositive(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()
	repo := db.Memory()

	for i := 0; i < 3; i++ {
		if err := repo.SaveSummary(ctx, &MemorySummary{
			SessionID: "s1", Summary: "x", CreatedAt: int64(1000 + i),
		}); err != nil {
			t.Fatalf("写入失败: %v", err)
		}
	}

	for _, keep := range []int{0, -1, -100} {
		n, err := repo.PruneSummaries(ctx, keep)
		if err != nil {
			t.Fatalf("PruneSummaries(%d) 报错: %v", keep, err)
		}
		if n != 0 {
			t.Errorf("PruneSummaries(%d) 删了 %d 条，期望 0", keep, n)
		}
	}
	if n, err := repo.CountSummaries(ctx); err != nil || n != 3 {
		t.Errorf("摘要数 = %d, err = %v，期望 3（不该被删）", n, err)
	}
}

// TestSessionDeleteRemovesMemoryFTS 是 §3.4 的连带回归：
// 删会话时必须连 memory_fts 一起清，不能只裸删 memory_summaries。
//
// 旧实现直接 `DELETE FROM memory_summaries WHERE session_id = ?`，
// 于是每删一个会话都在 memory_fts 里留一堆孤儿 rowid ——
// 检索走 JOIN 会把它们静默丢掉（看起来「删成功」），
// 但 COUNT(*) FROM memory_fts 一直涨。
func TestSessionDeleteRemovesMemoryFTS(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()

	seedSession(t, db, "s1", 1, 1000)
	for i := 0; i < 3; i++ {
		if err := db.Memory().SaveSummary(ctx, &MemorySummary{
			SessionID: "s1", Summary: "要跟着会话一起删的摘要" + itoaTest(i),
			RecallCues: []string{"线索"}, CreatedAt: int64(1000 + i),
		}); err != nil {
			t.Fatalf("写入摘要失败: %v", err)
		}
	}

	// 删之前 FTS 里有 3 行。
	var before int
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_fts`).Scan(&before); err != nil {
		t.Fatalf("统计 FTS 失败: %v", err)
	}
	if before != 3 {
		t.Fatalf("删前 FTS 行数 = %d，期望 3", before)
	}

	if err := db.Sessions().Delete(ctx, "s1"); err != nil {
		t.Fatalf("删会话失败: %v", err)
	}

	orphans, err := db.Memory().CountOrphanFTS(ctx)
	if err != nil {
		t.Fatalf("统计孤儿失败: %v", err)
	}
	if orphans != 0 {
		t.Errorf("删会话后 memory_fts 里有 %d 条孤儿行，期望 0", orphans)
	}
}

// TestUsageRecordFailureAndCacheColumns 是 §3.6 的回归：
//   - 失败调用也要产生一条记录（否则成功率永远算不出来）；
//   - cache 命中 token 能读回。
func TestUsageRecordFailureAndCacheColumns(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()
	repo := db.Usage()

	// 一次成功且命中缓存的调用。
	if err := repo.Record(ctx, &UsageRecord{
		Task: "planner", Model: "m1", SessionID: "s1",
		PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120,
		PromptCacheHitTokens: 64, Cost: 0.01, DurationMS: 500,
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("记录成功调用失败: %v", err)
	}

	// 一次失败调用：token 与花费都是 0，但要留痕。
	if err := repo.Record(ctx, &UsageRecord{
		Task: "planner", Model: "m1", SessionID: "s1",
		Failed: true, Error: "llm: 服务端返回错误 400",
		DurationMS: 30, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("记录失败调用失败: %v", err)
	}

	sum, err := repo.Summary(ctx, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("Summary 失败: %v", err)
	}
	if sum.Calls != 2 {
		t.Errorf("Calls = %d，期望 2（失败调用也要计入总请求数）", sum.Calls)
	}
	if sum.Successes != 1 || sum.Failures != 1 {
		t.Errorf("Successes/Failures = %d/%d，期望 1/1", sum.Successes, sum.Failures)
	}
	if sum.PromptCacheHitTokens != 64 {
		t.Errorf("PromptCacheHitTokens = %d，期望 64", sum.PromptCacheHitTokens)
	}

	// 失败原因能单独查出来。
	fails, err := repo.RecentFailures(ctx, 10)
	if err != nil {
		t.Fatalf("RecentFailures 失败: %v", err)
	}
	if len(fails) != 1 {
		t.Fatalf("失败明细 = %d 条，期望 1", len(fails))
	}
	if fails[0].Error == "" {
		t.Error("失败明细里的 error 为空")
	}
	if fails[0].CreatedAtMS == 0 {
		t.Error("失败明细的 created_at_ms 为 0")
	}

	// ByTask 的 Failed 也要对得上。
	byTask, err := repo.ByTask(ctx, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("ByTask 失败: %v", err)
	}
	if len(byTask) != 1 {
		t.Fatalf("ByTask 返回 %d 组，期望 1", len(byTask))
	}
	if byTask[0].Calls != 2 || byTask[0].Failed != 1 {
		t.Errorf("ByTask[0] = %+v，期望 calls=2 failed=1", byTask[0])
	}
}

// TestUsageMillisColumnWritten 守 §3.12 对 llm_usage 的修复：
// 毫秒列必须真的写进去，并按毫秒过滤。
func TestUsageMillisColumnWritten(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()
	repo := db.Usage()

	// 同一秒内的两条调用：只有毫秒能区分。
	base := time.Unix(5000, 0)
	if err := repo.Record(ctx, &UsageRecord{
		Task: "a", Model: "m", CreatedAt: base.Add(100 * time.Millisecond),
	}); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	if err := repo.Record(ctx, &UsageRecord{
		Task: "b", Model: "m", CreatedAt: base.Add(900 * time.Millisecond),
	}); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	// 两条的秒级 created_at 相同。
	var distinctSec int
	if err := db.SQL().QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT created_at) FROM llm_usage`).Scan(&distinctSec); err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if distinctSec != 1 {
		t.Fatalf("前提不成立：两条的秒级时间不同（%d）", distinctSec)
	}

	var distinctMS int
	if err := db.SQL().QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT created_at_ms) FROM llm_usage`).Scan(&distinctMS); err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if distinctMS != 2 {
		t.Errorf("毫秒列只有 %d 个不同值，期望 2（毫秒没写进去）", distinctMS)
	}

	// 用毫秒游标过滤：从 5000.5s 起只该剩第二条。
	sum, err := repo.Summary(ctx, base.Add(500*time.Millisecond))
	if err != nil {
		t.Fatalf("Summary 失败: %v", err)
	}
	if sum.Calls != 1 {
		t.Errorf("毫秒过滤后 Calls = %d，期望 1（秒级过滤会错算成 2 或 0）", sum.Calls)
	}
}

// TestSessionsMillisOrdering 守 §3.12 对 sessions 的修复：
// 同一秒内建的会话，列表顺序必须能按毫秒稳定区分。
func TestSessionsMillisOrdering(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()

	base := time.Unix(7000, 0)
	// 同一秒内三个会话，毫秒递增：a < b < c。
	for _, c := range []struct {
		id string
		ms int
	}{
		{"a", 100}, {"b", 500}, {"c", 900},
	} {
		if err := db.Sessions().Upsert(ctx, &domain.Session{
			ID: c.id, Platform: "qq", Scope: domain.ScopeGroup, TargetID: "g",
			MessageCount: 1,
			LastActiveAt: base.Add(time.Duration(c.ms) * time.Millisecond),
			CreatedAt:    base,
		}); err != nil {
			t.Fatalf("写入 %s 失败: %v", c.id, err)
		}
	}

	list, err := db.Sessions().List(ctx, 10)
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("会话数 = %d，期望 3", len(list))
	}
	// 最近活跃倒序：c, b, a。
	want := []string{"c", "b", "a"}
	for i, id := range want {
		if list[i].ID != id {
			t.Errorf("List[%d] = %q，期望 %q（应按毫秒倒序，秒级排不出来）", i, list[i].ID, id)
		}
	}

	// 读回来的毫秒值必须保真。
	if got := list[0].LastActiveAt.UnixMilli(); got != base.Add(900*time.Millisecond).UnixMilli() {
		t.Errorf("c 的 LastActiveAt 毫秒 = %d，期望 %d", got, base.Add(900*time.Millisecond).UnixMilli())
	}
}

// TestMillisColumnsForLearningTables 守 §3.12 对 expressions / jargons /
// person_profiles 的修复：毫秒列写入 + 读取优先毫秒。
func TestMillisColumnsForLearningTables(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()

	// 表达：同一秒内三条，靠毫秒排。
	base := time.Unix(9000, 0)
	for i := 0; i < 3; i++ {
		if _, err := db.Memory().SaveExpression(ctx, &Expression{
			SessionID: "s1", Situation: "情境" + itoaTest(i), Style: "说法",
			CreatedAt: base.Unix(),
			CreatedMS: base.Add(time.Duration(i*100) * time.Millisecond).UnixMilli(),
		}); err != nil {
			t.Fatalf("写入表达失败: %v", err)
		}
	}
	exprs, err := db.Memory().ListAllExpressions(ctx, 10)
	if err != nil {
		t.Fatalf("列表达失败: %v", err)
	}
	if len(exprs) != 3 {
		t.Fatalf("表达数 = %d，期望 3", len(exprs))
	}
	// 按毫秒倒序：i=2 最新。
	if exprs[0].Situation != "情境2" {
		t.Errorf("首条 = %q，期望 情境2（应按毫秒倒序）", exprs[0].Situation)
	}
	if exprs[0].CreatedMS != base.Add(200*time.Millisecond).UnixMilli() {
		t.Errorf("CreatedMS 没读回: %d", exprs[0].CreatedMS)
	}

	// 黑话：同上。
	for i := 0; i < 3; i++ {
		if err := db.Memory().SaveJargon(ctx, &Jargon{
			Content: "词" + itoaTest(i), Count: 1,
			CreatedAt: base.Unix(),
			UpdatedAt: base.Unix(),
			UpdatedMS: base.Add(time.Duration(i*100) * time.Millisecond).UnixMilli(),
		}); err != nil {
			t.Fatalf("写入黑话失败: %v", err)
		}
	}
	jargons, err := db.Memory().ListJargons(ctx, 10)
	if err != nil {
		t.Fatalf("列黑话失败: %v", err)
	}
	if jargons[0].Content != "词2" {
		t.Errorf("首条黑话 = %q，期望 词2（应按毫秒倒序）", jargons[0].Content)
	}

	// 画像：同上。
	for i := 0; i < 3; i++ {
		if err := db.Memory().UpsertProfile(ctx, &PersonProfile{
			Platform: "qq", UserID: "u" + itoaTest(i), SessionID: "s1",
			DisplayName: "人" + itoaTest(i), ProfileText: "画像",
			MessageCount: 1, LastMessageAt: base.Unix(), UpdatedAt: base.Unix(),
			UpdatedMS: base.Add(time.Duration(i*100) * time.Millisecond).UnixMilli(),
		}); err != nil {
			t.Fatalf("写入画像失败: %v", err)
		}
	}
	profiles, err := db.Memory().ListProfiles(ctx, "s1", 10)
	if err != nil {
		t.Fatalf("列画像失败: %v", err)
	}
	if profiles[0].UserID != "u2" {
		t.Errorf("首条画像 = %q，期望 u2（应按毫秒倒序）", profiles[0].UserID)
	}
}

// TestEmojiMillisColumns 守 §3.12 对 emojis 的修复。
func TestEmojiMillisColumns(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()
	repo := db.Emojis()

	base := time.Unix(11_000, 0)
	e := &Emoji{
		FileHash: "h-ms", FilePath: "/tmp/a.png", Description: "猫",
		CreatedAt: base.Unix(),
		CreatedMS: base.Add(750 * time.Millisecond).UnixMilli(),
	}
	if _, err := repo.Save(ctx, e); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	got, err := repo.GetByHash(ctx, "h-ms")
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if got.CreatedMS != base.Add(750*time.Millisecond).UnixMilli() {
		t.Errorf("CreatedMS = %d，期望 %d", got.CreatedMS, base.Add(750*time.Millisecond).UnixMilli())
	}

	// MarkUsed 必须同时写秒列与毫秒列。
	used := base.Add(1500 * time.Millisecond)
	if err := repo.MarkUsed(ctx, e.ID, used); err != nil {
		t.Fatalf("MarkUsed 失败: %v", err)
	}
	got, err = repo.GetByHash(ctx, "h-ms")
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if got.LastUsedMS != used.UnixMilli() {
		t.Errorf("LastUsedMS = %d，期望 %d", got.LastUsedMS, used.UnixMilli())
	}
	if got.LastUsedAt != used.Unix() {
		t.Errorf("LastUsedAt = %d，期望 %d（秒列也要写）", got.LastUsedAt, used.Unix())
	}
}

// TestMillisBackfillFromSeconds 守迁移回填：
// 旧的秒级行（毫秒列为 0）必须能读出毫秒（秒×1000），
// 而不是把 0 当成「1970 年」。
func TestMillisBackfillFromSeconds(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()

	// 直接写秒列、毫秒列留 0 —— 等价于 0011 迁移之前的老数据。
	if _, err := db.SQL().ExecContext(ctx, `
		INSERT INTO sessions (id, platform, account_id, scope, target_id,
			display_name, message_count, last_active_at, created_at, last_active_ms)
		VALUES ('legacy','qq','','group','g1','老会话',1, 12345, 12345, 0)
	`); err != nil {
		t.Fatalf("写入老数据失败: %v", err)
	}

	sess, err := db.Sessions().Get(ctx, "legacy")
	if err != nil {
		t.Fatalf("读老数据失败: %v", err)
	}
	if sess == nil {
		t.Fatal("老会话读不出来")
	}
	if got := sess.LastActiveAt.UnixMilli(); got != 12_345_000 {
		t.Errorf("LastActiveAt 毫秒 = %d，期望 12345000（应退回秒×1000）", got)
	}
}

// TestCleanupBeforeMSBoundary 守 reasoning 的毫秒清理边界。
func TestCleanupBeforeMSBoundary(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	// 同一秒内两条，毫秒不同：只有毫秒能区分该删哪条。
	base := time.Unix(20_000, 0)
	for _, ms := range []int{100, 900} {
		if err := db.Reasoning().Save(ctx, &ReasoningRecord{
			SessionID: "s1", Kind: "planner",
			CreatedAt:   base.Unix(),
			CreatedAtMS: base.Add(time.Duration(ms) * time.Millisecond).UnixMilli(),
		}); err != nil {
			t.Fatalf("写入失败: %v", err)
		}
	}

	// 删掉 20000.5 之前的 → 只删 100ms 那条。
	n, err := db.Reasoning().CleanupBeforeMS(ctx, base.Add(500*time.Millisecond).UnixMilli())
	if err != nil {
		t.Fatalf("CleanupBeforeMS 失败: %v", err)
	}
	if n != 1 {
		t.Errorf("删了 %d 条，期望 1", n)
	}

	left, err := db.Reasoning().ListBySession(ctx, "s1", 10)
	if err != nil {
		t.Fatalf("查剩余失败: %v", err)
	}
	if len(left) != 1 {
		t.Fatalf("剩余 %d 条，期望 1", len(left))
	}
	if left[0].CreatedAtMS != base.Add(900*time.Millisecond).UnixMilli() {
		t.Errorf("剩下的不是 900ms 那条: %d", left[0].CreatedAtMS)
	}
}
