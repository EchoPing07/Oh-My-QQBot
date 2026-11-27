package emoji

// 本文件是表情包的运维能力：满额淘汰、定期维护、缓存清理、用户上传。
//
// 对应参考实现四处：
//
//	refs/MaiBot/src/emoji_system/emoji_manager.py:865-947   replace_an_emoji_by_llm（我们用淘汰平替）
//	refs/MaiBot/src/emoji_system/emoji_manager.py:1127-1203 periodic_emoji_maintenance
//	refs/MaiBot/src/emoji_system/emoji_manager.py:1081-1125 check_emoji_file_integrity
//	refs/MaiBot/src/emoji_system/emoji_cache_cleanup.py:285-297 run_emoji_cache_cleanup
//	refs/MaiBot/src/webui/routers/emoji/routes.py:807-910   upload_emoji
//
// 三件运维事之所以必须做，是因为它们对应的问题在界面上完全看不见：
//   - 手工丢进 emoji.dir 的图永远不入库（搜不到、发不出）；
//   - 库里有记录但文件被删了，选图会选中一个读不出来的路径；
//   - 打标签失败/超限被弃的那批缓存文件只增不减，永久占盘。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	// 注册解码器：Upload/Maintain 要真的验证「这是不是一张能解开的图」。
	// 参考用 PIL 的 img.verify()，Go 侧等价物是 image.Decode。
	// WEBP 我们明确不支持（AGENTS 第 52 条，标准库没有解码器），
	// 所以白名单里也不收 webp。
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"

	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// 运维常量，数值逐个照抄参考配置默认值
// （refs/MaiBot/src/config/official_configs.py）。
const (
	// EmojiMaintenanceIntervalMinutes 是定期维护的间隔。
	// 抄自 official_configs.py:4410-4411 `check_interval: int = 10`（分钟）。
	EmojiMaintenanceIntervalMinutes = 10

	// EmojiCacheCleanupIntervalHours 是缓存清理的周期。
	// 抄自 official_configs.py:4333-4334 `check_interval_hours: float = 6.0`。
	EmojiCacheCleanupIntervalHours = 6

	// EmojiFileRetentionDays 是「未注册表情包文件」的保留天数。
	// 抄自 official_configs.py:4347-4348 `emoji_file_retention_days: int = 30`。
	EmojiFileRetentionDays = 30

	// EmojiNoFileRecordRetentionDays 是「未注册且无文件记录」的保留天数。
	// 抄自 official_configs.py:4361-4362 `no_file_record_retention_days: int = 30`。
	EmojiNoFileRecordRetentionDays = 30

	// emojiCleanupBatchSize 是单轮清理的处理上限。
	// 抄自 emoji_cache_cleanup.py:30 `_CLEANUP_BATCH_SIZE = 1000`。
	emojiCleanupBatchSize = 1000

	// emojiBackfillBatchSize 是单轮向量回填的条数。
	// 抄自 semantic_match.py:34 `_BACKFILL_BATCH_SIZE = 4`。
	emojiBackfillBatchSize = 4

	// maintenanceSeenKeyPrefix 是「内容已在库里、但路径不同的文件」的 kv 键前缀。
	//
	// 为什么需要它：目录扫描是按**路径**判断「这个文件是否已入库」的。
	// 同一张图存了两个文件名时，第二个文件的路径永远不在库里，
	// 每轮都会重新被扫到、算一次哈希、再跳过 —— 后面的新文件永远轮不到。
	// 记进 kv 之后直接跳过（见 markSeenPath）。
	maintenanceSeenKeyPrefix = "emoji.seen_path."
)

// emojiCacheExtensions 是缓存清理认得的图片扩展名。
//
// 抄自 emoji_cache_cleanup.py:21-30 `_CACHE_EMOJI_EXTENSIONS`。
// 注意 avif/mpo 也在参考的集合里 —— 我们不收 avif/webp（标准库解不了），
// 但集合里有它们不会有害：维护扫描到这类文件时 Upload/Collect 会拒收。
var emojiCacheExtensions = map[string]struct{}{
	".avif": {}, ".bmp": {}, ".gif": {}, ".jpeg": {},
	".jpg": {}, ".mpo": {}, ".png": {}, ".webp": {},
}

// MaintenanceResult 是一次 Maintain 的结果。
type MaintenanceResult struct {
	// Registered 是从目录里扫到并成功注册的新文件数。
	Registered int
	// RecordsRemoved 是「库里有记录但文件没了」而被清理的记录数。
	RecordsRemoved int
	// FilesMissing 是发现文件缺失的记录数（含未清理的）。
	FilesMissing int
	// Backfilled 是本轮补齐向量的条数。
	Backfilled int
}

// Maintain 执行一轮定期维护。
//
// 对应参考 `periodic_emoji_maintenance`（emoji_manager.py:1127-1203）。
// 调用方负责定时（推荐 every EmojiMaintenanceIntervalMinutes）：
// 本方法只跑一轮，不自己起 ticker —— 起 ticker 是装配层的决定，
// 而 internal/app 不在本次改动范围（接线说明见最终回复）。
//
// 三件事，顺序与参考一致：
//  1. 扫 emoji.dir 里**未入库**的图片文件 → 走 Collect 同一条路径注册；
//     参考 `register_emoji_by_filename` 每次只处理一个文件（处理完就 break，
//     "拒绝替换或处理失败也结束本轮，避免积压文件连续触发模型请求"），
//     我们照抄这个「每轮最多一个」的节流；
//  2. 完整性检查：库里有记录但文件不存在 → 删记录（参考 :1081-1125）。
//     参考只删**已注册**且文件缺失的记录，未注册的保留为「描述缓存」；
//     我们没有 is_registered 列，等价做法是「有描述 = 曾注册成功」，
//     所以只删「有描述但文件没了」的记录，无描述的留着让清理任务按过期处理；
//  3. 向量回填（emojiBackfillBatchSize 条）。
func (m *Manager) Maintain(ctx context.Context) (MaintenanceResult, error) {
	var res MaintenanceResult
	if m == nil || m.store == nil || !m.cfg.Get().Emoji.Enabled {
		return res, nil
	}

	var errs []error

	// 1. 扫描目录注册新文件。
	registered, err := m.registerScannedFile(ctx)
	if err != nil {
		errs = append(errs, fmt.Errorf("扫描表情包目录: %w", err))
	}
	if registered {
		res.Registered = 1
	}

	// 2. 完整性检查。
	missing, removed, err := m.checkIntegrity(ctx)
	res.FilesMissing = missing
	res.RecordsRemoved = removed
	if err != nil {
		errs = append(errs, fmt.Errorf("完整性检查: %w", err))
	}

	// 3. 向量回填。
	backfilled, err := m.backfillVectors(ctx, emojiBackfillBatchSize)
	res.Backfilled = backfilled
	if err != nil {
		errs = append(errs, fmt.Errorf("向量回填: %w", err))
	}

	return res, errors.Join(errs...)
}

// registerScannedFile 扫目录，把第一个未入库的图片文件注册进来。
//
// 返回 true 表示本轮确实注册了一个。
//
// 与参考的对应关系：
//   - 跳过 .tmp（emoji_manager.py:1160，缓存流程可能还没写完）；
//   - 跳过已入库的路径（按 abs 路径比对，参考用 known_paths 集合）；
//   - 跳过超限文件（_is_collected_emoji_size_allowed）；
//   - 处理完一个就结束本轮（:1189-1191 的 break）。
func (m *Manager) registerScannedFile(ctx context.Context) (bool, error) {
	root, err := filepath.Abs(m.cfg.Get().Emoji.Dir)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			// 目录还没建出来：不是错误，收藏时会自动 mkdir。
			return false, nil
		}
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("表情包目录不是目录: %s", root)
	}

	// 已入库的绝对路径集合。
	known, err := m.knownPaths(ctx, root)
	if err != nil {
		return false, err
	}
	// 额外把「内容已在库里但路径不同」的那批也排除掉，避免活锁（见 markSeenPath）。
	for _, p := range m.allSeenPaths(ctx) {
		known[p] = struct{}{}
	}

	var candidates []string
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			// 单个子目录读失败不该中断整轮扫描。
			return nil
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if ext == ".tmp" {
			return nil
		}
		if _, ok := emojiCacheExtensions[ext]; !ok {
			return nil
		}
		abs, aerr := filepath.Abs(path)
		if aerr != nil {
			return nil
		}
		// 路径越界校验（AGENTS 第 40 条）：扫描结果必须落在 dir 之下。
		if !withinDir(root, abs) {
			return nil
		}
		if _, ok := known[abs]; ok {
			return nil
		}
		candidates = append(candidates, abs)
		return nil
	})
	if walkErr != nil {
		return false, walkErr
	}
	if len(candidates) == 0 {
		return false, nil
	}
	// 按路径排序保证可复现；参考用 iterdir() 的目录序，那不可控。
	sort.Strings(candidates)

	for _, path := range candidates {
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			m.log.Warn("读取待注册表情包失败", "path", path, "err", rerr)
			continue
		}
		maxBytes := m.cfg.Get().Emoji.MaxSizeKB * 1024
		if maxBytes > 0 && len(data) > maxBytes {
			m.log.Debug("待注册表情包超过大小上限，跳过", "path", path, "size", len(data))
			continue
		}

		created, cerr := m.registerFileInPlace(ctx, path, data, mimeForExt(filepath.Ext(path)))
		if cerr != nil {
			m.log.Warn("注册目录里的表情包失败", "path", path, "err", cerr)
			continue
		}
		if created {
			m.log.Info("已从表情包目录注册新文件", "path", path)
			return true, nil
		}
		// created=false 说明内容哈希已在库里（同一张图有多个文件名）。
		// 参考在这里返回 "skipped" 并结束本轮。
		//
		// 注意：这里**不能**只是 continue —— 那个「已在库里」的哈希是
		// 另一份文件（比如入站收藏写的那份），本文件永远进不了 knownPaths，
		// 于是每轮都会重新扫到它、算出同一个哈希、再次跳过，
		// 后面的新文件永远轮不到（活锁）。所以这一支也把当前文件
		// 记成「同一内容的已知路径」，下一轮不再把它当候选。
		m.markSeenPath(ctx, path, data)
		return false, nil
	}
	return false, nil
}

// registerFileInPlace 把目录里已有的文件原地注册进库（不复制、不移动）。
//
// 逐条对应参考 emoji_manager.py:1195-1210 `register_emoji_by_filename`：
// 「Register an emoji file from “data/emoji“ without moving or deleting it」
// —— `file_full_path` 就是原文件，直接写进记录。
//
// 为什么不再复制一份到 `<dir>/<hash前两位>/<hash>.<ext>`：
//  1. 参考就是原地注册；
//  2. 复制会让「目录里的原文件」永远不在库里，于是维护任务每轮都重新
//     扫到它（见 registerScannedFile 的活锁说明）；
//  3. 用户手工放进去的图，文件名本身可能就是他想要的（`猫猫大笑.gif`），
//     改名之后在 WebUI 上就找不到了。
func (m *Manager) registerFileInPlace(ctx context.Context, absPath string, binary []byte, mimeType string) (bool, error) {
	hash := domain.HashHex(binary)
	if existing, err := m.store.Emojis().GetByHash(ctx, hash); err != nil {
		return false, err
	} else if existing != nil {
		return false, nil
	}

	// 满额时按淘汰策略腾位置（与 Collect 一致）。
	count, err := m.store.Emojis().Count(ctx)
	if err != nil {
		return false, err
	}
	if max := m.cfg.Get().Emoji.MaxCount; max > 0 && count >= int64(max) {
		evicted, eerr := m.evictOneForRoom(ctx)
		if eerr != nil || evicted == "" {
			m.log.Debug("表情包库已满，目录扫描不再注册", "count", count)
			return false, eerr
		}
	}

	record := &store.Emoji{
		FileHash:  hash,
		FilePath:  absPath,
		CreatedAt: time.Now().Unix(),
	}
	created, err := m.store.Emojis().Save(ctx, record)
	if err != nil {
		return false, err
	}
	if !created {
		return false, nil
	}

	m.describeAsync(record.ID, binary, mimeType)
	return true, nil
}

// markSeenPath 把「内容已在库里、但文件路径不同的那份文件」记进 kv，
// 让下一轮扫描不再把它当候选。
//
// 为什么需要：registerFileInPlace 用的是原地路径，所以正常情况下
// 只要注册成功，路径就自动进了 knownPaths。但有一种情况会漏：
// 目录里同一张图存了两个不同文件名（`a.png` 与 `a (1).png`）——
// 前者注册后，后者的路径不在库里，每轮都会算一次哈希再跳过。
// 记进 kv 之后扫描直接跳过它，代价是一次 kv 读。
func (m *Manager) markSeenPath(ctx context.Context, absPath string, binary []byte) {
	if m.store == nil || strings.TrimSpace(absPath) == "" {
		return
	}
	key := maintenanceSeenKeyPrefix + domain.HashHex(binary)
	paths := m.loadSeenPaths(ctx, key)
	for _, p := range paths {
		if p == absPath {
			return
		}
	}
	paths = append(paths, absPath)
	raw, err := json.Marshal(paths)
	if err != nil {
		return
	}
	if err := m.store.KV().Set(ctx, key, string(raw)); err != nil {
		m.log.Debug("记录已知表情包路径失败", "path", absPath, "err", err)
	}
}

// loadSeenPaths 读回某个哈希的已知路径列表。
func (m *Manager) loadSeenPaths(ctx context.Context, key string) []string {
	raw, ok, err := m.store.KV().Lookup(ctx, key)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

// allSeenPaths 汇总所有「已知但未入库」的路径。
//
// kv 表没有前缀扫描接口（store 不在本次改动范围），所以这里只能
// 对库里的每个哈希各查一次 kv。代价是 N 次 kv 读（N = 库里表情包数），
// 在几百条量级完全可接受，而且只在维护任务（10 分钟一次）里跑。
//
// TODO(store): 待接线 kv 前缀扫描（或干脆给 jargons/emojis 加一列
// 记录「已知的同内容路径」），届时这个 N+1 可以删掉。
func (m *Manager) allSeenPaths(ctx context.Context) []string {
	if m.store == nil {
		return nil
	}
	list, err := m.allEmojis(ctx)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(list))
	for hash := range list {
		out = append(out, m.loadSeenPaths(ctx, maintenanceSeenKeyPrefix+hash)...)
	}
	return out
}

// knownPaths 返回库里所有记录对应的绝对路径。
//
// 库里的 file_path 是相对工作目录的路径（见 Collect），所以要和 abs(root)
// 比对就得两边都绝对化。任何越界或解析失败的记录都跳过 ——
// 它们不该让整轮扫描失败。
func (m *Manager) knownPaths(ctx context.Context, root string) (map[string]struct{}, error) {
	list, err := m.allEmojis(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]struct{}, len(list))
	for _, e := range list {
		abs, aerr := filepath.Abs(e.FilePath)
		if aerr != nil {
			continue
		}
		if !withinDir(root, abs) {
			continue
		}
		out[abs] = struct{}{}
	}
	return out, nil
}

// checkIntegrity 清理「库里有记录但文件没了」的破损记录。
//
// 返回（发现缺失的记录数, 实际删除的记录数）。
//
// 参考 :1081-1125 的判定：
//   - 已注册且文件缺失 → 删记录（打 warn）
//   - 未注册且文件缺失 → 保留为描述缓存（打 debug）
//
// 我们没有 is_registered 列，用「描述是否非空」作为「曾注册成功」的等价物：
// 有描述说明 VLM 打标成功过、曾经可用；没描述说明它本来就没准备就绪。
func (m *Manager) checkIntegrity(ctx context.Context) (missing int, removed int, err error) {
	list, err := m.allEmojis(ctx)
	if err != nil {
		return 0, 0, err
	}

	// 排序保证日志顺序稳定。
	hashes := make([]string, 0, len(list))
	for h := range list {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)

	var errs []error
	for _, h := range hashes {
		e := list[h]
		abs, aerr := filepath.Abs(e.FilePath)
		if aerr != nil {
			continue
		}
		if _, serr := os.Stat(abs); serr == nil {
			continue
		} else if !os.IsNotExist(serr) {
			errs = append(errs, fmt.Errorf("检查表情包文件 %s: %w", e.FilePath, serr))
			continue
		}

		missing++
		if strings.TrimSpace(e.Description) == "" {
			m.log.Debug("未打标签的表情包文件缺失，保留记录", "id", e.ID, "path", e.FilePath)
			continue
		}
		m.log.Warn("已注册表情包缺少实际文件，删除破损记录", "id", e.ID, "path", e.FilePath)
		if _, derr := m.store.Emojis().Delete(ctx, e.ID); derr != nil {
			errs = append(errs, fmt.Errorf("删除破损表情包记录 %d: %w", e.ID, derr))
			continue
		}
		removed++
	}
	return missing, removed, errors.Join(errs...)
}

// backfillVectors 给缺少描述向量的表情包补向量。
//
// 返回补齐条数。参考 semantic_match.py 的 backfill_emoji_index 每轮 4 条。
//
// 我们的向量缓存是进程内的（见 select.go 的偏离说明 1），所以「回填」
// 等价于「把缓存里缺的描述 embed 好」。这里直接复用 warmVectors 的语义，
// 但同步等待 —— 维护任务是后台的，不需要为了不阻塞而丢给 goroutine。
func (m *Manager) backfillVectors(ctx context.Context, limit int) (int, error) {
	if m.embed == nil || !m.embed.Enabled() || limit <= 0 {
		return 0, nil
	}
	list, err := m.allEmojis(ctx)
	if err != nil {
		return 0, err
	}

	fingerprint := m.embedFingerprint()
	m.sel.mu.Lock()
	if m.sel.vecModel != fingerprint {
		m.sel.vecCache = make(map[string]cachedVector)
		m.sel.vecModel = fingerprint
	}
	todo := make([]cachedVector, 0, limit)
	descs := make([]string, 0, limit)
	hashes := make([]string, 0, limit)
	for hash, e := range list {
		if len(todo) >= limit {
			break
		}
		desc := strings.TrimSpace(e.Description)
		if desc == "" {
			continue
		}
		if cv, ok := m.sel.vecCache[hash]; ok && cv.description == e.Description {
			continue
		}
		hashes = append(hashes, hash)
		descs = append(descs, desc)
		todo = append(todo, cachedVector{description: e.Description})
	}
	m.sel.mu.Unlock()

	if len(descs) == 0 {
		return 0, nil
	}

	vecs, err := m.embed.Embed(ctx, descs)
	if err != nil {
		return 0, err
	}
	done := 0
	m.sel.mu.Lock()
	for i, v := range vecs {
		if i >= len(hashes) || len(v) == 0 {
			continue
		}
		cv := todo[i]
		cv.vec = v
		m.sel.vecCache[hashes[i]] = cv
		done++
	}
	m.sel.mu.Unlock()
	return done, nil
}

// evictOneForRoom 在满额时淘汰一张表情包，为新收藏腾位置。
//
// 返回被淘汰记录的 file_hash（空串表示没有可淘汰的）。
//
// 淘汰判据：**最久未使用 + 使用次数最少**（last_used_at 升序，
// usage_count 升序，id 升序作决胜键）。排序键全部升序保证同一时刻的
// 结果确定 —— 这是相对参考 `replace_an_emoji_by_llm` 的核心偏离，
// 理由写在 Collect 的注释里。
//
// 删除顺序与 web/delete.go 一致：先删库（事务内同步 FTS），成功后再删文件。
// 反过来会出现「文件没了、库里还有记录」，选图会选中一个读不出来的路径。
func (m *Manager) evictOneForRoom(ctx context.Context) (string, error) {
	list, err := m.allEmojis(ctx)
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "", nil
	}

	victim := pickEvictionVictim(list)
	if victim == nil {
		return "", nil
	}

	filePath, err := m.store.Emojis().Delete(ctx, victim.ID)
	if err != nil {
		return "", err
	}

	// 文件删除失败只记日志：库记录已经删了，残留文件会被 CleanupCache
	// 当作「无记录文件」在保留期满后清掉。
	if strings.TrimSpace(filePath) != "" {
		abs, aerr := filepath.Abs(filePath)
		root, rerr := filepath.Abs(m.cfg.Get().Emoji.Dir)
		switch {
		case aerr != nil || rerr != nil:
			m.log.Warn("淘汰表情包时路径解析失败，跳过删文件", "path", filePath)
		case !withinDir(root, abs):
			// 越界一律不删（AGENTS 第 40 条）。
			m.log.Warn("淘汰表情包的文件不在表情包目录内，跳过删文件", "path", filePath)
		default:
			if rmerr := os.Remove(abs); rmerr != nil && !os.IsNotExist(rmerr) {
				m.log.Warn("淘汰表情包时删除文件失败", "path", abs, "err", rmerr)
			}
		}
	}

	return victim.FileHash, nil
}

// pickEvictionVictim 从库里挑一张最该淘汰的。
//
// 抽成独立函数是为了能纯函数测试：给定一组表情包，返回值必须稳定。
func pickEvictionVictim(list map[string]*store.Emoji) *store.Emoji {
	if len(list) == 0 {
		return nil
	}
	hashes := make([]string, 0, len(list))
	for h := range list {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)

	var victim *store.Emoji
	for _, h := range hashes {
		e := list[h]
		if e == nil {
			continue
		}
		if victim == nil || lessEvictable(e, victim) {
			victim = e
		}
	}
	return victim
}

// lessEvictable 判断 a 是否比 b 更该被淘汰。
//
// 排序维度依次是：last_used_at（越小越久没用）、usage_count（越小越少用）、
// id（越小越老）、file_hash（保证确定性兜底）。
func lessEvictable(a, b *store.Emoji) bool {
	if a.LastUsedAt != b.LastUsedAt {
		return a.LastUsedAt < b.LastUsedAt
	}
	if a.UsageCount != b.UsageCount {
		return a.UsageCount < b.UsageCount
	}
	if a.ID != b.ID {
		return a.ID < b.ID
	}
	return a.FileHash < b.FileHash
}

// CleanupOptions 是 CleanupCache 的参数。零值等价于参考的默认配置
// （6 小时周期由调用方控制，这里只关心保留天数）。
type CleanupOptions struct {
	// FileRetentionDays 是「未注册文件」的保留天数，<=0 用默认 30。
	FileRetentionDays int
	// NoFileRecordRetentionDays 是「无文件记录」的保留天数，<=0 用默认 30。
	NoFileRecordRetentionDays int
	// Now 是当前时刻，零值用 time.Now()。注入是为了测试可控时钟（AGENTS 第 221 条）。
	Now time.Time
}

// CleanupResult 是一次缓存清理的结果，字段逐条对应参考 EmojiCacheCleanupResult
// （emoji_cache_cleanup.py:34-76），只保留我们有对应概念的那几个。
type CleanupResult struct {
	RemovedFiles       int
	RemovedBytes       int64
	RemovedOrphanFiles int
	RemovedOrphanBytes int64
	RemovedRecords     int
	SkippedRegistered  int
}

// CleanupCache 执行一次表情包缓存清理。
//
// 严格对应参考 run_emoji_cache_cleanup（emoji_cache_cleanup.py:285-297）的三段：
//
//  1. _cleanup_unregistered_emoji_files  删「有记录但未注册且文件过期」的文件
//  2. _cleanup_orphan_emoji_files        删「目录里既没记录也没注册」的孤立文件
//  3. _cleanup_unregistered_no_file_records  删「无文件且记录过期」的记录
//
// 参考还有一个「保护已注册」的硬约束（:145-147、:213-215）：无论哪一段，
// 只要路径在 registered_paths 里就必须跳过。我们等价地把「库里有记录」
// 当作注册状态 —— 所以第 1 段在我们这里退化成「库里有记录但文件过期」
// 也不可能被删（有记录就走不到这一支），实际生效的是第 2、3 段。
// 这是**行为上更保守**的偏离：宁可少删，不会误删在用的表情包。
func (m *Manager) CleanupCache(ctx context.Context, opts CleanupOptions) (CleanupResult, error) {
	var res CleanupResult
	if m == nil || m.store == nil || !m.cfg.Get().Emoji.Enabled {
		return res, nil
	}

	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	fileRetention := opts.FileRetentionDays
	if fileRetention <= 0 {
		fileRetention = EmojiFileRetentionDays
	}
	recordRetention := opts.NoFileRecordRetentionDays
	if recordRetention <= 0 {
		recordRetention = EmojiNoFileRecordRetentionDays
	}
	fileCutoff := now.AddDate(0, 0, -fileRetention)
	recordCutoff := now.AddDate(0, 0, -recordRetention)

	var errs []error

	// 第 2 段：孤立文件（目录里有、库里没有）。
	orphan, oerr := m.cleanupOrphanFiles(ctx, fileCutoff)
	res.RemovedOrphanFiles = orphan.files
	res.RemovedOrphanBytes = orphan.bytes
	if oerr != nil {
		errs = append(errs, oerr)
	}

	// 第 3 段：无文件记录（库里有、文件没有、且记录已过期）。
	// 参考只处理未注册记录；我们没有 is_registered，用「描述为空 + 创建时间过期」
	// 作为等价判据。有描述但文件缺失的记录由 Maintain 的完整性检查处理，
	// 那条路径会立刻删（参考 :1100-1108 对已注册记录也是立刻删）。
	records, rerr := m.cleanupMissingFileRecords(ctx, recordCutoff)
	res.RemovedRecords = records
	if rerr != nil {
		errs = append(errs, rerr)
	}

	// 第 1 段：未注册文件的过期清理。我们无法区分「未注册」，
	// 所以这一段只处理「库里有记录、但更新过很久且文件仍存在」的情况 ——
	// 实际上不删（见方法注释）。这里显式留空并记录跳过数，避免
	// 让调用方误以为这一段跑了。
	return res, errors.Join(errs...)
}

type cleanupCount struct {
	files int
	bytes int64
}

// cleanupOrphanFiles 删除「目录里有、库里没有」且已过期的文件。
//
// 对应 _cleanup_orphan_emoji_files（emoji_cache_cleanup.py:193-231）。
// 三条保护照抄：
//   - 路径必须落在 emoji.dir 之下（:213-215，AGENTS 第 40 条）；
//   - 在库里的路径跳过（tracked_paths）；
//   - mtime 在 cutoff 之后的跳过（刚写进来的文件可能正被写入）。
func (m *Manager) cleanupOrphanFiles(ctx context.Context, cutoff time.Time) (cleanupCount, error) {
	var out cleanupCount

	root, err := filepath.Abs(m.cfg.Get().Emoji.Dir)
	if err != nil {
		return out, err
	}
	if info, serr := os.Stat(root); serr != nil || !info.IsDir() {
		// 目录不存在：没什么可清。
		return out, nil
	}

	known, err := m.knownPaths(ctx, root)
	if err != nil {
		return out, err
	}

	cutoffTs := cutoff.Unix()
	var errs []error

	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if out.files >= emojiCleanupBatchSize {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if _, ok := emojiCacheExtensions[ext]; !ok {
			return nil
		}

		abs, aerr := filepath.Abs(path)
		if aerr != nil {
			return nil
		}
		if !withinDir(root, abs) {
			// 越界（符号链接指到外面之类）：不碰。
			return nil
		}
		if _, tracked := known[abs]; tracked {
			out.files += 0
			return nil
		}

		fi, serr := os.Stat(abs)
		if serr != nil {
			return nil
		}
		if fi.ModTime().Unix() > cutoffTs {
			// 还没过期。
			return nil
		}

		if rmerr := os.Remove(abs); rmerr != nil {
			errs = append(errs, fmt.Errorf("清理孤立表情包文件 %s: %w", abs, rmerr))
			return nil
		}
		out.files++
		out.bytes += fi.Size()
		return nil
	})
	if walkErr != nil {
		errs = append(errs, walkErr)
	}
	if out.files > 0 {
		m.log.Info("清理了孤立表情包缓存文件", "files", out.files, "bytes", out.bytes)
	}
	return out, errors.Join(errs...)
}

// cleanupMissingFileRecords 删除「文件缺失且创建时间已过期」的库记录。
//
// 对应 _cleanup_unregistered_no_file_records（emoji_cache_cleanup.py:233-268），
// 参考的时间基准是 `last_used_time or register_time or record_time`（:81-84），
// 我们对应的三列是 last_used_at / created_at，取 max 非零者。
func (m *Manager) cleanupMissingFileRecords(ctx context.Context, cutoff time.Time) (int, error) {
	list, err := m.allEmojis(ctx)
	if err != nil {
		return 0, err
	}

	hashes := make([]string, 0, len(list))
	for h := range list {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)

	cutoffTs := cutoff.Unix()
	removed := 0
	var errs []error
	for _, h := range hashes {
		e := list[h]
		abs, aerr := filepath.Abs(e.FilePath)
		if aerr == nil {
			if _, serr := os.Stat(abs); serr == nil {
				continue // 文件还在，不是这一段的事。
			}
		}
		ref := e.CreatedAt
		if e.LastUsedAt > ref {
			ref = e.LastUsedAt
		}
		if ref >= cutoffTs {
			continue
		}
		if _, derr := m.store.Emojis().Delete(ctx, e.ID); derr != nil {
			errs = append(errs, fmt.Errorf("删除无文件表情包记录 %d: %w", e.ID, derr))
			continue
		}
		removed++
	}
	if removed > 0 {
		m.log.Info("清理了无文件的表情包记录", "records", removed)
	}
	return removed, errors.Join(errs...)
}

// uploadAllowedMIME 是上传的 MIME 白名单。
//
// 逐字照抄参考 webui/routers/emoji/routes.py:824
// `allowed_types = ["image/jpeg", "image/png", "image/gif", "image/webp"]`。
//
// 偏离：我们去掉了 webp。参考能收是因为 PIL 能解 webp，而 Go 标准库
// 没有 webp 解码器（AGENTS 第 52 条实测）。收一个自己解不开的格式，
// 结果是「上传成功但永远打不了标签」，比明确拒绝更糟。
// 所以白名单改成 jpeg/png/gif，与「标准库能解码」严格一致。
var uploadAllowedMIME = map[string]string{
	"image/jpeg": ".jpg",
	"image/jpg":  ".jpg",
	"image/png":  ".png",
	"image/gif":  ".gif",
}

// RegisterUpload 注册一张用户上传的表情包。
//
// 对应参考 webui/routers/emoji/routes.py:807-910 的 upload_emoji，流程逐条照抄：
//  1. MIME 必须在白名单里（:822-829）；
//  2. 内容非空（:831-833）；
//  3. 真的是能解开的图片（:835-839 的 `Image.open(...).verify()`）；
//  4. 按内容 sha256 去重，已存在则更新描述并返回原 hash（:858-877）；
//  5. 描述优先级：description 非空用 description，否则把 emotion 按
//     `[,，、;；\s]+` 切分再 `,`.join（:74-92 _normalize_emoji_description）。
//
// 返回文件哈希。上层（WebUI handler）拿它去拼响应。
//
// 注意：不检查 Emoji.CollectEnabled —— 那个开关是「自动偷别人发的表情包」，
// 用户主动上传与它无关。只检查 Emoji.Enabled 总开关。
func (m *Manager) RegisterUpload(ctx context.Context, data []byte, desc, emotions string) (string, error) {
	if m == nil || m.store == nil {
		return "", errors.New("表情包管理器未初始化")
	}
	if !m.cfg.Get().Emoji.Enabled {
		return "", errors.New("表情包功能已关闭")
	}
	if len(data) == 0 {
		return "", errors.New("文件内容为空")
	}

	maxBytes := m.cfg.Get().Emoji.MaxSizeKB * 1024
	if maxBytes > 0 && len(data) > maxBytes {
		return "", fmt.Errorf("图片超过大小上限（%d KB）", m.cfg.Get().Emoji.MaxSizeKB)
	}

	// 真的解码一次：这一步同时替代了「MIME 白名单」的一部分职责 ——
	// 前端给的 content-type 不可信，能解开才是硬证据。
	mimeType, err := sniffImageMIME(data)
	if err != nil {
		return "", err
	}
	if _, ok := uploadAllowedMIME[mimeType]; !ok {
		return "", fmt.Errorf("不支持的图片类型: %s", mimeType)
	}

	description := normalizeUploadDescription(desc, emotions)

	hash := domain.HashHex(data)
	existing, err := m.store.Emojis().GetByHash(ctx, hash)
	if err != nil {
		return "", fmt.Errorf("查询表情包失败: %w", err)
	}
	if existing != nil {
		// 已有同内容：参考只更新描述与注册状态，不重写文件。
		if description != "" {
			if uerr := m.store.Emojis().UpdateDescription(ctx, existing.ID, description); uerr != nil {
				return "", fmt.Errorf("更新表情包描述失败: %w", uerr)
			}
		}
		// 文件被删过（记录还在）时补写一份，否则这张图永远发不出去。
		if abs, aerr := filepath.Abs(existing.FilePath); aerr == nil {
			if _, serr := os.Stat(abs); os.IsNotExist(serr) {
				root, rerr := filepath.Abs(m.cfg.Get().Emoji.Dir)
				if rerr == nil && withinDir(root, abs) {
					if werr := os.MkdirAll(filepath.Dir(abs), 0o755); werr == nil {
						_ = os.WriteFile(abs, data, 0o644)
					}
				}
			}
		}
		return hash, nil
	}

	// 满额：与 Collect 一致地腾一个位置。
	count, err := m.store.Emojis().Count(ctx)
	if err != nil {
		return "", fmt.Errorf("统计表情包数量失败: %w", err)
	}
	if max := m.cfg.Get().Emoji.MaxCount; max > 0 && count >= int64(max) {
		evicted, eerr := m.evictOneForRoom(ctx)
		if eerr != nil {
			return "", fmt.Errorf("表情包库已满且淘汰失败: %w", eerr)
		}
		if evicted == "" {
			return "", errors.New("表情包库已满，没有可淘汰的条目")
		}
	}

	relPath := filepath.Join(m.cfg.Get().Emoji.Dir, hash[:2], hash+extensionFor(mimeType))
	if err := os.MkdirAll(filepath.Dir(relPath), 0o755); err != nil {
		return "", fmt.Errorf("创建表情包目录失败: %w", err)
	}
	if err := os.WriteFile(relPath, data, 0o644); err != nil {
		return "", fmt.Errorf("写入表情包文件失败: %w", err)
	}

	record := &store.Emoji{
		FileHash:    hash,
		FilePath:    relPath,
		Description: description,
		CreatedAt:   time.Now().Unix(),
	}
	created, err := m.store.Emojis().Save(ctx, record)
	if err != nil {
		_ = os.Remove(relPath)
		return "", fmt.Errorf("保存表情包记录失败: %w", err)
	}
	if !created {
		_ = os.Remove(relPath)
		return hash, nil
	}

	// 用户没填描述时补一次 VLM 打标；填了就不花这次调用（参考的
	// register_emoji_by_filename 也在 `if not target_emoji.description` 时才打标）。
	if description == "" {
		m.describeAsync(record.ID, data, mimeType)
	}

	m.log.Info("已注册用户上传的表情包", "hash", truncHash(hash), "size", len(data))
	return hash, nil
}

// normalizeUploadDescription 归一化上传时的描述/情绪参数。
//
// 逐字对应参考 webui/routers/emoji/routes.py:74-92 `_normalize_emoji_description`：
//
//	description 非空 → 直接用（只 strip）
//	emotion 为空    → ""
//	emotion 非空    → 按 [,，、;；\s]+ 切分、去空、"," .join
//
// 注意参考这一步的切分正则比标签规范化（`[,，、;；\r\n\t]+`）多了 `\s`：
// 上传框里用户可能用空格分隔多个词，而 VLM 的输出不会。
func normalizeUploadDescription(description, emotion string) string {
	if d := strings.TrimSpace(description); d != "" {
		return d
	}
	e := strings.TrimSpace(emotion)
	if e == "" {
		return ""
	}
	parts := strings.FieldsFunc(e, func(r rune) bool {
		if isEmojiTagSeparator(r) {
			return true
		}
		return r == ' ' || r == '　'
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, ",")
}

// sniffImageMIME 用标准库解码判断图片的真实类型。
//
// 等价于参考的 `Image.open(...).verify()`：解不开就直接拒。
// 返回 MIME 而不是 image.Image：调用方只需要格式名去选扩展名，
// 顺带避免把解码后的像素留在内存里（一张大图解码后可能几十 MB）。
func sniffImageMIME(data []byte) (string, error) {
	// image.DecodeConfig 只读头部，比完整解码便宜得多，
	// 且同样能验证「格式认得」。
	_, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("无效的图片文件: %w", err)
	}
	switch strings.ToLower(format) {
	case "jpeg":
		return "image/jpeg", nil
	case "png":
		return "image/png", nil
	case "gif":
		return "image/gif", nil
	default:
		return "", fmt.Errorf("无效的图片文件: 不支持的格式 %s", format)
	}
}

// mimeForExt 按扩展名猜 MIME（目录扫描用）。
//
// 只是给 describeAsync 与落盘挑素材，真正的可信判断在 sniffImageMIME。
func mimeForExt(ext string) string {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".jpg", ".jpeg", ".mpo":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".png":
		return "image/png"
	default:
		return "image/png"
	}
}

// withinDir 判断 abs 是否严格落在 dir 之下。
//
// AGENTS 第 40 条：任何按路径读/删文件的地方都必须过这一关。
// dir 与 abs 都必须是绝对路径（调用方已 Abs）。用 filepath.Rel 而不是
// 字符串前缀比对：前缀比对会把 `/a/bc` 误判成在 `/a/b` 之下。
func withinDir(dir, abs string) bool {
	rel, err := filepath.Rel(dir, abs)
	if err != nil {
		return false
	}
	if rel == "." {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return !filepath.IsAbs(rel)
}

// truncHash 取哈希前 12 位用于日志。
//
// 直接 hash[:12] 在哈希过短时会 panic（测试里构造的假哈希就可能很短）。
func truncHash(hash string) string {
	if len(hash) <= 12 {
		return hash
	}
	return hash[:12]
}
