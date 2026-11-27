package llm

// 这个文件专测「哪些错误值得重试」。
//
// 缺陷形态（报告 §2.1）：以前 client.go:168-184 只要 err != nil 就重试到
// max_retry，于是一个配错 key 的服务商会被白打 max_retry 次、白计费 max_retry 次，
// 而正确答案在第一次 401 里就已经给出了。
// 参考实现 utils_model.py:1201-1253 只对 429 / 5xx 重试，其余 4xx 立刻切模型。

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
)

// TestClassifyError 表驱动覆盖全部分类分支。
func TestClassifyError(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		want   bool
	}{
		{name: "无错误不重试", err: nil, want: false},

		// 可重试的 HTTP 状态（参考 :1201）。
		{name: "429 重试", err: &StatusError{StatusCode: 429}, status: 429, want: true},
		{name: "500 重试", err: &StatusError{StatusCode: 500}, status: 500, want: true},
		{name: "502 重试", err: &StatusError{StatusCode: 502}, status: 502, want: true},
		{name: "503 重试", err: &StatusError{StatusCode: 503}, status: 503, want: true},

		// 硬错误：请求或凭据本身有问题，重发一百次也是同一个答案。
		{name: "400 不重试", err: &StatusError{StatusCode: 400}, status: 400, want: false},
		{name: "401 不重试", err: &StatusError{StatusCode: 401}, status: 401, want: false},
		{name: "403 不重试", err: &StatusError{StatusCode: 403}, status: 403, want: false},
		{name: "404 不重试", err: &StatusError{StatusCode: 404}, status: 404, want: false},
		{name: "413 不重试", err: &StatusError{StatusCode: 413}, status: 413, want: false},
		{name: "422 不重试", err: &StatusError{StatusCode: 422}, status: 422, want: false},

		// 只给状态码、err 本身不带 StatusError 的情况（probe 与 mock 会这么传）。
		{name: "仅状态码 500", err: errors.New("x"), status: 500, want: true},
		{name: "仅状态码 404", err: errors.New("x"), status: 404, want: false},

		// 语义类错误。
		{name: "空响应重试", err: fmt.Errorf("%w: x", ErrEmptyResponse), want: true},
		{name: "半截流重试", err: fmt.Errorf("%w: x", ErrTruncatedStream), want: true},
		{name: "解析失败重试", err: fmt.Errorf("%w: x", ErrParse), want: true},
		{name: "服务端 body 报错重试", err: fmt.Errorf("%w: x", ErrNotOK), want: true},

		// 不应该重试的两类特殊错误。
		{name: "打断不重试", err: ErrAborted, want: false},
		{name: "超时不重试", err: fmt.Errorf("%w（超过 1s）", ErrTimeout), want: false},

		// 网络层。
		{name: "EOF 重试", err: io.EOF, want: true},
		{name: "连接重置重试", err: syscall.ECONNRESET, want: true},
		{name: "连接被拒重试", err: syscall.ECONNREFUSED, want: true},
		{name: "包装过的网络错误重试", err: fmt.Errorf("发送请求: %w", syscall.ECONNRESET), want: true},

		// 其余不认识的错误（配置错误等）。
		{name: "未知错误不重试", err: errors.New("随便一个错误"), want: false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := classifyError(c.err, c.status); got != c.want {
				t.Errorf("classifyError(%v, %d) = %v，期望 %v", c.err, c.status, got, c.want)
			}
		})
	}
}

// TestStatusErrorIsErrNotOK 守错误链：既有状态码，又能用哨兵判定。
func TestStatusErrorIsErrNotOK(t *testing.T) {
	err := &StatusError{StatusCode: 401, Body: "invalid key"}
	if !errors.Is(err, ErrNotOK) {
		t.Fatal("StatusError 应能被 errors.Is(err, ErrNotOK) 命中")
	}
	if statusCodeOf(err) != 401 {
		t.Errorf("状态码 = %d，期望 401", statusCodeOf(err))
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("错误信息应带状态码，实际 %q", err.Error())
	}
}

// TestRetryHardErrorStopsImmediately 守：401 只发一次请求。
//
// 这是 §2.1 的核心断言。MaxRetry 配 3，服务端恒回 401，
// 断言请求数 == 1 —— 如果分类失效，这里会是 3。
func TestRetryHardErrorStopsImmediately(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
	}))
	defer srv.Close()

	c, cfg := newTestClient(t, srv.URL)
	cfg.LLM.Providers[0].MaxRetry = 3
	cfg.LLM.Providers[0].RetryInterval = 1 // 想重试也得等 1 秒，正好也能验「没重试」

	start := time.Now()
	_, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("401 不能当成功")
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("请求次数 = %d，期望 1（4xx 不该重试）", got)
	}
	if elapsed > 900*time.Millisecond {
		t.Errorf("耗时 %v，说明真的等过重试间隔", elapsed)
	}
	if !errors.Is(err, ErrNotOK) {
		t.Errorf("错误 = %v，期望 ErrNotOK", err)
	}
	if statusCodeOf(err) != 401 {
		t.Errorf("错误里应保留状态码 401，实际 %d", statusCodeOf(err))
	}
}

// TestRetryServerErrorRetriesUntilExhausted 守：5xx 会按 max_retry 重试满。
func TestRetryServerErrorRetriesUntilExhausted(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	defer srv.Close()

	c, cfg := newTestClient(t, srv.URL)
	cfg.LLM.Providers[0].MaxRetry = 3
	// RetryInterval 留 0 → 默认 4 秒，测试等不起，显式压到 1 秒以内。
	cfg.LLM.Providers[0].RetryInterval = 1

	if _, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Messages: []Message{{Role: "user", Content: "你好"}},
	}); err == nil {
		t.Fatal("5xx 用尽重试后应当失败")
	}
	if got := hits.Load(); got != 3 {
		t.Errorf("请求次数 = %d，期望 3（5xx 应重试满 max_retry）", got)
	}
}

// TestRetryEmptyResponseRetries 守：空响应算可重试错误（参考 :1116）。
func TestRetryEmptyResponseRetries(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			// 第一次：200 但没有正文、没有推理、没有工具调用。
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":""},"finish_reason":"length"}]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"这次有正文"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	c, cfg := newTestClient(t, srv.URL)
	cfg.LLM.Providers[0].MaxRetry = 2
	cfg.LLM.Providers[0].RetryInterval = 1

	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("第二次应该成功: %v", err)
	}
	if resp.Content != "这次有正文" {
		t.Errorf("正文 = %q", resp.Content)
	}
	if got := hits.Load(); got != 2 {
		t.Errorf("请求次数 = %d，期望 2", got)
	}
}

// TestEmptyResponseErrorCarriesDiagnostics 守错误信息带 finish_reason 与推理长度。
//
// AGENTS.md 第 2 条那个「推理模型吃满 max_tokens、正文为空」的根因
// 全靠这两个数字暴露；只报一句「空响应」等于没报。
func TestEmptyResponseErrorCarriesDiagnostics(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{
			"content":"",
			"reasoning_content":"这是一个很长很长的思考过程，被 max_tokens 掐断了"
		},"finish_reason":"length"}]}`))
	}))
	defer srv.Close()

	c, _ := newTestClient(t, srv.URL)

	// 正文空但有 reasoning：按参考口径不算空响应（推理也是产出）。
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("只有推理没有正文不应报错: %v", err)
	}
	if resp.Content != "" {
		t.Errorf("正文应为空，实际 %q", resp.Content)
	}
	if resp.Reasoning == "" {
		t.Error("推理内容不应为空")
	}

	// 真的空（无正文、无推理、无工具）才报错，且信息必须带诊断字段。
	errResp := &Response{FinishReason: "length"}
	err = emptyResponseErr(errResp, false)
	if err == nil {
		t.Fatal("三者全空应当是错误")
	}
	for _, want := range []string{"length", "正文 0 字符", "reasoning_content 0 字符"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误信息缺少 %q，实际: %v", want, err)
		}
	}
}
