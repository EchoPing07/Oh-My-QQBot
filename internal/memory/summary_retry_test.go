package memory

// 摘要失败重试的测试。
//
// 对应参考 `maisaka/context/compaction.py:262-278`：首次失败后追加
// 禁止工具调用的指令，再试一次。
//
// 这条逻辑错了不报错：不重试时的现象是「偶尔漏掉一段记忆」，
// 而那是极难归因的一类缺陷 —— 用户只会觉得「它忘了我们说过的话」。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// retryServer 是一个按调用序号返回不同内容的假 LLM 服务端。
//
// 同时记录每次请求的 messages，供断言「重试时追加了指令」。
type retryServer struct {
	mu       sync.Mutex
	calls    int
	requests []string // 每次请求的 messages 拼成的文本
	replies  []retryReply
}

type retryReply struct {
	content string
	// status 为 0 时按 200 处理。
	status int
}

func newRetryServer(t *testing.T, replies []retryReply) (*retryServer, *httptest.Server) {
	t.Helper()
	rs := &retryServer{replies: replies}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		var joined strings.Builder
		for _, m := range body.Messages {
			joined.WriteString(m.Content)
			joined.WriteString("\n")
		}

		rs.mu.Lock()
		idx := rs.calls
		rs.calls++
		rs.requests = append(rs.requests, joined.String())
		rs.mu.Unlock()

		if idx >= len(rs.replies) {
			idx = len(rs.replies) - 1
		}
		reply := rs.replies[idx]
		if reply.status != 0 && reply.status != http.StatusOK {
			w.WriteHeader(reply.status)
			_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": reply.content}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 10, "total_tokens": 20},
		})
	}))
	t.Cleanup(srv.Close)
	return rs, srv
}

func (rs *retryServer) callCount() int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.calls
}

func (rs *retryServer) requestAt(i int) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if i < len(rs.requests) {
		return rs.requests[i]
	}
	return ""
}

// validSummaryJSON 是能通过 ParseSummaryResponse 的摘要。
const validSummaryJSON = `{"summary":"他们在讨论周末去哪吃饭","recall_cues":["周末计划"]}`

// retryHarness 用给定的假服务端构造摘要器。
func retryHarness(t *testing.T, srvURL string) *Summarizer {
	t.Helper()
	db, cfg := openProfileTestDB(t)
	cfg.Memory.Enabled = true
	cfg.Memory.SummaryEnabled = true
	cfg.Memory.SummaryMinMessages = 3
	cfg.Memory.SummaryMaxInputChars = 16000
	return NewSummarizer(config.Wrap(cfg), buildLLMClient(cfg, srvURL), db, nil)
}

// sampleMessages 造一批够触发摘要的消息。
//
// 用 Segments 而不是只填 PlainText：摘要侧按段渲染，
// 只填 PlainText 的话模型看到的是空的对话资料。
func sampleMessages(t *testing.T, min int) []*domain.Message {
	t.Helper()
	n := min + 3
	out := make([]*domain.Message, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, &domain.Message{
			ID:         "m" + itoa(int64(i)),
			SessionID:  "s1",
			UserID:     "u1",
			UserName:   "小明",
			Segments:   []domain.Segment{domain.Text("我们周末去吃火锅吧")},
			PlainText:  "我们周末去吃火锅吧",
			ReceivedAt: time.Unix(1700000000+int64(i), 0),
		})
	}
	return out
}

// TestSummarizeRetriesOnceOnParseFailure 守「首次解析失败会重试」。
func TestSummarizeRetriesOnceOnParseFailure(t *testing.T) {
	rs, srv := newRetryServer(t, []retryReply{
		{content: "我先回复一下：好的！"}, // 不是 JSON → 首次失败
		{content: validSummaryJSON},  // 重试成功
	})
	s := retryHarness(t, srv.URL)

	got, err := s.Summarize(t.Context(), "s1", "g1", sampleMessages(t, 3))
	if err != nil {
		t.Fatalf("重试后应成功，实际 %v", err)
	}
	if got == nil {
		t.Fatal("应生成回想")
	}
	if n := rs.callCount(); n != 2 {
		t.Errorf("调用次数 = %d，期望 2（首次 + 重试一次）", n)
	}
}

// TestSummarizeRetryAppendsInstruction 守「重试时追加了禁止工具调用的指令」。
//
// 这是重试真正起作用的原因：摘要失败最常见的原因是模型以为自己还在聊天、
// 去调 reply/wait 了，于是正文为空。
func TestSummarizeRetryAppendsInstruction(t *testing.T) {
	rs, srv := newRetryServer(t, []retryReply{
		{content: "不是 JSON"},
		{content: validSummaryJSON},
	})
	s := retryHarness(t, srv.URL)

	if _, err := s.Summarize(t.Context(), "s1", "g1", sampleMessages(t, 3)); err != nil {
		t.Fatalf("失败: %v", err)
	}

	if rs.callCount() < 2 {
		t.Fatalf("请求数 = %d，期望 2", rs.callCount())
	}
	// 首次请求不该带那句指令。
	if strings.Contains(rs.requestAt(0), "禁止调用任何工具") {
		t.Error("首次请求不该带重试指令")
	}
	// 重试请求必须带。
	retry := rs.requestAt(1)
	if !strings.Contains(retry, "禁止调用任何工具") {
		t.Errorf("重试请求应带禁止工具调用的指令，实际：%s", headStr(retry, 300))
	}
	if !strings.Contains(retry, "不要执行或继续此前 Planner 的动作流程") {
		t.Error("重试指令应含「不要继续 Planner 动作流程」（堵工具循环）")
	}
	// 原始对话资料必须完整保留（不能只发那一句指令）。
	if !strings.Contains(retry, "周末去吃火锅") {
		t.Error("重试时丢了原始对话资料")
	}
}

// TestSummarizeOnlyRetriesOnce 守「只重试一次」。
//
// 第二次还失败说明这个模型产不出合法 JSON；继续重试只是把
// 同一次失败重复三遍，每次都要花 token 与时间。
func TestSummarizeOnlyRetriesOnce(t *testing.T) {
	rs, srv := newRetryServer(t, []retryReply{
		{content: "第一次不是 JSON"},
		{content: "第二次也不是 JSON"},
		{content: validSummaryJSON}, // 若实现错误地重试多次，会用到这个
	})
	s := retryHarness(t, srv.URL)

	if _, err := s.Summarize(t.Context(), "s1", "g1", sampleMessages(t, 3)); err == nil {
		t.Fatal("两次都失败时应报错")
	}
	if n := rs.callCount(); n != 2 {
		t.Errorf("调用次数 = %d，期望恰好 2（不该重试第三次）", n)
	}
}

// TestSummarizeNoRetryOnRequestError 守「请求本身失败时不重试」。
//
// 与解析失败不同：请求失败（超时、鉴权、5xx）重试一次通常也是同样结果，
// 而它额外消耗一次超时等待 —— 在上下文压缩这种「占着锁跑」的路径上
// 会把整轮思考拖得更久。
func TestSummarizeNoRetryOnRequestError(t *testing.T) {
	rs, srv := newRetryServer(t, []retryReply{
		{status: http.StatusInternalServerError},
	})
	s := retryHarness(t, srv.URL)

	if _, err := s.Summarize(t.Context(), "s1", "g1", sampleMessages(t, 3)); err == nil {
		t.Fatal("应报错")
	}
	if n := rs.callCount(); n != 1 {
		t.Errorf("调用次数 = %d，期望 1（请求失败不重试）", n)
	}
}

// TestSummarizeNoRetryOnSuccess 守「首次成功不重试」。
func TestSummarizeNoRetryOnSuccess(t *testing.T) {
	rs, srv := newRetryServer(t, []retryReply{{content: validSummaryJSON}})
	s := retryHarness(t, srv.URL)

	if _, err := s.Summarize(t.Context(), "s1", "g1", sampleMessages(t, 3)); err != nil {
		t.Fatalf("失败: %v", err)
	}
	if n := rs.callCount(); n != 1 {
		t.Errorf("调用次数 = %d，期望 1", n)
	}
}

// TestCompactionRetryInstructionVerbatim 守指令文本逐字对齐参考。
//
// 每一句都堵一个具体失败模式，改一个字都可能让某条失效。
func TestCompactionRetryInstructionVerbatim(t *testing.T) {
	mustContain := []string{
		"上一次未能生成可用的对话摘要",
		"这是摘要任务，禁止调用任何工具，包括 reply、wait 或其他工具",
		"不要执行或继续此前 Planner 的动作流程",
		"直接输出合法的摘要 JSON 对象，不加代码块、分析或解释",
		"使用 topics、background、progress、pending、agreements 五个分类，值均为字符串数组",
		"没有内容的分类使用空数组",
		"保留仍有用的实际对话信息，不要返回空摘要",
	}
	for _, want := range mustContain {
		if !strings.Contains(CompactionRetryInstruction, want) {
			t.Errorf("指令缺少这一段：%q", want)
		}
	}
}

// ============ 辅助 ============

// headStr 取前 n 个字符。
func headStr(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}