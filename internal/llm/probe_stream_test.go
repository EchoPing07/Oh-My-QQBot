package llm

// 探活的流式分支必须判状态码（报告 §2.3，P0 级）。
//
// 缺陷形态：probe.go:213-220 的流式分支拿到响应就 readStream 并
// `return out, resp.StatusCode, nil`，完全绕过状态码检查。
// 401 的 JSON body 不以 `data:` 开头 → readStream 把每行都跳过 →
// 正常返回 → ProbeModel 判 err == nil → OK = true。
// 现象是「force_stream 的模型配错 key，界面全是绿灯」，
// 而真实调用（Generate）会一路失败。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
)

// forceStreamFixture 构造一个 force_stream=true 的模型。
func forceStreamFixture(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	cfg := config.Default()
	cfg.LLM.Providers = []config.ProviderConfig{{
		Name: "p1", BaseURL: srv.URL + "/v1", APIKey: "k", AuthType: "bearer",
	}}
	cfg.LLM.Models = []config.ModelConfig{{
		Name: "m1", ModelIdentifier: "mid", Provider: "p1", ForceStream: true,
	}}
	return New(config.NewStoreFrom(cfg, ""))
}

// TestProbeModelStreamUnauthorizedFails 守：force_stream + 401 必须 OK=false。
//
// 这是 §2.3 的核心断言。修之前它一定是绿的（红灯测试）。
func TestProbeModelStreamUnauthorizedFails(t *testing.T) {
	c := forceStreamFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
	})

	res := c.ProbeModel(context.Background(), "m1", 5*time.Second)
	if res.OK {
		t.Fatal("流式分支的 401 不能算成功（界面会显示绿灯）")
	}
	if res.HTTPStatus != 401 {
		t.Errorf("状态码 = %d，期望 401", res.HTTPStatus)
	}
	if res.Error == "" {
		t.Error("应带回错误原文")
	}
	if !strings.Contains(res.Hint, "api_key") {
		t.Errorf("401 的 hint 应指向 api_key，实际 = %q", res.Hint)
	}
}

// TestProbeModelStreamServerErrorFails 守流式分支的 5xx 同样失败。
func TestProbeModelStreamServerErrorFails(t *testing.T) {
	c := forceStreamFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream down"}}`))
	})

	res := c.ProbeModel(context.Background(), "m1", 5*time.Second)
	if res.OK {
		t.Fatal("502 不能算成功")
	}
	if res.HTTPStatus != 502 {
		t.Errorf("状态码 = %d，期望 502", res.HTTPStatus)
	}
	if !strings.Contains(res.Hint, "服务商") {
		t.Errorf("5xx 的 hint 应指向服务商，实际 = %q", res.Hint)
	}
}

// TestProbeModelStreamSuccessStaysGreen 守修复没有把正常的流式探活弄红。
func TestProbeModelStreamSuccessStaysGreen(t *testing.T) {
	c := forceStreamFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	})

	res := c.ProbeModel(context.Background(), "m1", 5*time.Second)
	if !res.OK {
		t.Fatalf("正常流式探活应 OK，实际 error=%q hint=%q", res.Error, res.Hint)
	}
	if res.Reply != "ok" {
		t.Errorf("正文 = %q，期望 ok", res.Reply)
	}
}

// TestProbeModelStreamTruncatedFails 守：流被截断时探活要报错而不是绿灯。
//
// 与 §2.2 的流式判定联动 —— 探活走的是同一条 readStream。
func TestProbeModelStreamTruncatedFails(t *testing.T) {
	c := forceStreamFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"半句\"}}]}\n\n"))
	})

	res := c.ProbeModel(context.Background(), "m1", 5*time.Second)
	if res.OK {
		t.Fatal("截断的流不能算探活成功")
	}
	if !strings.Contains(res.Error, "截断") {
		t.Errorf("错误应指出截断，实际 = %q", res.Error)
	}
}
