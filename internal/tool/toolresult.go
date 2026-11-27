package tool

// 工具原始结果的会话级暂存。
//
// 对应参考实现 `src/maisaka/tool_result_store.py`（约 80 行）。
//
// # 解决什么问题
//
// 超长工具结果（记忆检索、联网搜索）如果整段写进 Planner 历史，
// 一条就能吃掉几千 token；而模型多数时候只需要其中的结论。
// 参考的做法是：**只把预览写进历史**，原文暂存在这里，
// 模型需要细节时用 `read_tool_result` 按编号分段取回。
//
// # 与参考一致的三条设计
//
//  1. **只存内存**：进程重启即清空。原文在数据库里有（记忆）或能重新取（搜索），
//     为此落一张表不值得 —— 而落表后会引入「过期清理」这套新问题。
//  2. **每会话独立编号**：`r1`、`r2`… 按会话各自递增。全局编号会让
//     模型看到别的会话的编号却读不到（因为按会话隔离），那是纯粹的困惑。
//  3. **每会话最多 20 条**：超出丢最早的（LRU）。不设上限就是内存泄漏 ——
//     一个活跃群跑一天能攒几千条几 KB 的结果。
//
// # 一条我们加的保护
//
// 单个结果的原文长度也设上限（`maxStoredContentChars`）。参考没设，
// 因为它只暂存「已被整理过的」结果；而我们没有子代理整理那一步，
// 暂存的就是原始全文，不设上限时一条大搜索结果能占几十 MB。

import (
	"strconv"
	"sync"
)

const (
	// maxStoredResultsPerSession 是每个会话最多暂存多少条原始结果。
	// 对齐参考 `MAX_STORED_RESULTS_PER_SESSION = 20`。
	maxStoredResultsPerSession = 20
	// maxStoredContentChars 是单条原始结果的长度上限（按 rune）。
	//
	// 参考没有这一条（它的暂存对象是「已整理过的结论」，天然短）。
	// 我们暂存的是原始全文，不封顶时一条大搜索结果能占几十 MB ——
	// 而内存里的东西不会有任何告警，只有进程被 OOM 杀掉时才暴露。
	maxStoredContentChars = 64 * 1024
)

// StoredToolResult 是一条暂存的工具原始结果。
//
// 对应参考 `StoredToolResult`。少了 `created_at`：它的唯一用途是
// 人工排查「这条是什么时候的」，而 LRU 淘汰只看插入顺序，
// 时间戳对逻辑零影响 —— 存一个没人读的字段就是第 56 条那类死字段。
type StoredToolResult struct {
	// ResultID 是在该会话内唯一的短编号（`r1`、`r2`…）。
	ResultID string
	// ToolName 是产生这条结果的工具名（回执里给模型看）。
	ToolName string
	// Content 是原始全文（已按 maxStoredContentChars 截断）。
	Content string
}

// ToolResultStore 按会话分组暂存工具原始结果。
//
// 并发安全：工具执行在不同会话的 goroutine 里并行，
// 而计划器请求又会并发读 —— 不加锁就是数据竞争（第 68 条同款）。
type ToolResultStore struct {
	mu sync.Mutex
	// bySession 是 sessionID → (resultID → 结果)，按插入顺序淘汰。
	bySession map[string]*resultRing
	// nextIndex 是 sessionID → 下一个编号。
	nextIndex map[string]int
}

// resultRing 是一个会话里的结果集合，保持插入顺序以便 LRU 淘汰。
type resultRing struct {
	order []string
	items map[string]*StoredToolResult
}

// NewToolResultStore 创建暂存区。
func NewToolResultStore() *ToolResultStore {
	return &ToolResultStore{
		bySession: map[string]*resultRing{},
		nextIndex: map[string]int{},
	}
}

// Save 暂存一条原始结果，返回该会话内的短编号。
//
// 空会话 ID 返回空串：没有会话就无处归属，而这个方法的调用方
// （记忆检索、长结果整理）都在有会话的路径上 —— 返回空串让调用方
// 能判「这次没暂存」，而不是写进一个叫 "" 的桶里、被所有会话共享。
func (s *ToolResultStore) Save(sessionID, toolName, content string) string {
	if s == nil || sessionID == "" || content == "" {
		return ""
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	ring := s.bySession[sessionID]
	if ring == nil {
		ring = &resultRing{items: map[string]*StoredToolResult{}}
		s.bySession[sessionID] = ring
	}

	s.nextIndex[sessionID]++
	id := "r" + itoa(s.nextIndex[sessionID])

	ring.items[id] = &StoredToolResult{
		ResultID: id,
		ToolName: toolName,
		Content:  clipRunes(content, maxStoredContentChars),
	}
	ring.order = append(ring.order, id)

	// LRU：超出上限时丢最早的。
	for len(ring.order) > maxStoredResultsPerSession {
		oldest := ring.order[0]
		ring.order = ring.order[1:]
		delete(ring.items, oldest)
	}
	return id
}

// Get 按编号取回原始结果；已淘汰或不存在时 ok=false。
func (s *ToolResultStore) Get(sessionID, resultID string) (*StoredToolResult, bool) {
	if s == nil || sessionID == "" || resultID == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	ring := s.bySession[sessionID]
	if ring == nil {
		return nil, false
	}
	r, ok := ring.items[resultID]
	return r, ok
}

// Count 返回某会话当前暂存的条数（测试与排查用）。
func (s *ToolResultStore) Count(sessionID string) int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ring := s.bySession[sessionID]; ring != nil {
		return len(ring.items)
	}
	return 0
}


// itoa 是 strconv.Itoa 的薄包装，让编号拼接处读起来短一点。
func itoa(n int) string { return strconv.Itoa(n) }