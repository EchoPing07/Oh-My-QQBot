package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
)

// openAIRequest 是发往 /chat/completions 的请求体。
type openAIRequest struct {
	Model          string           `json:"model"`
	Messages       []openAIMessage  `json:"messages"`
	Tools          []ToolDefinition `json:"tools,omitempty"`
	Temperature    *float64         `json:"temperature,omitempty"`
	MaxTokens      *int             `json:"max_tokens,omitempty"`
	Stream         bool             `json:"stream,omitempty"`
	StreamOptions  *streamOptions   `json:"stream_options,omitempty"`
	ResponseFormat *responseFormat  `json:"response_format,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type responseFormat struct {
	Type string `json:"type"`
}

// openAIMessage 支持纯文本与多模态两种形态。
type openAIMessage struct {
	Role       string     `json:"role"`
	Content    any        `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

// openAIContentPart 是多模态 content 数组的一项。
type openAIContentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *imageURLPart `json:"image_url,omitempty"`
}

type imageURLPart struct {
	URL string `json:"url"`
}

// openAIResponse 是非流式响应。
type openAIResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index   int `json:"index"`
		Message struct {
			Role             string     `json:"role"`
			Content          string     `json:"content"`
			ReasoningContent string     `json:"reasoning_content"`
			Reasoning        string     `json:"reasoning"`
			ToolCalls        []ToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage openAIUsage  `json:"usage"`
	Error *openAIError `json:"error"`
}

// openAIUsage 是响应用量。
//
// 缓存命中数有两套字段名，都要读（参考 openai_client.py:640-674）：
//   - prompt_tokens_details.cached_tokens（OpenAI 官方）
//   - prompt_cache_hit_tokens / prompt_cache_miss_tokens（DeepSeek 系、StepFun）
//
// 用指针区分「字段缺失」与「字段为 0」：有些服务商只在命中时才带这个字段，
// 用 0 值判断会把「没命中」与「没上报」混成同一件事。
type openAIUsage struct {
	PromptTokens          int  `json:"prompt_tokens"`
	CompletionTokens      int  `json:"completion_tokens"`
	TotalTokens           int  `json:"total_tokens"`
	PromptCacheHitTokens  *int `json:"prompt_cache_hit_tokens"`
	PromptCacheMissTokens *int `json:"prompt_cache_miss_tokens"`
	PromptTokensDetails   struct {
		CachedTokens *int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// usage 把服务商字段翻译成内部 Usage。
//
// 逐条对齐参考 _extract_usage_record（openai_client.py:640-674）：
// 命中数取 hit → cached 的优先级，未命中数缺失时按 prompt - hit 反推。
func (u openAIUsage) usage() Usage {
	out := Usage{
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
	}

	reported := false
	var hit, miss int
	if u.PromptCacheHitTokens != nil {
		reported = true
		hit = *u.PromptCacheHitTokens
	}
	if u.PromptTokensDetails.CachedTokens != nil {
		reported = true
		if hit == 0 {
			hit = *u.PromptTokensDetails.CachedTokens
		}
	}
	if u.PromptCacheMissTokens != nil {
		reported = true
		miss = *u.PromptCacheMissTokens
	}
	if u.PromptCacheMissTokens == nil && reported {
		miss = u.PromptTokens - hit
		if miss < 0 {
			miss = 0
		}
	}

	out.CacheHitTokens = hit
	out.CacheMissTokens = miss
	out.CacheReported = reported
	// 旧字段保持等价，避免已有消费方（app/usage.go）读到 0。
	out.CachedTokens = hit
	return out
}

type openAIError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"`
}

func (e *openAIError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s (type=%s code=%v)", e.Message, e.Type, e.Code)
}

// openAIStreamChunk 是流式响应的一块。
type openAIStreamChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage"`
	Error *openAIError `json:"error"`
}

// doOpenAI 执行一次 OpenAI 兼容请求。
func (c *Client) doOpenAI(ctx context.Context, provider *config.ProviderConfig, req *Request) (*Response, error) {
	body, err := c.buildBody(req, req.Stream)
	if err != nil {
		return nil, err
	}

	endpoint, err := endpointWithQuery(ChatCompletionsEndpoint(provider.BaseURL), provider.DefaultQuery, req.ExtraQuery)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, wrapf(err, "构造请求")
	}
	applyRequestHeaders(httpReq, provider, req)

	start := time.Now()
	resp, err := c.http.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ErrAborted
		}
		return nil, wrapf(err, "发送请求")
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		// 状态码必须留在错误里：重试分类靠它（errors.go 的 classifyError），
		// 而 ErrNotOK 这个哨兵本身带不了数字。
		return nil, &StatusError{StatusCode: resp.StatusCode, Body: summarizeBody(raw)}
	}

	// 解析方式必须与请求体的 stream 标志同口径。
	// force_stream 的模型让服务端按 SSE 返回，这里若只按普通 JSON 解析，
	// 会把 SSE 文本当 JSON 读、整轮失败 —— 以前 mock 服务永远回 JSON，
	// 这个缺陷在测试里完全显形不了（audit 11 P2-24）。
	if req.Stream {
		return c.readStream(resp.Body, start, req)
	}
	return c.readOnce(resp.Body, start, req)
}

// applyRequestHeaders 下发鉴权、默认头与单请求扩展头。
func applyRequestHeaders(httpReq *http.Request, provider *config.ProviderConfig, req *Request) {
	httpReq.Header.Set("Content-Type", "application/json")
	config.ApplyAuth(httpReq, provider)
	for k, v := range provider.DefaultHeaders {
		httpReq.Header.Set(k, v)
	}
	// 组织与项目：参考直传 SDK（openai_client.py:1381-1382），
	// SDK 转成这两个头。
	if req.Organization != "" {
		httpReq.Header.Set("OpenAI-Organization", req.Organization)
	}
	if req.Project != "" {
		httpReq.Header.Set("OpenAI-Project", req.Project)
	}
	for k, v := range req.ExtraHeaders {
		httpReq.Header.Set(k, v)
	}
}

// endpointWithQuery 拼出带查询参数的完整地址。
//
// default_query 是服务商级的，extra_query 是请求级的，后者覆盖前者
// （两个 map 分别 set，语义与参考 split_openai_request_overrides 一致）。
func endpointWithQuery(base string, querySets ...map[string]string) (string, error) {
	merged := map[string]string{}
	for _, set := range querySets {
		for k, v := range set {
			merged[k] = v
		}
	}
	if len(merged) == 0 {
		return base, nil
	}
	parsed, err := url.Parse(base)
	if err != nil {
		return "", wrapf(err, "解析端点地址 %q", base)
	}
	q := parsed.Query()
	for k, v := range merged {
		q.Set(k, v)
	}
	parsed.RawQuery = q.Encode()
	return parsed.String(), nil
}

// extraBodyReservedKeys 是请求体里由本客户端显式承载、不允许被 ExtraBody 覆盖的字段。
//
// 逐字对齐参考 openai_client.py:149-158 的 CHAT_COMPLETIONS_RESERVED_EXTRA_BODY_KEYS。
// 不加拦截的后果是：配置里一个笔误的 "model" 就能把请求发给别的模型，
// 而日志里看起来一切正常。
var extraBodyReservedKeys = map[string]bool{
	"max_tokens":      true,
	"messages":        true,
	"model":           true,
	"response_format": true,
	"stream":          true,
	"temperature":     true,
	"tools":           true,
}

// buildBody 构造请求体。
func (c *Client) buildBody(req *Request, stream bool) ([]byte, error) {
	msgs, err := convertMessages(req.Messages)
	if err != nil {
		return nil, err
	}

	out := openAIRequest{
		Model:    req.Model,
		Messages: msgs,
		Tools:    req.Tools,
		Stream:   stream || req.Stream,
	}

	if out.Stream {
		out.StreamOptions = &streamOptions{IncludeUsage: true}
	}

	// send_temperature=false 时不下发温度：部分端点（o 系、
	// 开了思考模式的国产端点）见到 temperature 直接 400。
	if sendTemperature(req) && req.Temperature != nil {
		out.Temperature = req.Temperature
	}
	if req.MaxTokens != nil {
		out.MaxTokens = req.MaxTokens
	}
	if req.ResponseFormat == "json" {
		out.ResponseFormat = &responseFormat{Type: "json_object"}
	}

	// 合并额外请求体字段。
	base, err := json.Marshal(out)
	if err != nil {
		return nil, wrapf(err, "序列化请求")
	}
	extra := filterExtraBody(req.ExtraBody)
	if len(extra) == 0 {
		return base, nil
	}

	var merged map[string]any
	if err := json.Unmarshal(base, &merged); err != nil {
		return nil, wrapf(err, "反序列化请求")
	}
	for k, v := range extra {
		merged[k] = v
	}
	return json.Marshal(merged)
}

// sendTemperature 判断是否下发 temperature。
//
// 指针 nil 视为「下发」—— 与参考 model_configs.py:319-326 的默认 true 一致。
// 用 *bool 而不是 bool 的原因：零值 false 会把「没配置」误判成「不要发」。
func sendTemperature(req *Request) bool {
	return req.SendTemperature == nil || *req.SendTemperature
}

// filterExtraBody 剔掉保留键后的额外请求体字段。
func filterExtraBody(extra map[string]any) map[string]any {
	if len(extra) == 0 {
		return nil
	}
	out := make(map[string]any, len(extra))
	for k, v := range extra {
		if extraBodyReservedKeys[k] {
			continue
		}
		out[k] = v
	}
	return out
}

// convertMessages 把内部消息转成 OpenAI 结构，处理多模态。
func convertMessages(msgs []Message) ([]openAIMessage, error) {
	out := make([]openAIMessage, 0, len(msgs))

	for _, m := range msgs {
		om := openAIMessage{
			Role:       m.Role,
			ToolCalls:  m.ToolCalls,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		}

		// 有图片时 content 必须是数组。
		if len(m.Images) > 0 {
			parts := make([]openAIContentPart, 0, len(m.Images)+1)
			if m.Content != "" {
				parts = append(parts, openAIContentPart{Type: "text", Text: m.Content})
			}
			for _, img := range m.Images {
				parts = append(parts, openAIContentPart{
					Type:     "image_url",
					ImageURL: &imageURLPart{URL: img},
				})
			}
			om.Content = parts
		} else if m.Content != "" {
			om.Content = m.Content
		} else if len(m.ToolCalls) == 0 && m.ToolCallID == "" {
			// 空内容且非工具消息，补一个空串避免部分服务端报错。
			om.Content = ""
		}

		out = append(out, om)
	}
	return out, nil
}

// readOnce 解析非流式响应。
func (c *Client) readOnce(body io.Reader, start time.Time, req *Request) (*Response, error) {
	raw, err := io.ReadAll(body)
	if err != nil {
		return nil, wrapf(err, "读取响应")
	}

	var parsed openAIResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, wrapf(ErrParse, "解析响应: %s", summarizeBody(raw))
	}
	if parsed.Error != nil {
		return nil, fmt.Errorf("%w: %s", ErrNotOK, parsed.Error.Error())
	}
	if len(parsed.Choices) == 0 {
		// 参考 openai_client.py:1289-1290 把「choices 为空」也当空响应。
		return nil, fmt.Errorf("%w: 响应没有 choices", ErrEmptyResponse)
	}

	choice := parsed.Choices[0]
	out := &Response{
		Content:      choice.Message.Content,
		Reasoning:    firstNonEmpty(choice.Message.ReasoningContent, choice.Message.Reasoning),
		ToolCalls:    choice.Message.ToolCalls,
		FinishReason: choice.FinishReason,
		Model:        parsed.Model,
		Duration:     time.Since(start),
		Usage:        parsed.Usage.usage(),
		SessionID:    req.SessionID,
	}

	// 部分服务商不返回 total_tokens，需要自己算。
	if out.Usage.TotalTokens == 0 {
		out.Usage.TotalTokens = out.Usage.PromptTokens + out.Usage.CompletionTokens
	}

	// 推理解析：本地模型把思考写进正文时在这里拆开，
	// 否则「思考原文」会被当成正文发给用户（报告 §2.7）。
	out.Reasoning, out.Content = extractReasoningAndContent(
		out.Reasoning, out.Content, req.ReasoningParseMode,
	)

	normalizeToolCalls(out.ToolCalls, req.Tools)
	recoverTextToolCalls(out)

	c.logFinish(out, req)
	return out, emptyResponseErr(out, false)
}

// recoverTextToolCalls 把「模型写进正文的工具调用」补成标准 ToolCalls。
//
// 对应参考实现 `normalize_text_tool_response`（text_tool_call.py:406-430）：
// 每次响应后**无条件**跑一次，把 DSML / invoke / tool_call JSON 这些
// 非标准形态解析成标准调用，并把调用块从正文里移除。
//
// # 为什么必须做
//
// 对接本地模型 / 中转端点时，模型常常把调用写进正文而不是 tool_calls 字段。
// 不兜底时这一轮的 ToolCalls 是空的 → 走「无工具调用」分支 →
// 模型想调工具的那句话变成一段没人看的正文，用户看到「机器人不理我」。
//
// # 一条硬约束：解析失败绝不让整轮失败
//
// 这是**兜底**路径。兜底出错时退回「当无工具调用处理」，
// 比让整轮思考失败好得多 —— 后者用户看到的是机器人完全没反应。
func recoverTextToolCalls(resp *Response) {
	if resp == nil || strings.TrimSpace(resp.Content) == "" {
		return
	}
	cleaned, calls := ExtractTextToolCalls(resp.Content)
	if len(calls) == 0 {
		return
	}

	// 原生调用优先：已有标准 tool_calls 时只清理正文里的重复块，不追加。
	//
	// 参考 recover_text_tool_calls 的做法是「不一致就报错」；
	// 我们选择「以原生为准 + 清理正文」—— 报错会让整轮失败，
	// 而实测中「原生 + 正文各写一遍」是很常见的模型行为，
	// 惩罚它没有收益（原生那份已经能正确执行）。
	if len(resp.ToolCalls) == 0 {
		for _, call := range calls {
			raw, err := json.Marshal(call.Arguments)
			if err != nil {
				// 序列化失败只跳过这一条：参数里有不可序列化的值
				// （理论上不会有，json.Unmarshal 出来的都是可序列化的）。
				continue
			}
			resp.ToolCalls = append(resp.ToolCalls, ToolCall{
				ID:   fallbackToolCallID("", len(resp.ToolCalls)),
				Type: "function",
				Function: ToolCallFunction{
					Name:      call.Name,
					Arguments: string(raw),
				},
			})
		}
	}
	resp.Content = cleaned
	if resp.TextToolCallsRecovered == nil {
		resp.TextToolCallsRecovered = make([]string, 0, len(calls))
	}
	for _, call := range calls {
		resp.TextToolCallsRecovered = append(resp.TextToolCallsRecovered, call.Name)
	}
}

// readStream 解析 SSE 流，并拼接工具调用增量。
//
// 曾经带一个增量回调参数（Delta），但生产里从来没有消费者
// （上层只拿拼接完成后的完整 Response），已删。
func (c *Client) readStream(body io.Reader, start time.Time, req *Request) (*Response, error) {
	var (
		content   strings.Builder
		reasoning strings.Builder
		model     string
		finish    string
		usage     Usage
		sawDone   bool
	)

	// 工具调用按 index 累积，因为参数是分片到达的。
	toolAcc := newToolCallAccumulator()

	scanner := bufio.NewScanner(body)
	// 单个 SSE 行可能很长（图片或长参数），放大缓冲。
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		// [DONE] 不只是一个可以跳过的标记：它是「流正常结束」的唯一凭据
		// （参考 openai_client.py:1246-1251）。以前这里直接 continue，
		// 于是「流被截断」与「流正常结束」完全不可区分（报告 §2.2）。
		if payload == "[DONE]" {
			sawDone = true
			continue
		}

		var chunk openAIStreamChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			// 单块解析失败不该中断整个流，跳过即可。
			c.log.Debug("跳过无法解析的流式块", "err", err)
			continue
		}
		if chunk.Error != nil {
			return nil, fmt.Errorf("%w: %s", ErrNotOK, chunk.Error.Error())
		}
		if chunk.Model != "" {
			model = chunk.Model
		}
		if chunk.Usage != nil {
			usage = chunk.Usage.usage()
		}

		for _, choice := range chunk.Choices {
			if choice.Delta.Content != "" {
				content.WriteString(choice.Delta.Content)
			}
			if r := firstNonEmpty(choice.Delta.ReasoningContent, choice.Delta.Reasoning); r != "" {
				reasoning.WriteString(r)
			}

			for _, tc := range choice.Delta.ToolCalls {
				acc := toolAcc.get(tc.Index)
				if tc.ID != "" {
					acc.id = tc.ID
				}
				if tc.Function.Name != "" {
					acc.name = tc.Function.Name
				}
				acc.args.WriteString(tc.Function.Arguments)
			}

			if choice.FinishReason != "" {
				finish = choice.FinishReason
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, wrapf(err, "读取流")
	}

	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}

	out := &Response{
		Content:      content.String(),
		Reasoning:    reasoning.String(),
		ToolCalls:    toolAcc.build(),
		FinishReason: finish,
		Model:        model,
		Duration:     time.Since(start),
		Usage:        usage,
		SessionID:    req.SessionID,
	}

	out.Reasoning, out.Content = extractReasoningAndContent(
		out.Reasoning, out.Content, req.ReasoningParseMode,
	)
	normalizeToolCalls(out.ToolCalls, req.Tools)

	// 结束判定，顺序对齐参考 openai_client.py:1128-1162：
	//   1. 三者全空 → EmptyResponseException（可重试）
	//   2. 有内容但既没 [DONE] 也没 finish_reason → 流被截断
	// 第 2 条以前完全不存在：截断的流被当成功返回，半句话直接发进群里。
	if err := emptyResponseErr(out, true); err != nil {
		return nil, err
	}
	if !sawDone && finish == "" {
		c.log.Warn("流式响应被截断：既没有 finish_reason 也没有 [DONE]",
			"model", model, "content_len", len(out.Content), "reasoning_len", len(out.Reasoning))
		return nil, fmt.Errorf("%w：既没有 finish_reason 也没有 [DONE]（%s）",
			ErrTruncatedStream, describeResponse(out))
	}

	recoverTextToolCalls(out)

	c.logFinish(out, req)
	return out, nil
}

// logFinish 在 finish_reason=length 时告警。
//
// 参考 openai_client.py:873-887 的 _log_length_truncation。
// 不加这条日志，「被 max_tokens 截断」与「模型不会说话」在日志里长得一样
// （AGENTS.md 第 2 条）。
func (c *Client) logFinish(resp *Response, req *Request) {
	if resp.FinishReason != "length" {
		return
	}
	maxTokens := 0
	if req.MaxTokens != nil {
		maxTokens = *req.MaxTokens
	}
	c.log.Warn("响应被 max_tokens 截断",
		"model", req.Model, "max_tokens", maxTokens,
		"content_len", len(resp.Content), "reasoning_len", len(resp.Reasoning))
}

// emptyResponseErr 判断响应是否「空」。
//
// 对齐参考 openai_client.py:1339-1340（非流式）与 :1161-1162（流式）：
// 无正文、无推理、无工具调用 → 空响应。流式还可能完全是空的（连 usage 都没有），
// 所以额外判 usage 为「什么都没收到」。
//
// 错误信息里**必须带上 finish_reason 与 reasoning 长度**：
// AGENTS 第 2 条那个「推理模型吃满 max_tokens、正文为空」的根因
// 全靠这两个数字暴露出来，不带它们的话日志只有一句「空响应」。
func emptyResponseErr(resp *Response, stream bool) error {
	if resp.Content != "" || resp.Reasoning != "" || len(resp.ToolCalls) > 0 {
		return nil
	}
	if stream && resp.Usage.PromptTokens == 0 && resp.Usage.CompletionTokens == 0 {
		return fmt.Errorf("%w：服务端没有返回任何数据", ErrEmptyResponse)
	}
	return fmt.Errorf("%w：%s", ErrEmptyResponse, describeResponse(resp))
}

// describeResponse 生成响应摘要，用于空/截断错误的正文。
func describeResponse(resp *Response) string {
	finish := resp.FinishReason
	if finish == "" {
		finish = "（空）"
	}
	return fmt.Sprintf("finish_reason=%s，正文 %d 字符，reasoning_content %d 字符",
		finish, len(resp.Content), len(resp.Reasoning))
}

// toolCallAccumulator 按 index 累积流式工具调用。
type toolCallAccumulator struct {
	order []int
	calls map[int]*accumulatedCall
}

type accumulatedCall struct {
	id   string
	name string
	args strings.Builder
}

func newToolCallAccumulator() *toolCallAccumulator {
	return &toolCallAccumulator{calls: make(map[int]*accumulatedCall)}
}

func (a *toolCallAccumulator) get(index int) *accumulatedCall {
	if call, ok := a.calls[index]; ok {
		return call
	}
	call := &accumulatedCall{}
	a.calls[index] = call
	a.order = append(a.order, index)
	return call
}

func (a *toolCallAccumulator) build() []ToolCall {
	if len(a.order) == 0 {
		return nil
	}
	out := make([]ToolCall, 0, len(a.order))
	for _, idx := range a.order {
		call := a.calls[idx]
		// 残缺调用不再静默丢弃。
		//
		// 参考 openai_client.py:1143-1144 在缺函数名时抛 RespParseException
		// （可重试）；我们以前是 continue —— 模型以为调用过、我们假装没看见，
		// 双方对「发生了什么」的认知彻底不一致（报告 §2.4b）。
		//
		// 现在的口径：保留这条调用，让上层的修复流程处理
		// （args 里的 ParseError 会随 ToolCall 一路带到 tool 消息）。
		out = append(out, ToolCall{
			ID:   fallbackToolCallID(call.id, idx),
			Type: "function",
			Function: ToolCallFunction{
				Name:      call.name,
				Arguments: call.args.String(),
			},
		})
	}
	return out
}

// fallbackToolCallID 在服务端没给 id 时生成一个稳定的兜底 id。
//
// 参考 openai_client.py:202-206 + :1149 生成 `tool_call_<idx>_<uuid4>`。
// 我们不用随机 UUID：这个 id 要回写成 tool 消息的 tool_call_id，
// 同一轮里重复读取必须稳定，所以用「序号 + 参数摘要」——
// 参考实现用随机值是因为它一次只生成一次，不需要可复现。
//
// 不透传空串的理由很具体：回写 `tool_call_id: ""` 会被 OpenAI 官方端点
// 直接 400（报告 §2.4a）。
func fallbackToolCallID(id string, index int) string {
	if id != "" {
		return id
	}
	return fmt.Sprintf("tool_call_%d", index)
}

// normalizeToolCalls 修正一轮响应里的全部工具调用：
//   - id 兜底
//   - 参数修复（失败保留原始串 + 原因）
//   - 按工具 schema 过滤未声明字段
func normalizeToolCalls(calls []ToolCall, tools []ToolDefinition) {
	for i := range calls {
		call := &calls[i]
		call.ID = fallbackToolCallID(call.ID, i)
		if call.Type == "" {
			call.Type = "function"
		}

		raw := call.Function.Arguments
		fixed, ok := RepairArgumentsDetailed(raw)
		if !ok {
			// 修复失败：不丢原始串，记住原因，让工具侧报错时能回溯。
			call.Function.RawArguments = raw
			call.Function.ParseError = fmt.Sprintf("工具参数无法解析为 JSON 对象：%s", clipText(raw, 200))
		}
		call.Function.Arguments = fixed

		// 按声明过滤未声明字段。schema 取不到（工具不存在）时不动：
		// 更可能的根因是模型幻觉出一个不存在的工具，此时删参数毫无意义。
		if schema := toolSchemaByName(tools, call.Function.Name); schema != nil {
			call.Function.Arguments = FilterToolArguments(call.Function.Arguments, schema)
		}
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// clipText 按 rune 截断，避免把汉字劈成非法 UTF-8（AGENTS 第 21 条）。
func clipText(s string, n int) string {
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n]) + "…"
}

func summarizeBody(raw []byte) string {
	return clipText(strings.TrimSpace(string(raw)), 300)
}
