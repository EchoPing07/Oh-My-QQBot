package llm

// 这个文件覆盖 §2.4 的工具调用四小步：
//   (a) id 为空时生成兜底 id（不能回写空串，否则服务端 400）
//   (b) 残缺调用不静默丢弃（有 name 无 arguments / 反之）
//   (c) 参数修复失败保留原始串与原因
//   (d) 按工具声明的 schema 过滤未声明字段

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
)

// toolServer 起一个恒定返回给定响应体的假服务端。
func toolServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// waitToolDefinition 是一个带 schema 的测试工具定义。
func waitToolDefinition() ToolDefinition {
	return ToolDefinition{
		Type: "function",
		Function: ToolFunctionDefine{
			Name: "wait",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"seconds": map[string]any{"type": "integer"},
				},
			},
		},
	}
}

// TestToolCallEmptyIDGetsFallback 守 §2.4a：空 id 必须补出来。
//
// 不补的后果很具体：agent/loop.go:388 会把空串回写成 tool 消息的
// tool_call_id，OpenAI 官方端点直接 400。
func TestToolCallEmptyIDGetsFallback(t *testing.T) {
	srv := toolServer(t, `{"choices":[{"message":{"content":"","tool_calls":[
		{"id":"","type":"function","function":{"name":"wait","arguments":"{}"}}
	]},"finish_reason":"tool_calls"}]}`)

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("工具调用数 = %d，期望 1", len(resp.ToolCalls))
	}
	if resp.ToolCalls[0].ID == "" {
		t.Fatal("id 为空，回写 tool_call_id 会被服务端拒收")
	}
	if !strings.HasPrefix(resp.ToolCalls[0].ID, "tool_call_") {
		t.Errorf("兜底 id = %q，期望 tool_call_ 前缀", resp.ToolCalls[0].ID)
	}
}

// TestToolCallKeepsGivenID 守已有 id 原样保留（不覆盖服务端给的标识）。
func TestToolCallKeepsGivenID(t *testing.T) {
	srv := toolServer(t, `{"choices":[{"message":{"content":"","tool_calls":[
		{"id":"call_abc","type":"function","function":{"name":"wait","arguments":"{}"}}
	]},"finish_reason":"tool_calls"}]}`)

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if resp.ToolCalls[0].ID != "call_abc" {
		t.Errorf("id = %q，期望原样保留 call_abc", resp.ToolCalls[0].ID)
	}
}

// TestToolCallIncompleteKeptNotDropped 守 §2.4b：残缺调用不再静默丢弃。
//
// 「有 name 无 arguments」与「有 arguments 无 name」两种都要保留，
// 让上层（工具侧 / 修复流程）自己判断，而不是我们替它们假装没发生。
func TestToolCallIncompleteKeptNotDropped(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "有 name 无 arguments",
			body: `{"choices":[{"message":{"content":"","tool_calls":[
				{"id":"c1","type":"function","function":{"name":"wait","arguments":""}}
			]},"finish_reason":"tool_calls"}]}`,
			want: "wait",
		},
		{
			name: "有 arguments 无 name",
			body: `{"choices":[{"message":{"content":"","tool_calls":[
				{"id":"c2","type":"function","function":{"name":"","arguments":"{\"seconds\":5}"}}
			]},"finish_reason":"tool_calls"}]}`,
			want: "",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := toolServer(t, c.body)
			client, _ := newTestClient(t, srv.URL)
			resp, err := client.Generate(t.Context(), config.TaskPlanner, &Request{
				Messages: []Message{{Role: "user", Content: "你好"}},
			})
			if err != nil {
				t.Fatalf("不该失败: %v", err)
			}
			if len(resp.ToolCalls) != 1 {
				t.Fatalf("残缺调用被丢弃了：工具调用数 = %d，期望 1", len(resp.ToolCalls))
			}
			if got := resp.ToolCalls[0].Function.Name; got != c.want {
				t.Errorf("函数名 = %q，期望 %q", got, c.want)
			}
		})
	}
}

// TestToolCallUnrepairableKeepsRawArguments 守 §2.4c：修复失败保留原始串与原因。
//
// 以前 repair.go:77 返回 "{}" 就把原串丢了，
// 于是工具报「缺少 msg_id」时完全无从排查。
func TestToolCallUnrepairableKeepsRawArguments(t *testing.T) {
	const broken = "这不是 JSON"
	srv := toolServer(t, `{"choices":[{"message":{"content":"","tool_calls":[
		{"id":"c1","type":"function","function":{"name":"wait","arguments":"`+broken+`"}}
	]},"finish_reason":"tool_calls"}]}`)

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("修复失败不该让整轮失败: %v", err)
	}
	call := resp.ToolCalls[0]
	if call.Function.RawArguments != broken {
		t.Errorf("原始参数 = %q，期望保留 %q", call.Function.RawArguments, broken)
	}
	if call.Function.ParseError == "" {
		t.Error("应记下修复失败原因")
	}
	// 参数仍要给出可用的空对象，工具才能走默认值而不是崩在反序列化上。
	if call.Function.Arguments != "{}" {
		t.Errorf("参数 = %q，期望 {} 供工具走默认值", call.Function.Arguments)
	}
}

// TestToolCallRepairedHasNoRawArguments 守修复成功时不残留原始串。
func TestToolCallRepairedHasNoRawArguments(t *testing.T) {
	// 参数里带 markdown 代码围栏，且围栏内有尾逗号 —— 两步修复都要走。
	fenced := "```json\n{\"seconds\":5,}\n```"
	body, err := json.Marshal(map[string]any{
		"choices": []any{map[string]any{
			"message": map[string]any{
				"content": "",
				"tool_calls": []any{map[string]any{
					"id":   "c1",
					"type": "function",
					"function": map[string]any{
						"name":      "wait",
						"arguments": fenced,
					},
				}},
			},
			"finish_reason": "tool_calls",
		}},
	})
	if err != nil {
		t.Fatalf("构造响应失败: %v", err)
	}
	srv := toolServer(t, string(body))

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	call := resp.ToolCalls[0]
	if call.Function.ParseError != "" {
		t.Errorf("不该有解析错误: %q", call.Function.ParseError)
	}
	if call.Function.RawArguments != "" {
		t.Errorf("修复成功时不该保留原始串: %q", call.Function.RawArguments)
	}
	if call.Function.Arguments != `{"seconds":5}` {
		t.Errorf("参数 = %q", call.Function.Arguments)
	}
}

// TestFilterToolArguments 表驱动覆盖 schema 过滤。
func TestFilterToolArguments(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"msg_id": map[string]any{"type": "string"},
			"attach_pic": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"msg_id": map[string]any{"type": "string"},
						"index":  map[string]any{"type": "integer"},
					},
				},
			},
		},
	}

	cases := []struct {
		name   string
		in     string
		schema map[string]any
		want   string
	}{
		{
			name:   "未声明键被删掉",
			in:     `{"msg_id":"m1","explanation":"我自己加的字段"}`,
			schema: schema,
			want:   `{"msg_id":"m1"}`,
		},
		{
			name:   "全部合法时原样返回",
			in:     `{"msg_id":"m1"}`,
			schema: schema,
			want:   `{"msg_id":"m1"}`,
		},
		{
			name:   "嵌套对象按 items 递归过滤",
			in:     `{"msg_id":"m1","attach_pic":[{"msg_id":"m2","index":1,"extra":"x"}]}`,
			schema: schema,
			want:   `{"msg_id":"m1","attach_pic":[{"index":1,"msg_id":"m2"}]}`,
		},
		{
			name:   "schema 为空不过滤",
			in:     `{"msg_id":"m1","extra":"x"}`,
			schema: nil,
			want:   `{"msg_id":"m1","extra":"x"}`,
		},
		{
			name:   "additionalProperties=true 时不过滤",
			in:     `{"msg_id":"m1","extra":"x"}`,
			schema: map[string]any{"type": "object", "additionalProperties": true},
			want:   `{"msg_id":"m1","extra":"x"}`,
		},
		{
			name:   "参数不是合法 JSON 时原样返回",
			in:     `不是 JSON`,
			schema: schema,
			want:   `不是 JSON`,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := FilterToolArguments(c.in, c.schema)
			if got == c.want {
				return
			}
			// JSON 键序不稳定，比较语义相等。
			var gotV, wantV any
			if json.Unmarshal([]byte(got), &gotV) == nil && json.Unmarshal([]byte(c.want), &wantV) == nil {
				gotJSON, _ := json.Marshal(gotV)
				wantJSON, _ := json.Marshal(wantV)
				if string(gotJSON) == string(wantJSON) {
					return
				}
			}
			t.Errorf("FilterToolArguments = %q，期望 %q", got, c.want)
		})
	}
}

// TestToolCallArgumentsFilteredBySchema 守端到端：未声明参数不会流到工具。
//
// 真实场景：glm-5.3-flash 会把 reply_reference 输出两次（AGENTS 第 3 条），
// 也有模型爱加自己发明的字段。这些键原来原样进 tool.Invocation，
// 工具自己忽略或报错 —— 报错就白烧一轮。
func TestToolCallArgumentsFilteredBySchema(t *testing.T) {
	srv := toolServer(t, `{"choices":[{"message":{"content":"","tool_calls":[
		{"id":"c1","type":"function","function":{"name":"wait","arguments":"{\"seconds\":5,\"reason\":\"我觉得该等等\"}"}}
	]},"finish_reason":"tool_calls"}]}`)

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Tools:    []ToolDefinition{waitToolDefinition()},
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(resp.ToolCalls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("参数不是合法 JSON: %q", resp.ToolCalls[0].Function.Arguments)
	}
	if _, exists := args["reason"]; exists {
		t.Errorf("未声明的 reason 字段没被过滤: %v", args)
	}
	if args["seconds"] != float64(5) {
		t.Errorf("声明字段被误删: %v", args)
	}
}

// TestToolSchemaByName 覆盖按名取 schema 的两条分支。
func TestToolSchemaByName(t *testing.T) {
	defs := []ToolDefinition{waitToolDefinition()}
	if got := toolSchemaByName(defs, "wait"); got == nil {
		t.Error("应取到 wait 的 schema")
	}
	if got := toolSchemaByName(defs, "不存在的工具"); got != nil {
		t.Errorf("不存在的工具应返回 nil，实际 %v", got)
	}
	if got := toolSchemaByName(nil, "wait"); got != nil {
		t.Errorf("空清单应返回 nil，实际 %v", got)
	}
}

// TestToolCallArgumentErrorNotice 守「失败原因可以回写给模型」。
//
// 参考在解析失败时抛异常让整轮重试（openai_client.py:710-717）；
// 我们的口径是保留调用 + 回写原因，让模型自己纠正一次 ——
// 一次纠正远比一次完整重试便宜。
func TestToolCallArgumentErrorNotice(t *testing.T) {
	call := ToolCall{
		ID: "c1",
		Function: ToolCallFunction{
			Name:         "reply",
			Arguments:    "{}",
			RawArguments: "不是 JSON",
			ParseError:   "工具参数无法解析为 JSON 对象",
		},
	}
	notice := call.ArgumentErrorNotice()
	for _, want := range []string{"reply", "不是 JSON", "合法 JSON"} {
		if !strings.Contains(notice, want) {
			t.Errorf("回写文案缺少 %q，实际: %s", want, notice)
		}
	}

	// 没有解析错误时不该产生任何回写文案。
	okCall := ToolCall{Function: ToolCallFunction{Name: "wait", Arguments: "{}"}}
	if okCall.ArgumentErrorNotice() != "" {
		t.Errorf("修复成功时不应有回写文案，实际 %q", okCall.ArgumentErrorNotice())
	}
}

// TestStreamToolCallFallbackID 守流式路径的 id 兜底。
//
// 流式增量里 id 只在首块出现，如果服务端根本不发 id，
// 累积出来的就是空串 —— 与非流式同样必须补。
func TestStreamToolCallFallbackID(t *testing.T) {
	srv := sseServer(t,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"wait","arguments":"{}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	)

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Stream:   true,
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("工具调用数 = %d", len(resp.ToolCalls))
	}
	if resp.ToolCalls[0].ID == "" {
		t.Error("流式路径也必须补兜底 id")
	}
}

// TestStreamToolCallIncompleteKept 守流式路径的残缺调用同样不丢弃。
func TestStreamToolCallIncompleteKept(t *testing.T) {
	// 只发了参数分片，没发函数名 —— 以前的实现会 continue 丢掉整条。
	srv := sseServer(t,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"arguments":"{\"seconds\":5}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	)

	c, _ := newTestClient(t, srv.URL)
	resp, err := c.Generate(t.Context(), config.TaskPlanner, &Request{
		Stream:   true,
		Messages: []Message{{Role: "user", Content: "你好"}},
	})
	if err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("残缺调用被丢弃了：%d 条", len(resp.ToolCalls))
	}
	if resp.ToolCalls[0].Function.Name != "" {
		t.Errorf("函数名应为空，实际 %q", resp.ToolCalls[0].Function.Name)
	}
}
