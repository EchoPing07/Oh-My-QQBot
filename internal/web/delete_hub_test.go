package web

// 删会话时「先把 runtime 摘掉，再删库」这条路径的回归测试。
//
// 为什么这个文件存在：internal/web/delete.go 里那段
//
//	if closer, ok := any(s.hub).(interface{ CloseSession(string) }); ok {
//	    closer.CloseSession(id)
//	}
//
// 曾经三年都不生效 —— 全仓库没有任何类型实现 CloseSession，类型断言恒为
// false，分支永远不执行，而且编译器和 vet 都不会报任何问题。
// 后果是「删掉的会话又冒出来了」：活着的 runtime 收到下一条消息时
// 会把已经删除的会话行 Upsert 回来。
//
// 这条路径只能靠「假 Hub 实现了 CloseSession，看断言是否命中」来守，
// 因为出问题的正是运行时的动态类型匹配。

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// closingHub 同时实现 web.Hub 与 CloseSession(string)。
//
// 生产里实现 CloseSession 的是 *router.Hub（摘除并关闭会话的 runtime）。
// 这里只需要记录「被调用了几次、参数是什么」，另外在 CloseSession 里
// 回查一次数据库，用于断言调用发生在删除之前。
type closingHub struct {
	db *store.DB

	mu    sync.Mutex
	ids   []string
	exist []bool // 每次 CloseSession 时该会话行是否还在库里
}

func (h *closingHub) ActiveCount() int { return 0 }

func (h *closingHub) Dispatch(_ *domain.Message, _, _, _ string) {}

// CloseSession 记录调用，并当场回查数据库。
//
// 为什么要在回调里回查而不是事后断言：事后只能证明「调用过」，
// 证明不了「在删除之前调用过」。顺序反了的话，runtime 会在会话已删的
// 状态下被关闭，它的收尾写入（消息落库、会话 Upsert）就会把刚删掉的
// 会话又写回来 —— 表现和完全没摘除一样。
func (h *closingHub) CloseSession(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	// 直接复用生产仓储，保证查的就是 handler 同一个库。
	sess, err := h.db.Sessions().Get(context.Background(), id)
	h.ids = append(h.ids, id)
	h.exist = append(h.exist, err == nil && sess != nil)
}

// snapshot 返回调用记录，避免断言时与 handler 协程抢锁。
func (h *closingHub) snapshot() ([]string, []bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ids := append([]string(nil), h.ids...)
	exist := append([]bool(nil), h.exist...)
	return ids, exist
}

// hubWithoutClose 只实现 Hub，没有 CloseSession。
//
// 用来守「没有实现方时类型断言静默为 false，但删除必须照常成功」：
// 断言失败不该影响删除本身，否则换个 Hub 实现就会删不掉会话。
type hubWithoutClose struct{}

func (h *hubWithoutClose) ActiveCount() int { return 0 }

func (h *hubWithoutClose) Dispatch(_ *domain.Message, _, _, _ string) {}

// TestDeleteSessionClosesRuntime 守「删会话时 CloseSession 真的被调用」。
func TestDeleteSessionClosesRuntime(t *testing.T) {
	h := &closingHub{}
	env := newTestEnv(t, envOptions{hub: h})
	h.db = env.db
	env.loginOK()

	seedSession(t, env.db, "s1")

	resp, body := env.do(http.MethodDelete, "/api/sessions/delete?id=s1", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d（期望 200），body=%s", resp.StatusCode, body)
	}

	ids, exist := h.snapshot()
	if len(ids) != 1 {
		t.Fatalf("CloseSession 被调用 %d 次（期望恰好 1 次），参数=%v", len(ids), ids)
	}
	if ids[0] != "s1" {
		t.Errorf("CloseSession 参数 = %q，期望 \"s1\"", ids[0])
	}

	// 顺序断言：CloseSession 执行的那一刻，会话行必须还在。
	// 若哪天实现被改成「先删库再摘 runtime」，这里立刻变红。
	if !exist[0] {
		t.Error("CloseSession 被调用时会话行已经不在库里：摘 runtime 必须在删库之前")
	}
}

// TestDeleteMessagesClosesRuntime 守「清空某个会话的消息时也要摘 runtime」。
//
// 为什么这条必须单独测：`DELETE /api/messages?session_id=` 以前只删库行、
// 不碰运行时，于是「清空消息」之后那个会话的 runtime 仍带着旧 history，
// 下一条消息进来模型照样能看见刚被删掉的对话 —— 用户眼里就是
// 「删了它还记得」，而且整个过程没有任何报错或日志。
//
// 对齐参考实现：清上下文 = 淘汰 runtime（heartflow_manager.py:177-189）。
func TestDeleteMessagesClosesRuntime(t *testing.T) {
	h := &closingHub{}
	env := newTestEnv(t, envOptions{hub: h})
	h.db = env.db
	env.loginOK()

	seedSession(t, env.db, "s1")
	seedMessage(t, env.db, "s1", "m1", "你好", time.Now())

	resp, body := env.do(http.MethodDelete, "/api/messages/delete?session_id=s1", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d（期望 200），body=%s", resp.StatusCode, body)
	}

	ids, _ := h.snapshot()
	if len(ids) != 1 || ids[0] != "s1" {
		t.Fatalf("CloseSession 调用 = %v，期望恰好 [s1]", ids)
	}
}

// TestDeleteAllMessagesClosesAllRuntimes 守「清空全库时逐个摘掉各会话的 runtime」。
func TestDeleteAllMessagesClosesAllRuntimes(t *testing.T) {
	h := &closingHub{}
	env := newTestEnv(t, envOptions{hub: h})
	h.db = env.db
	env.loginOK()

	seedSession(t, env.db, "s1")
	seedSession(t, env.db, "s2")

	resp, body := env.do(http.MethodDelete, "/api/messages/delete?all=1", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d（期望 200），body=%s", resp.StatusCode, body)
	}

	ids, _ := h.snapshot()
	got := map[string]bool{}
	for _, id := range ids {
		got[id] = true
	}
	for _, want := range []string{"s1", "s2"} {
		if !got[want] {
			t.Errorf("会话 %s 的运行时没有被摘掉，实际摘除 %v", want, ids)
		}
	}
}

// TestDeleteSessionWithoutCloseSessionStillDeletes 守「Hub 没有 CloseSession 时删除照常」。
// 这条路径曾经彻底失效三年：类型断言在无实现方时静默为 false，
// 既不报错也没有日志。所以必须有测试守着 —— 它既要证明断言为 false 时
// 不 panic、返回 200，也要证明会话行真的被删掉。
func TestDeleteSessionWithoutCloseSessionStillDeletes(t *testing.T) {
	env := newTestEnv(t, envOptions{hub: &hubWithoutClose{}})
	env.loginOK()
	ctx := context.Background()

	seedSession(t, env.db, "s1")

	resp, body := env.do(http.MethodDelete, "/api/sessions/delete?id=s1", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d（期望 200），body=%s", resp.StatusCode, body)
	}

	// Sessions().Get 对不存在的行返回 (nil, nil)，用 Delete 的
	// ErrNotFound 作为「行真的没了」的强断言（明确走错误分支）。
	sess, err := env.db.Sessions().Get(ctx, "s1")
	if err != nil {
		t.Fatalf("查会话失败: %v", err)
	}
	if sess != nil {
		t.Fatalf("会话行还在库里：%+v", sess)
	}
	if err := env.db.Sessions().Delete(ctx, "s1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("再删一次应返回 ErrNotFound，实际 %v", err)
	}
}
