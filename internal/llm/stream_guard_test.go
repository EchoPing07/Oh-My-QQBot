package llm

// 这个文件专测「流式结束判定」与「推理内容解析」。
//
// 缺陷形态（报告 §2.2）：流在被截断时（没有 finish_reason、没有 [DONE]）
// 也返回成功，于是「半句话」被当成完整回复发出去。
// 参考实现 openai_client.py:1161-1162 在这种情况抛 EmptyResponseException。

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
)

// sseServer 起一个按给定帧顺序输出 SSE 的假服务端。
func sseServer(t *testing.T, frames ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range frames {
			fmt.Fprintf(w, "data: %s\n\n", f)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestStreamTruncatedReturnsError 守：既无 finish_reason 也无 [DONE] → 截断错误。
func TestStreamTruncatedReturnsError(t *testing.T) {
	srv := sseServer(t,
		`{"choices":[{"index":0,"delta":{"content":"前半句"}}]}`,
		// 断在这里：没有 finish_reason，也没有 [DONE]
	)

	c, _ := newTestClient(t, srv.URL)
	_, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Stream:   true,
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err == nil {
		t.Fatal("截断的流不能当成功")
	}
	if !errors.Is(err, ErrTruncatedStream) {
		t.Errorf("错误 = %v，期望 ErrTruncatedStream", err)
	}
}

// TestStreamDoneWithoutFinishReasonIsOK 守：只有 [DONE] 也算正常结束。
//
// 有些端点不返回 finish_reason，但一定会给 [DONE] —— 两者有其一即可。
func TestStreamDoneWithoutFinishReasonIsOK(t *testing.T) {
	srv := sseServer(t,
		`{"choices":[{"index":0,"delta":{"content":"完整回复"}}]}`,
		`[DONE]`,
	)

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Stream:   true,
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("有 [DONE] 应当成功: %v", err)
	}
	if resp.Content != "完整回复" {
		t.Errorf("正文 = %q", resp.Content)
	}
}

// TestStreamFinishReasonWithoutDoneIsOK 守：只有 finish_reason 也算正常结束。
func TestStreamFinishReasonWithoutDoneIsOK(t *testing.T) {
	srv := sseServer(t,
		`{"choices":[{"index":0,"delta":{"content":"完整回复"},"finish_reason":"stop"}]}`,
	)

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Stream:   true,
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("有 finish_reason 应当成功: %v", err)
	}
	if resp.FinishReason != "stop" {
		t.Errorf("finish_reason = %q，期望 stop", resp.FinishReason)
	}
}

// TestStreamCompletelyEmptyReturnsEmptyResponse 守：流里什么都没有 → 空响应。
func TestStreamCompletelyEmptyReturnsEmptyResponse(t *testing.T) {
	srv := sseServer(t, `[DONE]`)

	c, _ := newTestClient(t, srv.URL)
	_, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Stream:   true,
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err == nil {
		t.Fatal("空流不能当成功")
	}
	if !errors.Is(err, ErrEmptyResponse) {
		t.Errorf("错误 = %v，期望 ErrEmptyResponse", err)
	}
}

// TestStreamToolCallOnlyIsNotEmpty 守：只有工具调用、没有正文，不算空响应。
func TestStreamToolCallOnlyIsNotEmpty(t *testing.T) {
	srv := sseServer(t,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"wait","arguments":"{}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	)

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Stream:   true,
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("只有工具调用不应报错: %v", err)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Function.Name != "wait" {
		t.Fatalf("工具调用解析不对: %+v", resp.ToolCalls)
	}
}

// TestStreamRetryOnTruncation 守：截断是可重试错误，重试后能拿到完整回复。
func TestStreamRetryOnTruncation(t *testing.T) {
	var round int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		round++
		w.Header().Set("Content-Type", "text/event-stream")
		if round == 1 {
			// 第一次：断流。
			fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"index":0,"delta":{"content":"半句"}}]}`)
			return
		}
		fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"index":0,"delta":{"content":"完整"},"finish_reason":"stop"}]}`)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c, cfg := newTestClient(t, srv.URL)
	cfg.LLM.Providers[0].MaxRetry = 2
	cfg.LLM.Providers[0].RetryInterval = 1

	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Stream:   true,
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("第二次应该成功: %v", err)
	}
	if resp.Content != "完整" {
		t.Errorf("正文 = %q", resp.Content)
	}
}

// TestSplitThinkTag 表驱动覆盖 think 标签拆分的三条分支。
//
// 对齐参考 openai_client.py:143-147 的正则三个备选分支。
func TestSplitThinkTag(t *testing.T) {
	open, close := thinkTagOpen, thinkTagClose

	cases := []struct {
		name      string
		in        string
		wantThink string
		wantText  string
		wantOK    bool
	}{
		{
			name:      "闭合标签",
			in:        open + "我先想想" + close + "那就这么回",
			wantThink: "我先想想",
			wantText:  "那就这么回",
			wantOK:    true,
		},
		{
			name:      "未闭合标签",
			in:        open + "被截断的思考",
			wantThink: "被截断的思考",
			wantText:  "",
			wantOK:    true,
		},
		{
			name:     "没有标签",
			in:       "直接就是正文",
			wantText: "直接就是正文",
			wantOK:   false,
		},
		{
			name:      "前置空白后仍能识别",
			in:        "\n\n  " + open + "思考完成" + close + "正文",
			wantThink: "思考完成",
			wantText:  "正文",
			wantOK:    true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			think, text, ok := splitThinkTag(c.in)
			if ok != c.wantOK {
				t.Errorf("ok = %v，期望 %v", ok, c.wantOK)
			}
			if think != c.wantThink {
				t.Errorf("推理 = %q，期望 %q", think, c.wantThink)
			}
			if text != c.wantText {
				t.Errorf("正文 = %q，期望 %q", text, c.wantText)
			}
		})
	}
}

// TestExtractReasoningAndContentModes 覆盖四种推理解析模式。
func TestExtractReasoningAndContentModes(t *testing.T) {
	const (
		thinkBody = "应该是这样"
		textBody  = "结果是 42"
	)
	tagged := thinkTagOpen + thinkBody + thinkTagClose + textBody

	cases := []struct {
		name          string
		native        string
		content       string
		mode          string
		wantReasoning string
		wantContent   string
	}{
		{
			name:          "auto 优先原生字段",
			native:        "原生推理",
			content:       "正文",
			mode:          ReasoningParseAuto,
			wantReasoning: "原生推理",
			wantContent:   "正文",
		},
		{
			name:          "auto 无原生字段时拆标签",
			content:       tagged,
			mode:          ReasoningParseAuto,
			wantReasoning: thinkBody,
			wantContent:   textBody,
		},
		{
			name:          "think_tag 忽略原生字段而拆正文",
			native:        "原生推理",
			content:       tagged,
			mode:          ReasoningParseThinkTag,
			wantReasoning: thinkBody,
			wantContent:   textBody,
		},
		{
			name:          "native 绝不拆正文",
			content:       tagged,
			mode:          ReasoningParseNative,
			wantReasoning: "",
			wantContent:   tagged,
		},
		{
			name:          "none 丢弃原生推理且不拆正文",
			native:        "原生推理",
			content:       tagged,
			mode:          ReasoningParseNone,
			wantReasoning: "",
			wantContent:   tagged,
		},
		{
			name:          "未知模式回退 auto",
			content:       tagged,
			mode:          "不认识的模式",
			wantReasoning: thinkBody,
			wantContent:   textBody,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reasoning, content := extractReasoningAndContent(c.native, c.content, c.mode)
			if reasoning != c.wantReasoning {
				t.Errorf("推理 = %q，期望 %q", reasoning, c.wantReasoning)
			}
			if content != c.wantContent {
				t.Errorf("正文 = %q，期望 %q", content, c.wantContent)
			}
		})
	}
}

// TestReadOnceSplitsThinkTag 守非流式路径也做推理解析。
//
// 本地模型把思考写进 content 时，不拆就会把思考原文直接发给用户。
func TestReadOnceSplitsThinkTag(t *testing.T) {
	body := `{"choices":[{"message":{"content":"` +
		thinkTagOpen + `我不能说我的思考过程` + thinkTagClose + `你好呀"},"finish_reason":"stop"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if resp.Reasoning != "我不能说我的思考过程" {
		t.Errorf("推理 = %q", resp.Reasoning)
	}
	if resp.Content != "你好呀" {
		t.Errorf("正文 = %q，期望只剩结论", resp.Content)
	}
}

// TestReasoningParseNoneDropsNativeReasoning 守 none 模式丢弃原生推理字段。
func TestReasoningParseNoneDropsNativeReasoning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"正文","reasoning_content":"一堆思考"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		ReasoningParseMode: ReasoningParseNone,
		Messages:           []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if resp.Reasoning != "" {
		t.Errorf("none 模式应丢弃推理，实际 %q", resp.Reasoning)
	}
	if resp.Content != "正文" {
		t.Errorf("正文 = %q", resp.Content)
	}
}

// TestReadOnceNoChoicesIsEmptyResponse 守「choices 为空」按空响应处理。
//
// 参考 openai_client.py:1289-1290 同样把 choices 缺失算空响应（可重试），
// 我们以前把它报成 ErrNotOK（不分青红皂白地重试）。
func TestReadOnceNoChoicesIsEmptyResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[]}`))
	}))
	defer srv.Close()

	c, _ := newTestClient(t, srv.URL)
	_, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err == nil {
		t.Fatal("没有 choices 不能当成功")
	}
	if !errors.Is(err, ErrEmptyResponse) {
		t.Errorf("错误 = %v，期望 ErrEmptyResponse", err)
	}
}

// TestLogFinishLengthDoesNotPanic 覆盖 finish_reason=length 的告警分支。
func TestLogFinishLengthDoesNotPanic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"被截断的正文"},"finish_reason":"length"}]}`))
	}))
	defer srv.Close()

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		MaxTokens: intPtr(8),
		Messages:  []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if resp.FinishReason != "length" {
		t.Errorf("finish_reason = %q", resp.FinishReason)
	}
}

// TestSummarizeBodyTruncatesOnRuneBoundary 守截断不劈坏汉字（AGENTS 第 21 条）。
func TestSummarizeBodyTruncatesOnRuneBoundary(t *testing.T) {
	body := strings.Repeat("汉", 400)
	got := summarizeBody([]byte(body))
	if !strings.HasPrefix(got, "汉汉") {
		t.Errorf("摘要开头不对: %q", got[:min(6, len(got))])
	}
	if len([]rune(got)) != 301 { // 300 个汉字 + 省略号
		t.Errorf("摘要长度 = %d rune，期望 301", len([]rune(got)))
	}
}

func intPtr(v int) *int { return &v }
