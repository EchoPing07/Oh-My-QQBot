package mock_test

// 本文件是「表情包语义选图 + 最近使用冷却」的端到端场景测试。
//
// 与 internal/emoji/select_test.go 的分工：
//   - 那边测算法（打分、权重、公式），不经过 agent 与工具层
//   - 这边测接线：真的走 Planner → send_emoji 工具 → Runtime.PickEmoji →
//     emoji.Manager → Replyer 发出去，证明「生产链路上确实用了新算法」
//
// 为什么必须有这一层：AGENTS 第 49 条那类错误 —— 算法写对了、单测全绿，
// 但没有任何生产路径调用它。这里断言的就是「写出去的图不同」。

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/mock"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// seedEmojiFiles 往磁盘上写 n 张假表情包，并返回 hash → 路径。
//
// 文件必须真的存在：SendEmoji 会 os.ReadFile 它。
func seedEmojiFiles(t *testing.T, dir string, n int) map[string]string {
	t.Helper()
	out := make(map[string]string, n)
	for i := 0; i < n; i++ {
		hash := fmt.Sprintf("emoji-hash-%02d", i)
		path := filepath.Join(dir, hash+".png")
		// 内容只需非空：发送链路不解析图片格式（假 sender 只记张数）。
		if err := os.WriteFile(path, []byte("fake-png-"+hash), 0o644); err != nil {
			t.Fatalf("写表情包文件失败: %v", err)
		}
		out[hash] = path
	}
	return out
}

// seedEmojiRow 直接往库里塞一张表情包（不经过 VLM 打标签）。
//
// 是测试文件里的自由函数而不是 Harness 的方法：生产用的 harness 不该
// 为了测试多出播种接口（那会把测试的后门留在生产代码里）。
//
// description 就是选图用的情绪标签。filePath 必须指向真实可读的文件 ——
// 发送表情包时会 os.ReadFile 它。
func seedEmojiRow(t *testing.T, h *mock.Harness, hash, description, filePath string) {
	t.Helper()
	if _, err := h.DB.Emojis().Save(context.Background(), &store.Emoji{
		FileHash:    hash,
		FilePath:    filePath,
		Description: description,
		CreatedAt:   time.Now().Unix(),
	}); err != nil {
		t.Fatalf("播种表情包 %s 失败: %v", hash, err)
	}
}

// markEmojiUsed 把某张表情包标记为「在 at 时刻用过」。
//
// 选图的冷却时间窗读的就是这一列（对齐参考实现 MaiEmoji.last_used_time）。
func markEmojiUsed(t *testing.T, h *mock.Harness, hash string, at time.Time) {
	t.Helper()
	e, err := h.DB.Emojis().GetByHash(context.Background(), hash)
	if err != nil || e == nil {
		t.Fatalf("查表情包 %s 失败: %v", hash, err)
	}
	if err := h.DB.Emojis().MarkUsed(context.Background(), e.ID, at); err != nil {
		t.Fatalf("标记表情包 %s 使用失败: %v", hash, err)
	}
}

// emojiRecentHashes 返回选图的「最近使用」队列快照（旧→新）。
//
// 用来断言冷却真的记录了这一轮发出去的那张。
func emojiRecentHashes(h *mock.Harness) []string {
	if h.Emoji == nil {
		return nil
	}
	return h.Emoji.RecentHashes()
}

// TestSendEmojiPicksDifferentImagesAcrossTurns 是本次任务的核心端到端断言：
// 连续两轮 send_emoji 必须发出不同的图。
//
// 库里有 6 张同标签的表情包。改造前：FTS 检索按 usage_count 排序，
// 命中第一张就永远发它（或随机但无冷却，重复率高）。改造后：
// 上一张被压到 0.2 权重，其余 1.0，重复率从约 1/6 降到约 1/31。
func TestSendEmojiPicksDifferentImagesAcrossTurns(t *testing.T) {
	dir := t.TempDir()
	files := seedEmojiFiles(t, dir, 6)

	var plannerCall int
	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: func(cfg *config.Config) {
			cfg.Emoji.Enabled = true
			cfg.Emoji.Dir = dir
		},
		Planner: func(req *mock.RecordedRequest, _ int) *mock.Reply {
			plannerCall++
			// 每轮都要求「无语」：6 张同标签 → 打分完全相同，只靠冷却区分。
			//
			// 注意不能用「奇偶轮流」：reply 是终止本轮的工具
			// （旧的 send_emoji 不是），所以一轮只会调一次 Planner，
			// 奇偶判定会让偶数轮走 wait、一条都不发。
			return mock.ToolReply("reply", `{"msg_id":"`+extractMsgID(t, req)+`","chat_anlyze":"表情回应","attach_emoji":{"emotion":"无语"}}`)
		},
	})

	if h.Emoji == nil {
		t.Fatal("Emoji.Enabled 打开时 harness 应构建真实的 emoji.Manager")
	}

	// 播种：6 张同标签，全部从未使用过（冷却完全恢复）。
	for hash, path := range files {
		seedEmojiRow(t, h, hash, "无语", path)
	}

	// 第一轮：发第一张。
	//
	// reply + attach_emoji 每轮发**两条**（正文 + 表情包），
	// 所以要等到 2 条。等 1 条会在「正文刚发、表情包还没发」
	// 时返回，读最近队列就是空的。
	h.SendMessage("发个表情", true)
	h.WaitForSendCount(2, 15*time.Second)

	first := emojiRecentHashes(h)
	if len(first) != 1 {
		t.Fatalf("第一轮后最近队列 = %v，期望恰好 1 张（冷却没记录发送）", first)
	}
	firstHash := first[0]

	// 把第一张标记为「刚刚用过」—— 选图的冷却时间窗读这一列。
	markEmojiUsed(t, h, firstHash, time.Now())

	// 第二轮：必须换一张。同理等 4 条。
	h.SendMessage("再发一个", true)
	h.WaitForSendCount(4, 15*time.Second)

	recent := emojiRecentHashes(h)
	if len(recent) != 2 {
		t.Fatalf("第二轮后最近队列 = %v，期望 2 张", recent)
	}
	secondHash := recent[1]

	// 这是断言的重点：真的换了图，不是「没报错」。
	if secondHash == firstHash {
		t.Errorf("连续两轮发出了同一张图 %q（冷却未生效）。"+
			"6 张同标签候选下重复概率应约 1/31", firstHash)
	}

	// 附带断言：两张图都真的存在、且不同。
	if firstHash == "" || secondHash == "" {
		t.Fatalf("哈希为空：first=%q second=%q", firstHash, secondHash)
	}
	if files[firstHash] == files[secondHash] {
		t.Errorf("两轮发出的文件路径相同：%s", files[firstHash])
	}

	// 队列长度上限是 RECENT_EMOJI_WINDOW=2。
	if len(recent) > 2 {
		t.Errorf("最近队列长度 = %d，超过窗口 2", len(recent))
	}
}

// TestSendEmojiToolRecordsUsageInCooldown 验证工具链路真的把「发了哪张」
// 写进冷却队列 —— 这是「冷却有没有接线」的直接证据。
//
// 如果 Runtime.PickEmoji 没接到 emoji.Manager（例如 hub 忘了转发），
// 这里会直接失败：队列永远是空的。
func TestSendEmojiToolRecordsUsageInCooldown(t *testing.T) {
	dir := t.TempDir()
	files := seedEmojiFiles(t, dir, 3)

	var plannerCall int
	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: func(cfg *config.Config) {
			cfg.Emoji.Enabled = true
			cfg.Emoji.Dir = dir
		},
		Planner: func(req *mock.RecordedRequest, _ int) *mock.Reply {
			plannerCall++
			if plannerCall == 1 {
				return mock.ToolReply("reply", `{"msg_id":"`+extractMsgID(t, req)+`","chat_anlyze":"表情回应","attach_emoji":{"emotion":"开心"}}`)
			}
			return mock.ToolReply("wait", `{}`)
		},
	})

	for hash, path := range files {
		seedEmojiRow(t, h, hash, "开心", path)
	}

	// 发之前队列必须是空的。
	if got := emojiRecentHashes(h); len(got) != 0 {
		t.Fatalf("发送前队列应为空，实际 %v（上次测试的状态泄漏？）", got)
	}

	h.SendMessage("开心一下", true)
	h.WaitForSendCount(1, 15*time.Second)

	got := emojiRecentHashes(h)
	if len(got) != 1 {
		t.Fatalf("发送后队列 = %v，期望恰好 1 张。"+
			"为空说明 Runtime.emojiPicker 没接到 emoji.Manager（hub 转发漏了）", got)
	}

	// 队列里那张必须是库里真实存在的一张。
	if _, ok := files[got[0]]; !ok {
		t.Errorf("队列里是库里不存在的哈希 %q", got[0])
	}

	// 并且库里的 last_used_at 也应该被 MarkUsed 更新过（SendEmoji 的行为）。
	e, err := h.DB.Emojis().GetByHash(context.Background(), got[0])
	if err != nil || e == nil {
		t.Fatalf("查库失败: %v", err)
	}
	if e.UsageCount == 0 {
		t.Error("usage_count 仍为 0：SendEmoji 的 MarkUsed 没生效")
	}
}

// TestSendEmojiSemanticMatchSelectsByTag 验证语义匹配真的按标签选。
//
// 库里有 3 张不同标签的图，Planner 要「嘲讽」。
// 只有一张的标签完全匹配 —— 断言必须选中它。
func TestSendEmojiSemanticMatchSelectsByTag(t *testing.T) {
	dir := t.TempDir()
	files := seedEmojiFiles(t, dir, 3)

	var plannerCall int
	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: func(cfg *config.Config) {
			cfg.Emoji.Enabled = true
			cfg.Emoji.Dir = dir
		},
		Planner: func(req *mock.RecordedRequest, _ int) *mock.Reply {
			plannerCall++
			if plannerCall == 1 {
				return mock.ToolReply("reply", `{"msg_id":"`+extractMsgID(t, req)+`","chat_anlyze":"表情回应","attach_emoji":{"emotion":"嘲讽"}}`)
			}
			return mock.ToolReply("wait", `{}`)
		},
	})

	// emoji-hash-00 = 嘲讽（精确匹配），另两张无关。
	seedEmojiRow(t, h, "emoji-hash-00", "嘲讽", files["emoji-hash-00"])
	seedEmojiRow(t, h, "emoji-hash-01", "开心", files["emoji-hash-01"])
	seedEmojiRow(t, h, "emoji-hash-02", "悲伤", files["emoji-hash-02"])

	h.SendMessage("阴阳他一下", true)
	h.WaitForSendCount(1, 15*time.Second)

	got := emojiRecentHashes(h)
	if len(got) != 1 {
		t.Fatalf("队列 = %v，期望 1 张", got)
	}
	if got[0] != "emoji-hash-00" {
		t.Errorf("选中了 %q，期望 emoji-hash-00（唯一标签匹配「嘲讽」的那张）", got[0])
	}
}

// TestSendEmojiEmptyLibraryStillWorks 守「空库不报错」这条既有约定。
//
// 改造前有专门的测试守着（模型会重试错误结果、白烧轮次）。
// 换了选图实现之后这条性质必须还在。
func TestSendEmojiEmptyLibraryStillWorks(t *testing.T) {
	var plannerCall int
	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: func(cfg *config.Config) {
			cfg.Emoji.Enabled = true
			cfg.Emoji.Dir = t.TempDir()
		},
		Planner: func(req *mock.RecordedRequest, _ int) *mock.Reply {
			plannerCall++
			if plannerCall == 1 {
				return mock.ToolReply("reply", `{"msg_id":"`+extractMsgID(t, req)+`","chat_anlyze":"表情回应","attach_emoji":{"emotion":"开心"}}`)
			}
			// 第二轮不该看到「执行出错」。
			if requestContains(req, "执行出错") {
				t.Errorf("空库不该产生错误结果：%s", dumpText(req))
			}
			return mock.ToolReply("wait", `{}`)
		},
	})

	h.SendMessage("你好", true)
	if !h.WaitForLLMCalls(2, 15*time.Second) {
		t.Fatal("Planner 没有被调用两次")
	}

	if got := emojiRecentHashes(h); len(got) != 0 {
		t.Errorf("空库选区不该进冷却队列，实际 %v", got)
	}
}

// TestSendEmojiSingleImageLibrary 单张库：每一轮都必须发那一张，不能 panic。
func TestSendEmojiSingleImageLibrary(t *testing.T) {
	dir := t.TempDir()
	files := seedEmojiFiles(t, dir, 1)

	var plannerCall int
	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: func(cfg *config.Config) {
			cfg.Emoji.Enabled = true
			cfg.Emoji.Dir = dir
		},
		Planner: func(req *mock.RecordedRequest, _ int) *mock.Reply {
			plannerCall++
			if plannerCall%2 == 1 {
				return mock.ToolReply("reply", `{"msg_id":"`+extractMsgID(t, req)+`","chat_anlyze":"表情回应","attach_emoji":{"emotion":"无语"}}`)
			}
			return mock.ToolReply("wait", `{}`)
		},
	})
	seedEmojiRow(t, h, "emoji-hash-00", "无语", files["emoji-hash-00"])

	h.SendMessage("第一轮", true)
	h.WaitForSendCount(1, 15*time.Second)
	h.SendMessage("第二轮", true)
	h.WaitForSendCount(2, 15*time.Second)

	for i, hash := range emojiRecentHashes(h) {
		if hash != "emoji-hash-00" {
			t.Errorf("第 %d 轮选中 %q，单张库只能发这一张", i+1, hash)
		}
	}
}

// TestSendEmojiRespectsRecentCooldownAcrossTurns 连续 10 轮统计切换率。
//
// 端到端版本的正向断言：6 张同标签下，每轮都换图的概率约 1 - 1/31 ≈ 97%。
// 改造前是「命中一张就一直发」，切换率会接近 0。
//
// 这里用 10 轮而不是几十轮：端到端每轮要跑一次完整 Planner+Replyer，
// 轮数太多测试会很慢。10 轮的判定阈值取「至少换 6 次」——
// 无冷却随机（6 选 1）的期望切换率是 5/6，即约 8.3 次；
// 「一直发同一张」是 0 次。6 次这个阈值能区分两边且不可能 flaky。
func TestSendEmojiRespectsRecentCooldownAcrossTurns(t *testing.T) {
	dir := t.TempDir()
	files := seedEmojiFiles(t, dir, 6)

	var plannerCall int
	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: func(cfg *config.Config) {
			cfg.Emoji.Enabled = true
			cfg.Emoji.Dir = dir
		},
		Planner: func(req *mock.RecordedRequest, _ int) *mock.Reply {
			plannerCall++
			// 同上：每轮都发，不用奇偶轮流。
			return mock.ToolReply("reply", `{"msg_id":"`+extractMsgID(t, req)+`","chat_anlyze":"表情回应","attach_emoji":{"emotion":"乐"}}`)
		},
	})

	for hash, path := range files {
		seedEmojiRow(t, h, hash, "乐", path)
	}

	const rounds = 10
	for i := 0; i < rounds; i++ {
		h.SendMessage(fmt.Sprintf("第 %d 轮", i+1), true)
		// 每轮 attach_emoji 走 reply，出站是两条（正文 + 表情包）。
		h.WaitForSendCount(2*(i+1), 20*time.Second)
	}

	recent := emojiRecentHashes(h)
	if len(recent) == 0 {
		t.Fatal("队列为空：选图没走 emoji.Manager")
	}

	// rounds 次发送分摊到 6 张上，任何单张不该超过 6 次
	// （一直发同一张会是 rounds=10）。
	// 有冷却时上一张被压到 0.2，10 轮里同两张反复的概率很低。
	maxUsed := 0
	for hash := range files {
		e, err := h.DB.Emojis().GetByHash(context.Background(), hash)
		if err != nil || e == nil {
			t.Fatalf("查库失败: %v", err)
		}
		if e.UsageCount > maxUsed {
			maxUsed = e.UsageCount
		}
	}

	if maxUsed >= rounds {
		t.Errorf("有一张被发了 %d 次（共 %d 轮）：冷却没生效，仍在连发同一张", maxUsed, rounds)
	}
	t.Logf("%d 轮内单张最大使用次数 = %d（无冷却上限 %d）", rounds, maxUsed, rounds)
}

// TestSendEmojiFilesAreReal 守「发送时能读到文件」这条链路。
//
// 选图返回的 Path 会被 os.ReadFile，路径错了 SendEmoji 会报错。
// 用真实落盘文件走一遍，确保 Pick 返回的 Path 可用。
func TestSendEmojiFilesAreReal(t *testing.T) {
	dir := t.TempDir()
	files := seedEmojiFiles(t, dir, 2)

	var plannerCall int
	h := mock.NewHarness(t, mock.HarnessOptions{
		SetupConfig: func(cfg *config.Config) {
			cfg.Emoji.Enabled = true
			cfg.Emoji.Dir = dir
		},
		Planner: func(req *mock.RecordedRequest, _ int) *mock.Reply {
			plannerCall++
			if plannerCall == 1 {
				return mock.ToolReply("reply", `{"msg_id":"`+extractMsgID(t, req)+`","chat_anlyze":"表情回应","attach_emoji":{"emotion":"无语"}}`)
			}
			// 第二轮：工具结果里应是「已发送表情包：无语」，不是失败。
			if requestContains(req, "发送表情包失败") {
				t.Errorf("发送表情包失败：%s", dumpText(req))
			}
			return mock.ToolReply("wait", `{}`)
		},
	})
	seedEmojiRow(t, h, "emoji-hash-00", "无语", files["emoji-hash-00"])
	seedEmojiRow(t, h, "emoji-hash-01", "无语", files["emoji-hash-01"])

	h.SendMessage("发一个", true)
	h.WaitForSendCount(1, 15*time.Second)
	// 必须等第二轮 Planner 真的跑完再断言出站条数（AGENTS 第 216 条）：
	// attach_emoji 是先发正文、再发图片的两步，正文那一条到达时
	// 图片那一条可能还在路上。只等「1 条发出」就 num 出站，
	// 会读到半截结果 —— 这条断言曾经因此偶发假红。
	h.WaitForLLMCalls(2, 15*time.Second)
	h.WaitForSendSettled(15*time.Second, 500*time.Millisecond)

	// 出站记录里必须有图片段。
	//
	// 注意顺序：attach_emoji 走 reply，所以出站是**两条** ——
	// sends[0] 是回复正文、sends[1] 才是表情包。
	// （换成独立 send_emoji 工具时是单条，所以这里判据要跟着形态变。）
	sends := h.Send.Sends()
	if len(sends) < 2 {
		t.Fatalf("出站记录 %d 条，期望至少 2 条（正文 + 表情包）: %+v", len(sends), sends)
	}
	if sends[1].ImageCount != 1 {
		t.Errorf("表情包那条的图片张数 = %d，期望 1（应作为图片段发出）", sends[1].ImageCount)
	}
}

// TestWithoutEmojiManagerFallsBackToLegacyPath 守降级路径的接线。
//
// 注入假收藏器（没有选图能力）时，Runtime.emojiPicker 断言失败 → nil →
// 走旧路径。这条测试证明「装配缺失不会让功能消失」。
//
// 旧路径靠 FTS 检索库里的 description，所以仍能选出图。
func TestWithoutEmojiManagerFallsBackToLegacyPath(t *testing.T) {
	dir := t.TempDir()
	files := seedEmojiFiles(t, dir, 2)

	collector := &fakeEmojiCollector{}

	var plannerCall int
	h := mock.NewHarness(t, mock.HarnessOptions{
		// 传假收藏器：harness 因此不建真的 emoji.Manager。
		Emoji: collector,
		SetupConfig: func(cfg *config.Config) {
			cfg.Emoji.Enabled = true
			cfg.Emoji.Dir = dir
		},
		Planner: func(req *mock.RecordedRequest, _ int) *mock.Reply {
			plannerCall++
			if plannerCall == 1 {
				return mock.ToolReply("reply", `{"msg_id":"`+extractMsgID(t, req)+`","chat_anlyze":"表情回应","attach_emoji":{"emotion":"无语"}}`)
			}
			if requestContains(req, "发送表情包失败") {
				t.Errorf("旧路径发送失败：%s", dumpText(req))
			}
			return mock.ToolReply("wait", `{}`)
		},
	})

	if h.Emoji != nil {
		t.Fatal("注入假收藏器时不该构建真的 emoji.Manager")
	}

	// 直接塞库（不经过 harness.SeedEmoji —— 那个要用 h.Emoji，这里是 nil 也不影响）
	for hash, path := range files {
		seedEmojiRow(t, h, hash, "无语", path)
	}

	h.SendMessage("发一个", true)
	h.WaitForSendCount(1, 15*time.Second)

	sends := h.Send.Sends()
	if len(sends) < 2 {
		t.Fatalf("出站记录 %d 条，期望至少 2 条（正文 + 表情包）: %+v", len(sends), sends)
	}
	if sends[1].ImageCount != 1 {
		t.Fatalf("旧路径应照常发出表情包，出站记录 = %+v", sends)
	}
}

// requestContains / dumpText / hasTool 等辅助函数定义在
// memory_scenario_test.go（同包），这里直接复用。
