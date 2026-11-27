package learning

// 本文件提供 jargon_candidate_test.go 需要的几个测试辅助。
//
// 命名里带 WithURL 的版本与既有的 testConfig / newTestLearner 并存，
// 因为它们需要「同一个配置对象既给 LLM 又给 Learner」——
// 否则 Learner.cfg 与 llm.Client 指向两份不同的配置，
// 改了这里的 VLM 任务不会影响那边的客户端。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/llm"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// testConfigWrapped 返回一份可用的 *config.Store（指向不可达端点）。
//
// 只用于「不调模型」的测试（证据存取、persistInference）。
func testConfigWrapped() *config.Store {
	cfg := config.Default()
	cfg.Bot.Nickname = "木木"
	cfg.LLM.Providers = []config.ProviderConfig{{
		Name: "test", BaseURL: "http://127.0.0.1:1", APIKey: "sk-test", Timeout: 2,
	}}
	cfg.LLM.Models = []config.ModelConfig{{
		Name: "test-model", ModelIdentifier: "test-model", Provider: "test",
	}}
	cfg.LLM.Tasks.Learner.Models = []string{"test-model"}
	cfg.LLM.Tasks.Learner.HardTimeout = 2
	return config.Wrap(cfg)
}

// newTestLLM 返回一个指向不可达端点的客户端（配套 testConfigWrapped）。
func newTestLLM(t *testing.T) *llm.Client {
	t.Helper()
	return llm.New(testConfigWrapped())
}

// newTestLLMWithURL 返回指向指定假服务的客户端。
func newTestLLMWithURL(t *testing.T, baseURL string) *llm.Client {
	t.Helper()
	return llm.New(llmStoreWithURL(baseURL))
}

// llmStoreWithURL 构造一份指向 baseURL 的 *config.Store。
func llmStoreWithURL(baseURL string) *config.Store {
	cfg := config.Default()
	cfg.Bot.Nickname = "木木"
	cfg.LLM.Providers = []config.ProviderConfig{{
		Name: "test", BaseURL: baseURL, APIKey: "sk-test", Timeout: 5,
	}}
	cfg.LLM.Models = []config.ModelConfig{{
		Name: "test-model", ModelIdentifier: "test-model", Provider: "test",
	}}
	cfg.LLM.Tasks.Learner.Models = []string{"test-model"}
	cfg.LLM.Tasks.Learner.HardTimeout = 5
	return config.Wrap(cfg)
}

// newEchoInferenceServer 起一个「回显请求内容」的假模型。
//
// 用途：验证「模型实际收到了什么」。它把请求里的最后一条 user/system
// 消息原样当成 meaning 返回，于是测试可以从库里读回「提示词」。
//
// 为了能通过后续的 compare 步骤，它对不同类型请求分别处理：
//   - 含「请比较这两个推断结果」的 → 返回 is_similar=false（判为黑话），
//     这样 meaning 才会被采用；
//   - 含「请仅根据这个词条本身」的 → 返回一个固定含义；
//   - 其余（with_context）→ 回显请求正文（受 JSON 长度约束截断）。
func newEchoInferenceServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()

	var (
		mu      sync.Mutex
		prompts []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		var joined strings.Builder
		for _, m := range body.Messages {
			if s, ok := m.Content.(string); ok {
				joined.WriteString(s)
			}
		}
		prompt := joined.String()

		mu.Lock()
		prompts = append(prompts, prompt)
		mu.Unlock()

		var reply string
		switch {
		case strings.Contains(prompt, "请比较这两个推断结果"):
			reply = `{"is_similar":false,"reason":"echo 服务固定判为不同"}`
		case strings.Contains(prompt, "请仅根据这个词条本身"):
			reply = `{"meaning":"content_only 的固定含义"}`
		default:
			// with_context：把请求正文（去掉 JSON 特殊字符）当含义回显。
			// 这样测试能从库里读回「模型实际看到的证据上下文」。
			reply = `{"meaning":` + string(mustJSONString(t, sanitizeForJSON(prompt))) + `,"no_info":false}`
		}

		resp := map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": reply}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 10, "total_tokens": 20},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)

	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), prompts...)
	}
}

// mustJSONString 返回 s 的 JSON 字符串字面量。
func mustJSONString(t *testing.T, s string) []byte {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	return b
}

// sanitizeForJSON 去掉控制字符，并把换行换成 ` / `（便于单行断言）。
func sanitizeForJSON(s string) string {
	r := strings.NewReplacer("\r\n", " / ", "\n", " / ", "\r", " / ", "\t", " ")
	return r.Replace(s)
}

// 确保 store 包被引用（openTestDB 的返回类型）。
var _ = func(db *store.DB) {} //nolint:unused
