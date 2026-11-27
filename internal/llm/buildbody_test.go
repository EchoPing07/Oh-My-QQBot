package llm

// 请求体构造的三项补充（报告 §2.5）：
//   - send_temperature 开关
//   - extra_params 拆出来的 body（保留键拦截）/ headers / query
//   - organization / project 两个请求头
//
// 配置结构体目前没有这三项的入口，所以 llm 层先支持字段本身，
// 接线点用 TODO(config) 标在 mergeRequest 里。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// captureServer 起一个记录请求体与请求头的假服务端。
func captureServer(t *testing.T, gotBody *string, gotHeader *http.Header) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*gotBody = readAll(t, r)
		*gotHeader = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func readAll(t *testing.T, r *http.Request) string {
	t.Helper()
	buf := make([]byte, 8192)
	n, _ := r.Body.Read(buf)
	return string(buf[:n])
}

// TestSendTemperatureDisabled 守 send_temperature=false 时不发温度字段。
//
// 部分端点（o 系、开了思考模式的国产端点）见到 temperature 直接 400。
func TestSendTemperatureDisabled(t *testing.T) {
	var body string
	var header http.Header
	srv := captureServer(t, &body, &header)

	c, _ := newTestClient(t, srv.URL)
	disabled := false
	if _, err := c.Generate(t.Context(), "planner", &Request{
		SendTemperature: &disabled,
		Messages:        []Message{{Role: "user", Content: "你好"}},
	}); err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if containsJSONKey(t, body, "temperature") {
		t.Errorf("send_temperature=false 时不该下发 temperature，请求体: %s", body)
	}
}

// TestSendTemperatureDefaultSends 守默认（nil）仍然下发温度。
func TestSendTemperatureDefaultSends(t *testing.T) {
	var body string
	var header http.Header
	srv := captureServer(t, &body, &header)

	c, _ := newTestClient(t, srv.URL)
	if _, err := c.Generate(t.Context(), "planner", &Request{
		Messages: []Message{{Role: "user", Content: "你好"}},
	}); err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if !containsJSONKey(t, body, "temperature") {
		t.Errorf("默认应下发 temperature，请求体: %s", body)
	}
}

// TestExtraBodyMergedButReservedKeysFiltered 守 extra_params 能进请求体，但不许覆盖保留键。
//
// 参考 openai_client.py:149-158 的 CHAT_COMPLETIONS_RESERVED_EXTRA_BODY_KEYS。
// 不拦截的后果：配置里一个笔误的 "model" 就能把请求发给别的模型，
// 而日志里看起来一切正常。
func TestExtraBodyMergedButReservedKeysFiltered(t *testing.T) {
	var body string
	var header http.Header
	srv := captureServer(t, &body, &header)

	c, _ := newTestClient(t, srv.URL)
	if _, err := c.Generate(t.Context(), "planner", &Request{
		ExtraBody: map[string]any{
			"enable_thinking": false,   // 合法：应该合并进请求体
			"model":           "偷换的模型", // 保留键：必须被剔掉
			"temperature":     0.1,     // 保留键
			"tools":           []any{}, // 保留键
		},
		Messages: []Message{{Role: "user", Content: "你好"}},
	}); err != nil {
		t.Fatalf("不该失败: %v", err)
	}

	var parsed map[string]any
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("请求体不是 JSON: %s", body)
	}
	if v, ok := parsed["enable_thinking"]; !ok || v != false {
		t.Errorf("普通扩展字段没合并进去: %v", parsed["enable_thinking"])
	}
	if parsed["model"] == "偷换的模型" {
		t.Error("保留键 model 被覆盖了")
	}
	if parsed["model"] != "fake-model" {
		t.Errorf("model = %v，期望配置里的 fake-model", parsed["model"])
	}
	if _, exists := parsed["tools"]; exists {
		t.Error("保留键 tools 不该被空数组覆盖")
	}
}

// TestExtraHeadersAndQuery 守单请求额外的请求头与查询参数。
func TestExtraHeadersAndQuery(t *testing.T) {
	var header http.Header
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header = r.Header.Clone()
		gotQuery = r.URL.Query().Get("api-version")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	c, _ := newTestClient(t, srv.URL)
	if _, err := c.Generate(t.Context(), "planner", &Request{
		ExtraHeaders: map[string]string{"X-Trace": "abc"},
		ExtraQuery:   map[string]string{"api-version": "2024-08-01"},
		Messages:     []Message{{Role: "user", Content: "你好"}},
	}); err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if header.Get("X-Trace") != "abc" {
		t.Errorf("额外请求头没下发: %v", header)
	}
	if gotQuery != "2024-08-01" {
		t.Errorf("额外查询参数没下发: %q", gotQuery)
	}
}

// TestOrganizationAndProjectHeaders 守 organization / project 转成两个标准头。
//
// 参考把两者直传 SDK（openai_client.py:1381-1382），SDK 转成这两个头。
func TestOrganizationAndProjectHeaders(t *testing.T) {
	var body string
	var header http.Header
	srv := captureServer(t, &body, &header)

	c, _ := newTestClient(t, srv.URL)
	if _, err := c.Generate(t.Context(), "planner", &Request{
		Organization: "org-1",
		Project:      "proj-1",
		Messages:     []Message{{Role: "user", Content: "你好"}},
	}); err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if header.Get("OpenAI-Organization") != "org-1" {
		t.Errorf("OpenAI-Organization = %q", header.Get("OpenAI-Organization"))
	}
	if header.Get("OpenAI-Project") != "proj-1" {
		t.Errorf("OpenAI-Project = %q", header.Get("OpenAI-Project"))
	}
}

// containsJSONKey 判断请求体里是否出现某个顶层键。
func containsJSONKey(t *testing.T, body, key string) bool {
	t.Helper()
	var parsed map[string]any
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("请求体不是 JSON: %s", body)
	}
	_, ok := parsed[key]
	return ok
}
