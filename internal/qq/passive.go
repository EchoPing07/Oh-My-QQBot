package qq

import (
	"sync"
	"time"
)

// 被动回复窗口。
//
// QQ 官方限制：在收到一条入站消息后的一段时间内，可以用 msg_id + msg_seq
// 回复若干条消息，不消耗主动消息额度。超出窗口或次数后必须走主动消息。
//
// 数字与参考实现逐字一致（plugin.py:48）：
//
//	REPLY_LIMITS = {"group": (300, 5), "private": (3600, 4)}
//
// 即群聊 300 秒内最多 5 条、私聊 3600 秒内最多 4 条。
const (
	groupReplyTTL     = 300 * time.Second
	groupReplyLimit   = 5
	privateReplyTTL   = 3600 * time.Second
	privateReplyLimit = 4
)

// replyLimits 返回某个场景的 (有效期, 条数上限)。
//
// 抽成函数而不是在两处各写一遍三元判断：两处口径一旦不一致，
// 表现是「窗口内能占的条数与清理时机对不上」，不报错、极难发现。
func replyLimits(scene string) (ttl time.Duration, limit int) {
	if scene == "group" {
		return groupReplyTTL, groupReplyLimit
	}
	return privateReplyTTL, privateReplyLimit
}

// windowKey 是一次入站事件所属的聊天目标。
//
// 用结构体而不是拼接字符串：清理过期条目时要按 key 里的场景取 TTL，
// 拼接后得反解字符串，一个带 ":" 的 target 就会解析错。
type windowKey struct {
	scene  string
	target string
}

// passiveWindow 记录某个聊天目标下、按入站消息 ID 索引的被动回复窗口。
type passiveWindow struct {
	// entries 的键是入站消息 ID：每条入站消息各自有自己的窗口与序号。
	entries map[string]*passiveEntry
}

type passiveEntry struct {
	receivedAt time.Time
	used       int
}

// passiveTracker 管理所有聊天目标的被动回复窗口。
//
// 对应参考实现 plugin.py 的 self._replies（Dict[(scene, target, msg_id)]
// -> (received_at, used)），这里按 (scene, target) 分了一层，
// 语义完全等价。
type passiveTracker struct {
	mu      sync.Mutex
	windows map[windowKey]*passiveWindow
}

func newPassiveTracker() *passiveTracker {
	return &passiveTracker{windows: make(map[windowKey]*passiveWindow)}
}

// RecordInbound 记录一条入站消息，开启被动回复窗口。
//
// 对齐参考实现 plugin.py:1112-1113：
//
//	inserted = key not in self._replies
//	self._replies.setdefault(key, (float(message["timestamp"]), 0))
//
// **重复收到同一个消息 ID 不会重置已用序号**（setdefault 语义）。
// 用赋值会把 used 清回 0，等于把额度悄悄翻倍 —— 平台侧仍然按它自己的
// 计数判定，于是我们以为还能发、实际已经被拒。
//
// 唯一有意的偏离：参考实现记的是 `message["timestamp"]`（平台时间戳），
// 我们记调用方传进来的本机接收时刻。原因见 codec.go 里 ReceivedAt 的说明 ——
// QQ 服务端时间比本机晚约 96 秒。窗口的两端（这里记、Claim 里比）
// 都用同一个时钟，所以判定完全自洽；换成平台时间反而会让窗口
// 从「收到后 300 秒」变成「收到后 396 秒」。
func (t *passiveTracker) RecordInbound(scene, target, messageID string, at time.Time) {
	if messageID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	k := windowKey{scene: scene, target: target}
	w, ok := t.windows[k]
	if !ok {
		w = &passiveWindow{entries: make(map[string]*passiveEntry)}
		t.windows[k] = w
	}
	if _, exists := w.entries[messageID]; !exists {
		w.entries[messageID] = &passiveEntry{receivedAt: at}
	}

	// 顺手清掉全部过期条目，避免 map 无限增长。
	//
	// 参考实现也是在每次入站时清全表（plugin.py:1107-1111），
	// 而不是只清当前 target —— 只清当前 target 的话，
	// 一个换过的群/用户永远不会被清理。
	t.pruneLocked(at)
}

// Claim 为一次发送占用一个被动回复序号。
//
// 返回的 msgID 与 seq 直接塞进请求体；ok=false 表示没有可用的被动凭证，
// 调用方应改用主动消息（带独立递增的 msg_seq）。
//
// 与参考实现 plugin.py:2035-2055 的 _claim_passive_fields 逐条对齐：
//
//   - **只使用宿主明确传入的回复锚点**（replyTo），replyTo 为空直接返回失败；
//   - replyTo 必须在窗口里（即确实收到过这条入站消息），否则失败；
//   - 窗口过期（now-receivedAt >= ttl）或序号用尽（used >= limit）失败；
//   - 序号 = used + 1，占用后立即回写，发过就不再复用
//     （HTTP 超时无法证明平台未接受，参考实现同样如此，plugin.py:2052）。
//
// 这里曾经有一个「replyTo 为空时借用该目标最近一条入站消息」的分支 ——
// 那是我们自己发明的，参考实现没有（`if not reply_to: return {}`）。
// 借来的额度属于另一条消息，平台侧可能直接拒绝，也可能按消息去重，
// 于是表现为「有时发得出去、有时发不出去」。
func (t *passiveTracker) Claim(scene, target, replyTo string) (msgID string, seq int, ok bool) {
	if replyTo == "" {
		return "", 0, false
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	w, exists := t.windows[windowKey{scene: scene, target: target}]
	if !exists {
		return "", 0, false
	}
	entry, exists := w.entries[replyTo]
	if !exists {
		return "", 0, false
	}

	ttl, limit := replyLimits(scene)
	if time.Since(entry.receivedAt) >= ttl || entry.used >= limit {
		return "", 0, false
	}

	entry.used++
	return replyTo, entry.used, true
}

// pruneLocked 清理全部过期条目；清空的窗口一并删掉。
func (t *passiveTracker) pruneLocked(now time.Time) {
	for k, w := range t.windows {
		ttl, _ := replyLimits(k.scene)
		for id, e := range w.entries {
			if now.Sub(e.receivedAt) >= ttl {
				delete(w.entries, id)
			}
		}
		if len(w.entries) == 0 {
			delete(t.windows, k)
		}
	}
}
