// Package emoji 负责表情包的收集、打标签与选图。
//
// 对应 MaiBot 的 src/emoji_system/emoji_manager.py。
// 与参考实现的四块差异（每块的「参考是什么 / 我们是什么 / 为什么」都写在
// 对应实现文件的头部）：
//   - 没有拼图给视觉模型选（不做子代理，见 AGENTS.md；见 select.go）
//   - 满额时按「最久未用 + 少用」淘汰一张，不调 LLM 决策（见 maintenance.go）
//   - 标签切分照抄参考，但**没有任何长度截断**（见 tags.go）
//   - GIF 不抽帧，提示词里那句「由抽帧拼接」在运行时被换成真话（见 promptadjust.go）
//
// 运维能力（定期维护 / 缓存清理 / 用户上传）在 maintenance.go。
package emoji

import (
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"

	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/embedding"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/llm"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// Manager 管理表情包库。
type Manager struct {
	cfg   *config.Store
	store *store.DB
	llm   *llm.Client
	log   *logx.Logger

	// embed 用于语义选图（描述向量化）。
	//
	// 未配置 embedding 任务时 Enabled() 为 false，选图自动走
	// 「情绪标签编辑距离」路径（参考实现自己的降级实现，见 select.go）。
	embed *embedding.Client

	// 后台打标签任务的并发闸门。
	// VLM 调用很贵，同一时刻只跑一个，排队由 channel 承担。
	jobs chan struct{}
	wg   sync.WaitGroup

	// sel 聚合选图需要的全部可变状态（最近发送队列、向量缓存、随机源）。
	// 单独一把锁：选图是聊天热路径，不该和后台打标签抢锁。
	sel selectState
}

// New 创建管理器。
//
// embed 由调用方装配（app.go / 测试），不在内部自建：
// 依赖一律由装配层注入是现有架构的约定（RuntimeOptions 里
// Registry / Prompts / Embedding 都是这么进来的）。内部自建会让
// 「没配 embedding 模型」这种情况在测试里无法注入、在 mock 里无法关闭。
//
// embed 传 nil 或未配置 embedding 任务时，选图自动走
// 「情绪标签编辑距离」路径（参考实现自己的降级实现，见 select.go）。
func New(cfg *config.Store, db *store.DB, client *llm.Client, embed *embedding.Client) *Manager {
	m := &Manager{
		cfg:   cfg,
		store: db,
		llm:   client,
		log:   logx.Get("emoji"),
		embed: embed,
		jobs:  make(chan struct{}, 1),
		sel:   newSelectState(),
	}
	return m
}

// Close 等待后台任务收尾。
func (m *Manager) Close() { m.wg.Wait() }

// Collect 尝试把一个收到的表情包收进库。
//
// 对应参考实现的 ensure_emoji_saved + register_emoji_to_db。
//
// 返回 true 表示这次确实新增了一条。以下情况静默跳过（返回 false, nil）：
//   - 功能关闭
//   - 二进制为空或太大
//   - 库里已有同样的内容（按哈希去重）
//   - 库已满
//
// 只有真正写盘/写库失败才返回错误。
func (m *Manager) Collect(ctx context.Context, binary []byte, mimeType, sessionID, userID string) (bool, error) {
	if !m.cfg.Get().Emoji.Enabled || !m.cfg.Get().Emoji.CollectEnabled {
		return false, nil
	}
	if len(binary) == 0 {
		return false, nil
	}

	maxBytes := m.cfg.Get().Emoji.MaxSizeKB * 1024
	if maxBytes > 0 && len(binary) > maxBytes {
		return false, nil
	}

	hash := domain.HashHex(binary)
	if existing, err := m.store.Emojis().GetByHash(ctx, hash); err != nil {
		return false, fmt.Errorf("查询表情包失败: %w", err)
	} else if existing != nil {
		return false, nil
	}

	count, err := m.store.Emojis().Count(ctx)
	if err != nil {
		return false, fmt.Errorf("统计表情包数量失败: %w", err)
	}
	full := false
	if max := m.cfg.Get().Emoji.MaxCount; max > 0 && count >= int64(max) {
		full = true
	}

	// 落盘。目录按哈希前两位分桶，避免单目录下堆几万个文件。
	ext := extensionFor(mimeType)
	relPath := filepath.Join(m.cfg.Get().Emoji.Dir, hash[:2], hash+ext)
	absPath := relPath
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return false, fmt.Errorf("创建表情包目录失败: %w", err)
	}
	if err := os.WriteFile(absPath, binary, 0o644); err != nil {
		return false, fmt.Errorf("写入表情包文件失败: %w", err)
	}

	// 满额策略。
	//
	// 参考实现（emoji_manager.py:1268-1278）在满额且 do_replace 打开时走
	// `replace_an_emoji_by_llm`（:865-947）：按 1/(query_count+1) 加权抽 20 张
	// 候选拼图交给模型，让模型决定「取消注册编号 N」。
	//
	// 偏离：我们不用 LLM 决策，改成按「最久未使用 + 使用次数最少」淘汰一张。
	// 理由：
	//  1. 省一次模型调用 —— 收藏表情包是高频的被动行为，每次满额都调一次
	//     模型，成本与延迟都不划算；
	//  2. 确定性更好 —— 同一个库、同一批图，淘汰结果是可预期的，
	//     出问题能复现；LLM 决策每次都不一样，出问题只能猜；
	//  3. 我们没有「拼图给视觉模型」这条链路（不做子代理，见 AGENTS 第三节），
	//     而参考的选人是靠看拼图 —— 没有拼图的 LLM 决策只剩编号随机。
	//
	// 位置放在「新图已落盘、入库之前」：此时新文件已经安全，淘汰失败
	// 只需删掉这份新文件即可回滚，不会出现「淘汰了旧图、新图又没进来」。
	//
	// TODO(config): 待接线 emoji.full_replace_policy（默认 "evict_lru"，
	// 可选 "stop" = 参考关闭 do_replace 时的行为：满即停）。
	if full {
		evicted, err := m.evictOneForRoom(ctx)
		if err != nil {
			_ = os.Remove(absPath)
			m.log.Warn("表情包库已满且淘汰失败，跳过本次收藏", "count", count, "err", err)
			return false, nil
		}
		if evicted == "" {
			_ = os.Remove(absPath)
			m.log.Debug("表情包库已满，没有可淘汰的条目，不再收藏", "count", count)
			return false, nil
		}
		m.log.Info("表情包库已满，已淘汰一张旧表情", "hash", truncHash(evicted), "count", count)
	}

	record := &store.Emoji{
		FileHash:      hash,
		FilePath:      relPath,
		SourceSession: sessionID,
		SourceUser:    userID,
		CreatedAt:     time.Now().Unix(),
	}
	created, err := m.store.Emojis().Save(ctx, record)
	if err != nil {
		// 写库失败时把刚落的盘也清掉，避免留下孤儿文件。
		_ = os.Remove(absPath)
		return false, fmt.Errorf("保存表情包记录失败: %w", err)
	}
	if !created {
		// 并发情况下别人先写进去了，删掉自己这份。
		_ = os.Remove(absPath)
		return false, nil
	}

	m.log.Info("已收藏表情包", "hash", hash[:12], "size", len(binary), "user", userID)

	// 打标签是异步的：VLM 调用慢，不能拖住消息处理。
	m.describeAsync(record.ID, binary, mimeType)

	return true, nil
}

// describeAsync 在后台用 VLM 生成情绪标签。
func (m *Manager) describeAsync(id int64, binary []byte, mimeType string) {
	// 没有配置视觉模型就不用排队了，描述留空。
	// 留空的表情包仍然可以被 Random 选中发送，只是没法按情绪检索。
	if len(m.cfg.Get().ResolveModels(config.TaskVLM)) == 0 {
		return
	}

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()

		select {
		case m.jobs <- struct{}{}:
			defer func() { <-m.jobs }()
		case <-time.After(10 * time.Second):
			// 排队太久就放弃：表情包描述不是关键路径，
			// 积压一长串 VLM 调用只会拖慢整个系统。
			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()

		desc, err := m.describe(ctx, binary, mimeType)
		if err != nil {
			m.log.Warn("生成表情包描述失败", "id", id, "err", err)
			return
		}
		if desc == "" {
			return
		}
		if err := m.store.Emojis().UpdateDescription(ctx, id, desc); err != nil {
			m.log.Warn("写入表情包描述失败", "id", id, "err", err)
			return
		}
		m.log.Debug("表情包已打标签", "id", id, "desc", desc)
	}()
}

// describe 调 VLM 生成情绪标签。
//
// 提示词逐字照抄 refs/MaiBot/prompts/zh-CN/emoji_content_analysis.prompt。
// 参考实现还会先把 GIF 抽帧拼图（emoji_manager.py:1041-1042），这里不做 ——
// 直接发原图。因为发的是原图而不是拼图，提示词里那句「GIF 由抽帧横向拼接
// 而成」与实际输入不符，所以渲染后走 adjustPromptForInput 把那段换成真话
// （见 promptadjust.go）。
func (m *Manager) describe(ctx context.Context, binary []byte, mimeType string) (string, error) {
	imageType := "STATIC"
	if strings.Contains(strings.ToLower(mimeType), "gif") {
		imageType = "GIF"
	}

	promptText := renderPrompt(promptNameAnalysis, map[string]string{
		"image_type": imageType,
	})
	// 我们从不抽帧（gifFramesCollaged=false），所以提示词里关于拼图的描述
	// 一律换成「只提供整张动图」。
	promptText = adjustPromptForInput(promptText, false)

	mime := strings.TrimSpace(mimeType)
	if mime == "" {
		mime = "image/png"
	}
	images := []string{"data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(binary)}

	resp, err := m.llm.Generate(ctx, config.TaskVLM, &llm.Request{
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: promptText, Images: images},
		},
	})
	if err != nil {
		return "", err
	}

	// 切分 + 去空 + 按小写去重 + 逗号 join，逐字照抄参考
	// emoji_manager.py:1025-1033（见 tags.go 的说明）。
	//
	// 这里**不再**做任何长度截断：参考没有截断，靠提示词
	// 「最多 5 个标签」约束长度。原先的 `text[:120]` 是按字节切，
	// 中文会被切成非法 UTF-8（AGENTS 第 21 条的翻版），
	// 坏字节会进库、进 FTS 索引、最终进提示词。
	tags := NormalizeEmojiTags(resp.Content)
	if len(tags) == 0 {
		// 参考同样在这里拒收（"视觉模型返回空标签，跳过注册"）：
		// 返回空串让调用方走「描述留空」分支，而不是写一条空描述。
		return "", nil
	}
	return JoinEmojiTags(tags), nil
}

// 表情包打标签的提示词在 internal/prompt/embedded/zh-CN/
// emoji_content_analysis.prompt（可在 WebUI 里改），默认内容逐字照抄
// refs/MaiBot/prompts/zh-CN/emoji_content_analysis.prompt。
// extensionFor 按 MIME 猜扩展名。
func extensionFor(mimeType string) string {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/bmp":
		return ".bmp"
	default:
		return ".png"
	}
}
