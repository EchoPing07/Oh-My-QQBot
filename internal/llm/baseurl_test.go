package llm

// base_url 规范化的回归测试（报告 §2.6）。
//
// 参考 openai_compat.py:28-47。用户把完整端点粘进 base_url 是极常见的，
// 而拼出 .../chat/completions/chat/completions 的表现是 404，
// 恰好又会被探活提示成「模型标识符写错」—— 排查方向直接跑偏（AGENTS 第 41 条）。

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNormalizeBaseURL(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "已带 v1", in: "http://x/v1", want: "http://x/v1"},
		{name: "带 v1 与尾斜杠", in: "http://x/v1/", want: "http://x/v1"},
		{name: "无路径", in: "http://x", want: "http://x"},
		{name: "带尾斜杠无路径", in: "http://x/", want: "http://x"},
		{name: "多段路径", in: "http://x/openai/v1", want: "http://x/openai/v1"},
		{name: "缺协议", in: "x:10082/v1", want: "http://x:10082/v1"},
		{name: "完整聊天端点", in: "http://x/v1/chat/completions", want: "http://x/v1"},
		{name: "完整聊天端点带尾斜杠", in: "http://x/v1/chat/completions/", want: "http://x/v1"},
		{name: "完整聊天端点无 v1", in: "http://x/chat/completions", want: "http://x"},
		{name: "完整聊天端点带查询串", in: "http://x/v1/chat/completions?api-version=2", want: "http://x/v1?api-version=2"},
		{name: "空白", in: "  http://x/v1  ", want: "http://x/v1"},
		{name: "空串", in: "", want: ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := NormalizeBaseURL(c.in); got != c.want {
				t.Errorf("NormalizeBaseURL(%q) = %q，期望 %q", c.in, got, c.want)
			}
		})
	}
}

func TestEndpointHelpers(t *testing.T) {
	if got := ChatCompletionsEndpoint("http://x/v1/"); got != "http://x/v1/chat/completions" {
		t.Errorf("聊天端点 = %q", got)
	}
	if got := EmbeddingsEndpoint("http://x/v1"); got != "http://x/v1/embeddings" {
		t.Errorf("向量端点 = %q", got)
	}
	if got := ModelsEndpoint("http://x/v1"); got != "http://x/v1/models" {
		t.Errorf("模型列表端点 = %q", got)
	}
	// 关键用例：用户粘贴完整端点时不重复拼路径。
	if got := ChatCompletionsEndpoint("http://x/v1/chat/completions"); got != "http://x/v1/chat/completions" {
		t.Errorf("完整端点应还原为同一个地址，实际 %q", got)
	}
}

// TestRequestUsesNormalizedBaseURL 守真实请求路径用上了规范化。
func TestRequestUsesNormalizedBaseURL(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	// 故意把完整端点粘进去，并且多带一个尾斜杠。
	c, _ := newTestClient(t, srv.URL+"/v1/chat/completions/")
	if _, err := c.Generate(t.Context(), "planner", &Request{
		Messages: []Message{{Role: "user", Content: "你好"}},
	}); err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("请求路径 = %q，期望 /v1/chat/completions（不能重复拼）", gotPath)
	}
}
