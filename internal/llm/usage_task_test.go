package llm

// 用量口径与任务槽的 llm 侧测试（报告 §2.10 / §2.11）。
//
// llm 层能做的两件事：
//  1. Usage 把缓存命中/未命中、是否上报都填出来（下游 app/store 才有东西落库）
//  2. Response 带上 SessionID 与 Failed，作为「失败调用也要统计」的载体
// app.go / store 侧的接线不在本包（见回复里的接线说明）。

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
)

// TestUsageParsesOpenAICachedTokens 守 OpenAI 官方字段名。
func TestUsageParsesOpenAICachedTokens(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1000,"completion_tokens":20,"total_tokens":1020,
			"prompt_tokens_details":{"cached_tokens":600}}}`))
	}))
	defer srv.Close()

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	u := resp.Usage
	if u.CacheHitTokens != 600 {
		t.Errorf("命中 = %d，期望 600", u.CacheHitTokens)
	}
	if u.CacheMissTokens != 400 {
		t.Errorf("未命中 = %d，期望 400（按 prompt - hit 反推）", u.CacheMissTokens)
	}
	if !u.CacheReported {
		t.Error("应标记为「服务商上报了缓存用量」")
	}
	// 旧字段保持等价，避免已有消费方读到 0。
	if u.CachedTokens != 600 {
		t.Errorf("CachedTokens = %d，期望与命中数一致", u.CachedTokens)
	}
}

// TestUsageParsesDeepSeekCacheFields 守 DeepSeek 系字段名。
func TestUsageParsesDeepSeekCacheFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":900,"completion_tokens":10,"total_tokens":910,
			"prompt_cache_hit_tokens":800,"prompt_cache_miss_tokens":100}}`))
	}))
	defer srv.Close()

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if resp.Usage.CacheHitTokens != 800 || resp.Usage.CacheMissTokens != 100 {
		t.Errorf("命中/未命中 = %d/%d，期望 800/100",
			resp.Usage.CacheHitTokens, resp.Usage.CacheMissTokens)
	}
}

// TestUsageCacheNotReported 守「服务商没报缓存」与「缓存没命中」要能区分。
func TestUsageCacheNotReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":500,"completion_tokens":10,"total_tokens":510}}`))
	}))
	defer srv.Close()

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if resp.Usage.CacheReported {
		t.Error("服务商没给缓存字段时不该标记为已上报")
	}
	if resp.Usage.CacheMissTokens != 0 {
		t.Errorf("没上报时未命中应为 0（不猜），实际 %d", resp.Usage.CacheMissTokens)
	}
}

// TestResponseCarriesSessionID 守 SessionID 透传（按会话拆分成本的前提）。
func TestResponseCarriesSessionID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer srv.Close()

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		SessionID: "qq:group:123",
		Messages:  []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if resp.SessionID != "qq:group:123" {
		t.Errorf("SessionID = %q", resp.SessionID)
	}
}

// TestHandlerReceivesFailedResponse 守：失败调用也要触发回调并带 Failed 标记。
//
// 参考 model_task_usage_service.py:24-82 是「成功与失败同口径」，
// 而我们以前失败时 resp 恒为 nil，app/usage.go 直接 return，
// 于是「模型全挂」时用量页显示 0 次调用，与日志完全相反。
func TestHandlerReceivesFailedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid key"}}`))
	}))
	defer srv.Close()

	c, _ := newTestClient(t, srv.URL)

	var (
		called   bool
		gotResp  *Response
		gotError error
	)
	c.OnComplete(func(task string, resp *Response, err error) {
		called = true
		gotResp = resp
		gotError = err
	})

	_, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		SessionID: "s1",
		Messages:  []Message{{Role: "user", Content: "你好"}},
	})
	if err == nil {
		t.Fatal("401 不能当成功")
	}
	if !called {
		t.Fatal("回调没被触发")
	}
	if gotResp == nil {
		t.Fatal("失败时也应有非 nil 的 Response（带 Failed 标记）")
	}
	if !gotResp.Failed {
		t.Error("应标记 Failed=true")
	}
	if gotResp.SessionID != "s1" {
		t.Errorf("失败回调也应带 SessionID，实际 %q", gotResp.SessionID)
	}
	if gotError == nil {
		t.Error("失败回调应带错误")
	}
}

// TestTaskFastFallsBackToUtils 守 §2.11：fast 槽留空时回退 utils。
func TestTaskFastFallsBackToUtils(t *testing.T) {
	cfg := config.Default()
	cfg.LLM.Tasks.Utils = config.TaskModelConfig{
		Models:      []string{"utils-model"},
		MaxTokens:   1234,
		Temperature: 0.25,
	}

	if got := TaskModels(cfg, TaskFast); len(got) != 1 || got[0] != "utils-model" {
		t.Errorf("fast 的模型 = %v，期望回退到 utils-model", got)
	}
	if got := TaskConfigFor(cfg, TaskFast); got.MaxTokens != 1234 || got.Temperature != 0.25 {
		t.Errorf("fast 的任务参数 = %+v，期望回退到 utils 的参数", got)
	}

	// 普通槽位不受影响。
	cfg.LLM.Tasks.Planner = config.TaskModelConfig{Models: []string{"planner-model"}}
	if got := TaskModels(cfg, config.TaskPlanner); len(got) != 1 || got[0] != "planner-model" {
		t.Errorf("planner 的模型 = %v", got)
	}
}

// TestTaskHelpersTolerateNilConfig 守 nil 配置不 panic。
func TestTaskHelpersTolerateNilConfig(t *testing.T) {
	if got := TaskModels(nil, TaskFast); got != nil {
		t.Errorf("nil 配置应返回 nil，实际 %v", got)
	}
	if got := TaskConfigFor(nil, config.TaskPlanner); got.MaxTokens != 0 {
		t.Errorf("nil 配置应返回零值，实际 %+v", got)
	}
}
