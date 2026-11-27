package emoji

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// ============ 满额淘汰（§3.50 / §3.52） ============

// TestPickEvictionVictimPrefersLeastRecent 守淘汰判据：最久未使用优先。
func TestPickEvictionVictimPrefersLeastRecent(t *testing.T) {
	list := map[string]*store.Emoji{
		"aaa": {ID: 1, FileHash: "aaa", LastUsedAt: 300, UsageCount: 1},
		"bbb": {ID: 2, FileHash: "bbb", LastUsedAt: 100, UsageCount: 9}, // 最久没用
		"ccc": {ID: 3, FileHash: "ccc", LastUsedAt: 200, UsageCount: 1},
	}
	got := pickEvictionVictim(list)
	if got == nil || got.FileHash != "bbb" {
		t.Fatalf("淘太目标 = %v，期望 bbb（last_used_at 最小）", got)
	}
}

// TestPickEvictionVictimBreaksTieByUsageThenID 守并列时的决胜顺序。
//
// 决胜顺序必须确定：同一时刻两次调用要淘汰同一张，否则「删了哪张」
// 在日志里前后不一致，排查时无法复现。
func TestPickEvictionVictimBreaksTieByUsageThenID(t *testing.T) {
	// last_used_at 全为 0，比 usage_count。
	list := map[string]*store.Emoji{
		"aaa": {ID: 10, FileHash: "aaa", LastUsedAt: 0, UsageCount: 5},
		"bbb": {ID: 11, FileHash: "bbb", LastUsedAt: 0, UsageCount: 1}, // 最少用
		"ccc": {ID: 12, FileHash: "ccc", LastUsedAt: 0, UsageCount: 3},
	}
	if got := pickEvictionVictim(list); got == nil || got.FileHash != "bbb" {
		t.Fatalf("淘汰目标 = %v，期望 bbb（usage_count 最小）", got)
	}

	// usage_count 也全相等时比 id（越小越老）。
	list2 := map[string]*store.Emoji{
		"xxx": {ID: 30, FileHash: "xxx"},
		"yyy": {ID: 20, FileHash: "yyy"}, // id 最小
		"zzz": {ID: 40, FileHash: "zzz"},
	}
	if got := pickEvictionVictim(list2); got == nil || got.FileHash != "yyy" {
		t.Fatalf("淘汰目标 = %v，期望 yyy（id 最小）", got)
	}

	// 三维全等（理论上不会出现，但必须不抖）时按 file_hash，保证确定性。
	list3 := map[string]*store.Emoji{
		"mm": {ID: 1, FileHash: "mm"},
		"aa": {ID: 1, FileHash: "aa"},
	}
	first := pickEvictionVictim(list3)
	second := pickEvictionVictim(list3)
	if first == nil || second == nil || first.FileHash != second.FileHash {
		t.Fatalf("同一输入两次选出不同结果: %v vs %v", first, second)
	}
	if first.FileHash != "aa" {
		t.Errorf("淘汰目标 = %q，期望 aa（file_hash 兜底）", first.FileHash)
	}
}

// TestPickEvictionVictimEmpty 覆盖空库。
func TestPickEvictionVictimEmpty(t *testing.T) {
	if got := pickEvictionVictim(nil); got != nil {
		t.Errorf("空库应返回 nil，实际 %v", got)
	}
	if got := pickEvictionVictim(map[string]*store.Emoji{}); got != nil {
		t.Errorf("空 map 应返回 nil，实际 %v", got)
	}
}

// TestCollectEvictsWhenFull 守满额时「淘汰一张再收藏」，而不是「满了就停」。
//
// 参考 emoji_manager.py:1268-1278 满额走替换；我们按最久未用淘汰
// （偏离理由见 Collect 的注释）。这条测试锁住「淘汰后总数仍等于上限」。
func TestCollectEvictsWhenFull(t *testing.T) {
	m, db, dir := newTestManager(t, func(cfg *config.Config) {
		cfg.Emoji.MaxCount = 2
	})
	ctx := context.Background()

	// 先塞满两张。
	for i := 0; i < 2; i++ {
		if _, err := m.Collect(ctx, []byte{byte(i)}, "image/png", "s", "u"); err != nil {
			t.Fatalf("第 %d 次收藏失败: %v", i+1, err)
		}
	}
	before, err := db.Emojis().Random(ctx, 10)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(before) != 2 {
		t.Fatalf("库里有 %d 条，期望 2", len(before))
	}

	// 第三张：应淘汰一张后收进来。
	created, err := m.Collect(ctx, []byte{9, 9, 9}, "image/png", "s", "u")
	if err != nil {
		t.Fatalf("满额时收藏失败: %v", err)
	}
	if !created {
		t.Fatal("满额时应淘汰一张并收下新的，实际返回 false")
	}

	after, err := db.Emojis().Random(ctx, 10)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(after) != 2 {
		t.Errorf("淘汰后库里有 %d 条，期望仍为上限 2", len(after))
	}

	// 被淘汰的那张的文件必须真的删掉了 —— 否则盘上留孤儿。
	// 两条旧记录里必有一条消失。
	var survivors []string
	for _, e := range after {
		survivors = append(survivors, e.FileHash)
	}
	gone := 0
	for _, e := range before {
		found := false
		for _, h := range survivors {
			if h == e.FileHash {
				found = true
				break
			}
		}
		if !found {
			gone++
			if _, serr := os.Stat(e.FilePath); serr == nil {
				t.Errorf("被淘汰的 %s 的文件还在盘上: %s", e.FileHash, e.FilePath)
			}
		}
	}
	if gone != 1 {
		t.Errorf("被淘汰条数 = %d，期望 1", gone)
	}
	_ = dir
}

// TestCollectEvictsOldestByLastUsed 守淘汰的是「最久没用」的那张。
func TestCollectEvictsOldestByLastUsed(t *testing.T) {
	m, db, _ := newTestManager(t, func(cfg *config.Config) {
		cfg.Emoji.MaxCount = 2
	})
	ctx := context.Background()

	oldBytes := []byte("old-emoji")
	newBytes := []byte("new-emoji")
	if _, err := m.Collect(ctx, oldBytes, "image/png", "s", "u"); err != nil {
		t.Fatalf("收藏失败: %v", err)
	}
	if _, err := m.Collect(ctx, newBytes, "image/png", "s", "u"); err != nil {
		t.Fatalf("收藏失败: %v", err)
	}

	// 把「new-emoji」标成最近用过（让 old-emoji 变成最久未用）。
	all, err := db.Emojis().Random(ctx, 10)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	for _, e := range all {
		if string(e.FileHash) == "" {
			continue
		}
		if e.FilePath != "" {
			// 用 LastUsedAt 区分：把其中一张的使用时间推到现在。
			if fileContains(t, e.FilePath, newBytes) {
				if err := db.Emojis().MarkUsed(ctx, e.ID, time.Now()); err != nil {
					t.Fatalf("标记使用失败: %v", err)
				}
			}
		}
	}

	// 第三张触发淘汰。
	if _, err := m.Collect(ctx, []byte("third"), "image/png", "s", "u"); err != nil {
		t.Fatalf("收藏失败: %v", err)
	}

	// old-emoji 应被淘汰（它的 last_used_at = 0）。
	if _, err := db.Emojis().GetByHash(ctx, hashOf(oldBytes)); err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	got, err := db.Emojis().GetByHash(ctx, hashOf(oldBytes))
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if got != nil {
		t.Error("最久未用的 old-emoji 应被淘汰，实际还在库里")
	}
}

// fileContains 判断文件内容是否等于 want。
func fileContains(t *testing.T, path string, want []byte) bool {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return bytes.Equal(data, want)
}

// ============ 定期维护（§3.17 第 1 件） ============

// TestMaintainRegistersNewFilesInDir 守「手工丢进 emoji.dir 的图会被注册」。
//
// 这是「零运维」的核心：没有这条，用户想加表情只能靠别人在群里发一张。
func TestMaintainRegistersNewFilesInDir(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	pngData := makePNG(t)
	strayPath := filepath.Join(m.cfg.Get().Emoji.Dir, "手工放进来的.png")
	if err := os.MkdirAll(filepath.Dir(strayPath), 0o755); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}
	if err := os.WriteFile(strayPath, pngData, 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}

	res, err := m.Maintain(ctx)
	if err != nil {
		t.Fatalf("维护失败: %v", err)
	}
	if res.Registered != 1 {
		t.Errorf("注册数 = %d，期望 1", res.Registered)
	}

	got, err := db.Emojis().GetByHash(ctx, hashOf(pngData))
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if got == nil {
		t.Fatal("目录里的新文件没有被注册进库")
	}

	// 参考明确不移动、不删除 data/emoji 下的原文件（:1191）。
	if _, serr := os.Stat(strayPath); serr != nil {
		t.Errorf("原文件被动了: %v", serr)
	}
}

// TestMaintainRegistersOnlyOnePerRound 守「每轮最多注册一个」的节流。
//
// 参考 emoji_manager.py:1189-1191 处理完一个就 break，理由是
// 「避免积压文件连续触发模型请求」（每注册一张都要调 VLM 打标签）。
func TestMaintainRegistersOnlyOnePerRound(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	// 放 3 张内容不同的图。
	for i := 0; i < 3; i++ {
		data := makePNGWithSeed(t, uint8(i+1))
		path := filepath.Join(m.cfg.Get().Emoji.Dir, "stray-"+string(rune('a'+i))+".png")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("建目录失败: %v", err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatalf("写文件失败: %v", err)
		}
	}

	res, err := m.Maintain(ctx)
	if err != nil {
		t.Fatalf("维护失败: %v", err)
	}
	if res.Registered != 1 {
		t.Errorf("单轮注册数 = %d，期望 1（每轮最多一个）", res.Registered)
	}
	if n, _ := db.Emojis().Count(ctx); n != 1 {
		t.Errorf("库里有 %d 条，期望 1", n)
	}

	// 再跑两轮应该把剩下的也收完。
	for i := 0; i < 2; i++ {
		if _, err := m.Maintain(ctx); err != nil {
			t.Fatalf("第 %d 轮维护失败: %v", i+2, err)
		}
	}
	if n, _ := db.Emojis().Count(ctx); n != 3 {
		t.Errorf("三轮后库里有 %d 条，期望 3", n)
	}
}

// TestMaintainSkipsAlreadyRegisteredFiles 守幂等：已入库的文件不会被重复注册。
func TestMaintainSkipsAlreadyRegisteredFiles(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	data := makePNG(t)
	if _, err := m.Collect(ctx, data, "image/png", "s", "u"); err != nil {
		t.Fatalf("收藏失败: %v", err)
	}

	// 再跑维护：Collect 写的那份文件已经在库里，不该再注册。
	res, err := m.Maintain(ctx)
	if err != nil {
		t.Fatalf("维护失败: %v", err)
	}
	if res.Registered != 0 {
		t.Errorf("注册数 = %d，期望 0（都已入库）", res.Registered)
	}
	if n, _ := db.Emojis().Count(ctx); n != 1 {
		t.Errorf("库里有 %d 条，期望 1", n)
	}
}

// TestMaintainRemovesRecordsWithMissingFiles 守完整性检查：
// 库里有记录但文件没了 → 删记录（参考 :1081-1125）。
func TestMaintainRemovesRecordsWithMissingFiles(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	data := makePNG(t)
	if _, err := m.Collect(ctx, data, "image/png", "s", "u"); err != nil {
		t.Fatalf("收藏失败: %v", err)
	}

	list, err := db.Emojis().Random(ctx, 1)
	if err != nil || len(list) != 1 {
		t.Fatalf("查询失败: %v", err)
	}
	// 给这条记录写上描述（模拟「曾注册成功」）。
	if err := db.Emojis().UpdateDescription(ctx, list[0].ID, "开心,大笑"); err != nil {
		t.Fatalf("写描述失败: %v", err)
	}
	// 删掉文件。
	if err := os.Remove(list[0].FilePath); err != nil {
		t.Fatalf("删文件失败: %v", err)
	}

	res, err := m.Maintain(ctx)
	if err != nil {
		t.Fatalf("维护失败: %v", err)
	}
	if res.FilesMissing != 1 {
		t.Errorf("缺失文件数 = %d，期望 1", res.FilesMissing)
	}
	if res.RecordsRemoved != 1 {
		t.Errorf("清理记录数 = %d，期望 1", res.RecordsRemoved)
	}
	if n, _ := db.Emojis().Count(ctx); n != 0 {
		t.Errorf("库里有 %d 条，期望 0", n)
	}
}

// TestMaintainKeepsUndescribedRecordsWithMissingFiles 守「没有描述 = 未注册」
// 的记录不会被立刻删（参考把未注册的保留为描述缓存）。
func TestMaintainKeepsUndescribedRecordsWithMissingFiles(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	if _, err := m.Collect(ctx, makePNG(t), "image/png", "s", "u"); err != nil {
		t.Fatalf("收藏失败: %v", err)
	}
	list, _ := db.Emojis().Random(ctx, 1)
	if len(list) != 1 {
		t.Fatal("应有一条记录")
	}
	if err := os.Remove(list[0].FilePath); err != nil {
		t.Fatalf("删文件失败: %v", err)
	}

	res, err := m.Maintain(ctx)
	if err != nil {
		t.Fatalf("维护失败: %v", err)
	}
	if res.FilesMissing != 1 {
		t.Errorf("缺失文件数 = %d，期望 1", res.FilesMissing)
	}
	if res.RecordsRemoved != 0 {
		t.Errorf("清理记录数 = %d，期望 0（无描述视为未注册，保留）", res.RecordsRemoved)
	}
}

// TestMaintainSkipsTmpFiles 守「跳过 .tmp」（参考 :1160-1162）。
func TestMaintainSkipsTmpFiles(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	tmpPath := filepath.Join(m.cfg.Get().Emoji.Dir, "writing.PNG.tmp")
	if err := os.MkdirAll(filepath.Dir(tmpPath), 0o755); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}
	if err := os.WriteFile(tmpPath, makePNG(t), 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}

	res, err := m.Maintain(ctx)
	if err != nil {
		t.Fatalf("维护失败: %v", err)
	}
	if res.Registered != 0 {
		t.Errorf("注册数 = %d，期望 0（.tmp 要跳过）", res.Registered)
	}
	if n, _ := db.Emojis().Count(ctx); n != 0 {
		t.Errorf("库里有 %d 条，期望 0", n)
	}
}

// TestMaintainSkipsWhenDisabled 守总开关关闭时不做任何事。
func TestMaintainSkipsWhenDisabled(t *testing.T) {
	m, db, _ := newTestManager(t, func(cfg *config.Config) { cfg.Emoji.Enabled = false })
	ctx := context.Background()

	path := filepath.Join(m.cfg.Get().Emoji.Dir, "x.png")
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	_ = os.WriteFile(path, makePNG(t), 0o644)

	res, err := m.Maintain(ctx)
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if res.Registered != 0 {
		t.Errorf("功能关闭时不该注册，实际 %d", res.Registered)
	}
	if n, _ := db.Emojis().Count(ctx); n != 0 {
		t.Errorf("库里有 %d 条，期望 0", n)
	}
}

// ============ 缓存清理（§3.17 第 2 件） ============

// TestCleanupCacheRemovesExpiredOrphans 守孤立文件按 mtime 过期清掉。
func TestCleanupCacheRemovesExpiredOrphans(t *testing.T) {
	m, _, _ := newTestManager(t, nil)
	ctx := context.Background()

	orphan := filepath.Join(m.cfg.Get().Emoji.Dir, "ab", "orphan.png")
	if err := os.MkdirAll(filepath.Dir(orphan), 0o755); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}
	if err := os.WriteFile(orphan, makePNG(t), 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}

	// 可控时钟：把 mtime 设成 40 天前（默认保留 30 天）。
	old := time.Now().AddDate(0, 0, -40)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatalf("改 mtime 失败: %v", err)
	}

	res, err := m.CleanupCache(ctx, CleanupOptions{})
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if res.RemovedOrphanFiles != 1 {
		t.Errorf("清理孤立文件数 = %d，期望 1", res.RemovedOrphanFiles)
	}
	if _, serr := os.Stat(orphan); !os.IsNotExist(serr) {
		t.Error("过期的孤立文件应被删除")
	}
}

// TestCleanupCacheKeepsRecentOrphans 守「未过期的文件不删」。
//
// 这条很重要：维护任务可能与收藏并发，刚写进来的文件正被写入，
// 删了就是「收藏成功但文件没了」。
func TestCleanupCacheKeepsRecentOrphans(t *testing.T) {
	m, _, _ := newTestManager(t, nil)
	ctx := context.Background()

	fresh := filepath.Join(m.cfg.Get().Emoji.Dir, "cd", "fresh.png")
	if err := os.MkdirAll(filepath.Dir(fresh), 0o755); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}
	if err := os.WriteFile(fresh, makePNG(t), 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}

	res, err := m.CleanupCache(ctx, CleanupOptions{})
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if res.RemovedOrphanFiles != 0 {
		t.Errorf("清理孤立文件数 = %d，期望 0（还没过期）", res.RemovedOrphanFiles)
	}
	if _, serr := os.Stat(fresh); serr != nil {
		t.Error("未过期的文件不该被删")
	}
}

// TestCleanupCacheNeverRemovesRegisteredFiles 守「绝不碰已入库的」。
//
// 这是参考的硬约束（emoji_cache_cleanup.py:145-147,213-215）：
// 无论文件多老，只要在库里就必须跳过。
func TestCleanupCacheNeverRemovesRegisteredFiles(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	data := makePNG(t)
	if _, err := m.Collect(ctx, data, "image/png", "s", "u"); err != nil {
		t.Fatalf("收藏失败: %v", err)
	}
	list, err := db.Emojis().Random(ctx, 1)
	if err != nil || len(list) != 1 {
		t.Fatalf("查询失败: %v", err)
	}

	// 把已入库的文件 mtime 也弄成 40 天前 —— 它仍然不能被删。
	old := time.Now().AddDate(0, 0, -40)
	if err := os.Chtimes(list[0].FilePath, old, old); err != nil {
		t.Fatalf("改 mtime 失败: %v", err)
	}

	res, err := m.CleanupCache(ctx, CleanupOptions{})
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if res.RemovedOrphanFiles != 0 {
		t.Errorf("清理孤立文件数 = %d，期望 0（已入库的文件必须保护）", res.RemovedOrphanFiles)
	}
	if _, serr := os.Stat(list[0].FilePath); serr != nil {
		t.Errorf("已入库的文件被删了: %v", serr)
	}
	if n, _ := db.Emojis().Count(ctx); n != 1 {
		t.Errorf("库里有 %d 条，期望 1", n)
	}
}

// TestCleanupCacheRemovesExpiredMissingFileRecords 守第三段：
// 无文件且记录过期的删掉。
func TestCleanupCacheRemovesExpiredMissingFileRecords(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	if _, err := m.Collect(ctx, makePNG(t), "image/png", "s", "u"); err != nil {
		t.Fatalf("收藏失败: %v", err)
	}
	list, _ := db.Emojis().Random(ctx, 1)
	if len(list) != 1 {
		t.Fatal("应有一条记录")
	}
	// 删文件，并把记录的 created_at 改到 40 天前。
	if err := os.Remove(list[0].FilePath); err != nil {
		t.Fatalf("删文件失败: %v", err)
	}
	if _, err := db.SQL().ExecContext(ctx,
		`UPDATE emojis SET created_at = ? WHERE id = ?`,
		time.Now().AddDate(0, 0, -40).Unix(), list[0].ID); err != nil {
		t.Fatalf("改 created_at 失败: %v", err)
	}

	res, err := m.CleanupCache(ctx, CleanupOptions{})
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if res.RemovedRecords != 1 {
		t.Errorf("清理记录数 = %d，期望 1", res.RemovedRecords)
	}
	if n, _ := db.Emojis().Count(ctx); n != 0 {
		t.Errorf("库里有 %d 条，期望 0", n)
	}
}

// TestCleanupCacheKeepsFreshMissingFileRecords 守「未过期的无文件记录不删」。
func TestCleanupCacheKeepsFreshMissingFileRecords(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	if _, err := m.Collect(ctx, makePNG(t), "image/png", "s", "u"); err != nil {
		t.Fatalf("收藏失败: %v", err)
	}
	list, _ := db.Emojis().Random(ctx, 1)
	if len(list) != 1 {
		t.Fatal("应有一条记录")
	}
	if err := os.Remove(list[0].FilePath); err != nil {
		t.Fatalf("删文件失败: %v", err)
	}

	res, err := m.CleanupCache(ctx, CleanupOptions{})
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if res.RemovedRecords != 0 {
		t.Errorf("清理记录数 = %d，期望 0（还没过期）", res.RemovedRecords)
	}
}

// TestCleanupCacheRespectsCustomRetention 守保留天数可配置（参考的
// emoji_file_retention_days 可改，从 1 到任意天）。
func TestCleanupCacheRespectsCustomRetention(t *testing.T) {
	m, _, _ := newTestManager(t, nil)
	ctx := context.Background()

	orphan := filepath.Join(m.cfg.Get().Emoji.Dir, "ef", "old.png")
	_ = os.MkdirAll(filepath.Dir(orphan), 0o755)
	_ = os.WriteFile(orphan, makePNG(t), 0o644)
	old := time.Now().AddDate(0, 0, -3)
	_ = os.Chtimes(orphan, old, old)

	// 保留 5 天 → 3 天前的文件还在。
	res, err := m.CleanupCache(ctx, CleanupOptions{FileRetentionDays: 5})
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if res.RemovedOrphanFiles != 0 {
		t.Errorf("清理数 = %d，期望 0（3 天 < 5 天保留期）", res.RemovedOrphanFiles)
	}

	// 保留 1 天 → 该删。
	res, err = m.CleanupCache(ctx, CleanupOptions{FileRetentionDays: 1})
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if res.RemovedOrphanFiles != 1 {
		t.Errorf("清理数 = %d，期望 1（3 天 > 1 天保留期）", res.RemovedOrphanFiles)
	}
}

// TestCleanupCacheDefaults 守默认值与参考一致（30 / 30 天、6 小时周期、批 1000）。
func TestCleanupCacheDefaults(t *testing.T) {
	cases := map[string]struct{ got, want int }{
		"文件保留天数": {EmojiFileRetentionDays, 30},
		"记录保留天数": {EmojiNoFileRecordRetentionDays, 30},
		"清理周期小时": {EmojiCacheCleanupIntervalHours, 6},
		"维护间隔分钟": {EmojiMaintenanceIntervalMinutes, 10},
		"清理批量":   {emojiCleanupBatchSize, 1000},
		"向量回填批量": {emojiBackfillBatchSize, 4},
	}
	for name, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %d，期望 %d（照抄参考 official_configs.py）", name, c.got, c.want)
		}
	}
}

// ============ 用户上传（§3.17 第 3 件） ============

// TestRegisterUploadSavesFileAndRecord 守上传主路径。
func TestRegisterUploadSavesFileAndRecord(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	data := makePNG(t)
	hash, err := m.RegisterUpload(ctx, data, "开心，大笑", "")
	if err != nil {
		t.Fatalf("上传失败: %v", err)
	}
	if hash != hashOf(data) {
		t.Errorf("返回 hash = %q，期望 %q", hash, hashOf(data))
	}

	got, err := db.Emojis().GetByHash(ctx, hash)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if got == nil {
		t.Fatal("上传后库里没有记录")
	}
	// description 优先用传入的 desc，原样保留（参考 _normalize_emoji_description）。
	if got.Description != "开心，大笑" {
		t.Errorf("描述 = %q，期望原样保留传入的 desc", got.Description)
	}
	if _, serr := os.Stat(got.FilePath); serr != nil {
		t.Errorf("文件没落盘: %v", serr)
	}
}

// TestRegisterUploadNormalizesEmotion 守「描述为空时用 emotion 切分后 join」。
//
// 逐字对应参考 routes.py:74-92：emotion 按 `[,，、;；\s]+` 切分再 ",".join。
func TestRegisterUploadNormalizesEmotion(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	hash, err := m.RegisterUpload(ctx, makePNG(t), "", "开心 大笑、嘲讽")
	if err != nil {
		t.Fatalf("上传失败: %v", err)
	}
	got, err := db.Emojis().GetByHash(ctx, hash)
	if err != nil || got == nil {
		t.Fatalf("查询失败: %v", err)
	}
	if got.Description != "开心,大笑,嘲讽" {
		t.Errorf("描述 = %q，期望 %q", got.Description, "开心,大笑,嘲讽")
	}
}

// TestRegisterUploadRejectsNonImage 守 MIME/解码校验（参考的 img.verify()）。
func TestRegisterUploadRejectsNonImage(t *testing.T) {
	m, _, _ := newTestManager(t, nil)
	ctx := context.Background()

	cases := map[string][]byte{
		"纯文本":     []byte("这不是图片"),
		"截断的 PNG": []byte("\x89PNG\r\n\x1a\n" + "broken"),
		"空内容":     {},
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := m.RegisterUpload(ctx, data, "描述", ""); err == nil {
				t.Error("期望报错，实际成功了")
			}
		})
	}
}

// TestRegisterUploadRejectsWebP 守「webp 明确拒收」这条偏离。
//
// 参考的白名单里有 image/webp（PIL 能解）；Go 标准库解不了
// （AGENTS 第 52 条实测）。收一个解不开的格式，结果是「上传成功但
// 永远打不了标签」，比明确拒绝更糟。
func TestRegisterUploadRejectsWebP(t *testing.T) {
	m, _, _ := newTestManager(t, nil)
	ctx := context.Background()

	// 一个合法的 WebP 头（RIFF....WEBP）。
	webp := []byte("RIFF\x00\x00\x00\x00WEBPVP8 ")
	if _, err := m.RegisterUpload(ctx, webp, "", "开心"); err == nil {
		t.Error("webp 应被拒收，实际成功")
	}
}

// TestRegisterUploadDedupesByHash 守 hash 去重（参考 routes.py:858-877）。
func TestRegisterUploadDedupesByHash(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	data := makePNG(t)
	h1, err := m.RegisterUpload(ctx, data, "第一次", "")
	if err != nil {
		t.Fatalf("首次上传失败: %v", err)
	}
	h2, err := m.RegisterUpload(ctx, data, "第二次", "")
	if err != nil {
		t.Fatalf("二次上传失败: %v", err)
	}
	if h1 != h2 {
		t.Errorf("同内容两次上传得到不同 hash: %q vs %q", h1, h2)
	}
	if n, _ := db.Emojis().Count(ctx); n != 1 {
		t.Errorf("库里有 %d 条，期望 1", n)
	}

	// 二次上传带描述时应该更新描述（参考也是这个行为）。
	got, _ := db.Emojis().GetByHash(ctx, h1)
	if got == nil || got.Description != "第二次" {
		t.Errorf("描述没被更新: %v", got)
	}
}

// TestRegisterUploadRespectsMaxSize 守大小上限。
func TestRegisterUploadRespectsMaxSize(t *testing.T) {
	m, _, _ := newTestManager(t, func(cfg *config.Config) {
		cfg.Emoji.MaxSizeKB = 1
	})
	ctx := context.Background()

	// 一张真 PNG 但超过 1KB。用大尺寸保证体积。
	big := makePNGSize(t, 200, 200)
	if len(big) <= 1024 {
		t.Skipf("生成的图只有 %d 字节，无法测试上限", len(big))
	}
	if _, err := m.RegisterUpload(ctx, big, "", ""); err == nil {
		t.Error("超过大小上限应报错")
	}
}

// TestRegisterUploadTriggersVLMWhenNoDescription 守「没填描述时补打标签」。
func TestRegisterUploadTriggersVLMWhenNoDescription(t *testing.T) {
	srv, calls := newVLMServer(t, "开心，大笑")

	m, db, _ := newTestManager(t, func(cfg *config.Config) {
		cfg.LLM.Tasks.VLM.Models = []string{"mock-vlm"}
		cfg.LLM.Models = append(cfg.LLM.Models, config.ModelConfig{
			Name:            "mock-vlm",
			ModelIdentifier: "mock-vlm",
			Provider:        "mock",
			Visual:          true,
		})
	})
	clone, _ := m.cfg.Get().Clone()
	m.llm = buildClient(clone, srv.URL)

	ctx := context.Background()
	hash, err := m.RegisterUpload(ctx, makePNG(t), "", "")
	if err != nil {
		t.Fatalf("上传失败: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, _ := db.Emojis().GetByHash(ctx, hash)
		if got != nil && got.Description != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	got, _ := db.Emojis().GetByHash(ctx, hash)
	if got == nil || got.Description == "" {
		t.Fatal("没填描述时应自动打标签")
	}
	if calls() == 0 {
		t.Error("VLM 没有被调用")
	}
	m.Close()
}

// TestRegisterUploadSkipsVLMWhenDescriptionGiven 守「填了描述就不花钱」。
func TestRegisterUploadSkipsVLMWhenDescriptionGiven(t *testing.T) {
	srv, calls := newVLMServer(t, "开心")

	m, _, _ := newTestManager(t, func(cfg *config.Config) {
		cfg.LLM.Tasks.VLM.Models = []string{"mock-vlm"}
		cfg.LLM.Models = append(cfg.LLM.Models, config.ModelConfig{
			Name:            "mock-vlm",
			ModelIdentifier: "mock-vlm",
			Provider:        "mock",
			Visual:          true,
		})
	})
	clone, _ := m.cfg.Get().Clone()
	m.llm = buildClient(clone, srv.URL)

	ctx := context.Background()
	if _, err := m.RegisterUpload(ctx, makePNG(t), "用户填的描述", ""); err != nil {
		t.Fatalf("上传失败: %v", err)
	}
	m.Close()
	if calls() != 0 {
		t.Errorf("填了描述不该调 VLM，实际调用 %d 次", calls())
	}
}

// TestRegisterUploadRejectsWhenDisabled 守总开关。
func TestRegisterUploadRejectsWhenDisabled(t *testing.T) {
	m, _, _ := newTestManager(t, func(cfg *config.Config) { cfg.Emoji.Enabled = false })
	if _, err := m.RegisterUpload(context.Background(), makePNG(t), "", ""); err == nil {
		t.Error("功能关闭时应报错")
	}
}

// ============ 路径越界（AGENTS 第 40 条） ============

// TestWithinDir 守路径越界判断。
//
// 任何按路径读/删文件的地方都必须过这一关。字符串前缀比对是错的：
// `/a/bc` 不是 `/a/b` 的子路径。
func TestWithinDir(t *testing.T) {
	root := filepath.Join("/", "data", "emoji")
	cases := []struct {
		name  string
		abs   string
		under bool
	}{
		{"直接子文件", filepath.Join(root, "aa", "x.png"), true},
		{"深层文件", filepath.Join(root, "a", "b", "c", "x.png"), true},
		{"目录本身", root, false},
		{"兄弟目录（前缀相同）", root + "bc" + string(filepath.Separator) + "x.png", false},
		{"上级目录", filepath.Join("/", "data", "x.png"), false},
		{"相对路径穿越", filepath.Join(root, "..", "..", "etc", "passwd"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := withinDir(root, tc.abs); got != tc.under {
				t.Errorf("withinDir(%q, %q) = %v，期望 %v", root, tc.abs, got, tc.under)
			}
		})
	}
}

// ============ 测试辅助 ============

// makePNG 生成一张最小的合法 PNG。
func makePNG(t *testing.T) []byte { return makePNGSize(t, 2, 2) }

// makePNGWithSeed 生成内容不同的 PNG（用于「多张不同图」的场景）。
func makePNGWithSeed(t *testing.T, seed uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for x := 0; x < 2; x++ {
		for y := 0; y < 2; y++ {
			img.Set(x, y, color.RGBA{R: seed, G: seed * 2, B: seed * 3, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("编码 PNG 失败: %v", err)
	}
	return buf.Bytes()
}

// makePNGSize 生成指定尺寸的 PNG。
func makePNGSize(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		for y := 0; y < h; y++ {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("编码 PNG 失败: %v", err)
	}
	return buf.Bytes()
}

// hashOf 按内容的 sha256 算哈希。
//
// 直接用 domain.HashHex —— 生产代码与测试共用同一个实现。
// 独立实现 sha256 再比对在这里没有额外价值：真正要断言的是
// 「返回的 hash 能查到刚才写进去的那条记录」，不是哈希算法本身。
func hashOf(data []byte) string { return domain.HashHex(data) }

// makeGIF 生成一张最小的合法 GIF（用于 GIF 相关路径）。
func makeGIF(t *testing.T) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, 2, 2), []color.Color{color.Black, color.White})
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatalf("编码 GIF 失败: %v", err)
	}
	return buf.Bytes()
}

// jsonBody 是假服务的请求体结构（只取我们关心的字段）。
type jsonBody struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	} `json:"messages"`
}

// newCapturingVLMServer 起一个会记录请求体的假 VLM 服务。
func newCapturingVLMServer(t *testing.T, reply string) (*httptest.Server, func() []string) {
	t.Helper()

	var (
		mu      sync.Mutex
		prompts []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body jsonBody
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		for _, m := range body.Messages {
			if s, ok := m.Content.(string); ok {
				prompts = append(prompts, s)
			}
		}
		mu.Unlock()

		resp := map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": reply}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 5, "total_tokens": 10},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)

	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), prompts...)
	}
}

// ============ 同一内容多个文件名（活锁回归） ============

// TestMaintainDoesNotLivelockOnDuplicateContentFiles 是本文件最重要的一条防退化测试。
//
// 场景：同一张图在 emoji.dir 里存了两个不同文件名（`a.png` 与 `b.png`）。
// 第一轮注册 `a.png`（原地注册，路径 = a.png）。
// 第二轮扫描时 `b.png` 的路径不在库里、但它的**内容哈希**在库里 ——
// 如果实现只是「算哈希 → 已在库里 → continue」，那么：
//   - 每一轮都会重新扫到 b.png、算一次哈希、跳过；
//   - 排在 b.png 之后的新文件永远轮不到（活锁）。
//
// 修法：遇到这种文件把它记进 kv（markSeenPath），下一轮直接跳过。
func TestMaintainDoesNotLivelockOnDuplicateContentFiles(t *testing.T) {
	m, db, _ := newTestManager(t, nil)
	ctx := context.Background()

	// 同一份内容写两个文件名。
	data := makePNG(t)
	for _, name := range []string{"a.png", "b.png"} {
		path := filepath.Join(m.cfg.Get().Emoji.Dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("建目录失败: %v", err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatalf("写文件失败: %v", err)
		}
	}

	// 第一轮：注册 a.png（按路径排序，a 在前）。
	res, err := m.Maintain(ctx)
	if err != nil {
		t.Fatalf("第一轮维护失败: %v", err)
	}
	if res.Registered != 1 {
		t.Fatalf("第一轮注册数 = %d，期望 1", res.Registered)
	}

	// 第二轮：b.png 内容已在库里 ⇒ 不注册，但必须被记住，不能卡死扫描。
	res, err = m.Maintain(ctx)
	if err != nil {
		t.Fatalf("第二轮维护失败: %v", err)
	}
	if res.Registered != 0 {
		t.Errorf("第二轮注册数 = %d，期望 0（同内容已在库）", res.Registered)
	}
	if n, _ := db.Emojis().Count(ctx); n != 1 {
		t.Errorf("库里有 %d 条，期望 1", n)
	}

	// 关键：放一张**新内容**的文件，下一轮必须能注册到它
	// —— 如果 b.png 还在候选里挡路，这里会一直是 0。
	fresh := makePNGWithSeed(t, 200)
	freshPath := filepath.Join(m.cfg.Get().Emoji.Dir, "c.png")
	if err := os.WriteFile(freshPath, fresh, 0o644); err != nil {
		t.Fatalf("写新文件失败: %v", err)
	}

	res, err = m.Maintain(ctx)
	if err != nil {
		t.Fatalf("第三轮维护失败: %v", err)
	}
	if res.Registered != 1 {
		t.Errorf("第三轮注册数 = %d，期望 1（新文件被 b.png 挡住了 = 活锁）", res.Registered)
	}
	if n, _ := db.Emojis().Count(ctx); n != 2 {
		t.Errorf("库里有 %d 条，期望 2", n)
	}
}

// TestMarkSeenPathIdempotent 守 markSeenPath 重复调用不重复记。
func TestMarkSeenPathIdempotent(t *testing.T) {
	m, _, _ := newTestManager(t, nil)
	ctx := context.Background()

	data := makePNG(t)
	path := filepath.Join(m.cfg.Get().Emoji.Dir, "x.png")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}

	for i := 0; i < 3; i++ {
		m.markSeenPath(ctx, path, data)
	}
	got := m.loadSeenPaths(ctx, maintenanceSeenKeyPrefix+domain.HashHex(data))
	if len(got) != 1 {
		t.Errorf("已知路径条数 = %d，期望 1（重复调用不该重复记）；实际 %v", len(got), got)
	}
	if got[0] != path {
		t.Errorf("记录的路径 = %q，期望 %q", got[0], path)
	}
}
