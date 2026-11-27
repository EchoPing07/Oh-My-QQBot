// Package llm 是模型调用层。
// 对应 MaiBot 的 src/llm_models，只保留 OpenAI 兼容客户端。
package llm

import (
	"errors"
	"fmt"
	"time"
)

// 请求相关的错误类型，用于上层区分是否重试、是否切换模型。
var (
	// ErrAborted 表示请求被主动中断（例如思考中来了新消息）。
	ErrAborted = errors.New("llm: 请求被中断")
	// ErrNotOK 表示服务端返回非 2xx。
	//
	// 具体状态码请用 errors.As 取 *StatusError —— 判「这个 4xx 要不要重试」
	// 必须靠状态码，只看这个哨兵分不出来（参考 utils_model.py:1201-1253）。
	ErrNotOK = errors.New("llm: 服务端返回错误")
	// ErrTimeout 表示请求超时。
	ErrTimeout = errors.New("llm: 请求超时")
	// ErrNoModel 表示没有可用模型。
	ErrNoModel = errors.New("llm: 没有可用模型")
	// ErrEmptyResponse 表示服务端 200，但既无正文、无推理、也无工具调用。
	//
	// 对应参考实现的 EmptyResponseException（openai_client.py:1161-1162、:1339-1340），
	// 参考把它当**可重试**错误处理，我们同口径（见 client.go 的 classifyError）。
	ErrEmptyResponse = errors.New("llm: 空响应")
	// ErrTruncatedStream 表示流式响应既没有 finish_reason 也没有 [DONE] 就断了。
	//
	// 与 ErrEmptyResponse 分开：截断是「半句话被当成完整回复」的前兆
	// （AGENTS.md 第 2 条），必须能从日志里认出来。
	ErrTruncatedStream = errors.New("llm: 流式响应被截断")
	// ErrParse 表示响应体无法按 OpenAI 兼容格式解析。
	ErrParse = errors.New("llm: 响应解析失败")
)

// StatusError 是带状态码的 HTTP 错误。
//
// 参考实现靠 RespNotOkException.status_code 分流（utils_model.py:1201），
// 而 Go 的哨兵错误带不了字段，所以单独一个类型。
type StatusError struct {
	// StatusCode 是 HTTP 状态码。
	StatusCode int
	// Body 是错误响应的原文摘要（最多 300 字符）。
	Body string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s: HTTP %d: %s", ErrNotOK.Error(), e.StatusCode, e.Body)
}

// Unwrap 让 errors.Is(err, ErrNotOK) 同时成立。
func (e *StatusError) Unwrap() error { return ErrNotOK }

// Request 是一次模型请求。
type Request struct {
	// Model 是服务商侧的模型标识符。
	Model string

	// Messages 是完整上下文。
	Messages []Message

	// Tools 是本次可用的工具定义。
	//
	// 除下发给模型之外，它还是「按 schema 过滤未声明参数」的依据
	// （参考 core/tooling.py:22-49 的 filter_tool_arguments，见 toolargs.go）。
	Tools []ToolDefinition

	// Temperature / MaxTokens 允许为零值，零值表示不发送。
	Temperature *float64
	MaxTokens   *int

	// SendTemperature 控制是否真的下发 temperature。
	//
	// 指针语义：nil = 发送（默认）；false = 不下发。
	// 对应参考 model_configs.py:319-326 的 send_temperature ——
	// 部分端点（o 系、部分国产推理端点）拒绝 temperature 字段，
	// 带上就整轮 400。
	//
	// TODO(config): 待接线 ModelConfig.send_temperature（默认 true），
	// 由 mergeRequest 填入；config 结构体目前没有这个字段。
	SendTemperature *bool

	// Stream 强制流式。
	Stream bool

	// ResponseFormat 可选，目前支持 "json"。
	ResponseFormat string

	// ExtraBody 会合并到请求体。
	//
	// 对应参考 model_configs.py:374-385 的 extra_params 里的 body 部分。
	// 保留键（model/messages/tools/stream/temperature/max_tokens/response_format）
	// 会被剔掉，见 buildBody。
	ExtraBody map[string]any

	// ExtraHeaders / ExtraQuery 是单请求级的附加请求头与查询参数。
	//
	// 对应参考 extra_params 的 headers / query 两份
	// （openai_compat.py:143-172 的 split_openai_request_overrides）。
	ExtraHeaders map[string]string
	ExtraQuery   map[string]string

	// Organization / Project 是 OpenAI 官方的组织与项目标识。
	//
	// 参考直传 SDK（openai_client.py:1381-1382），SDK 会转成
	// OpenAI-Organization / OpenAI-Project 两个请求头。我们手写 HTTP，
	// 所以在这里显式下发（见 doOpenAI）。
	//
	// TODO(config): 待接线 ProviderConfig.organization / project
	// （参考 model_configs.py:121-135），config 结构体目前没有这两个字段。
	Organization string
	Project      string

	// ReasoningParseMode 是推理解析模式，取值见 ReasoningParse* 常量。
	//
	// 空串等价于 ReasoningParseAuto（参考 model_configs.py:145-151 的默认值）。
	// 由 mergeRequest 从配置填入；配置项名
	//
	// TODO(config): 待接线 ProviderConfig.reasoning_parse_mode（默认 auto）
	ReasoningParseMode string

	// SessionID 是本次调用归属的会话，仅用于统计口径。
	//
	// 对应参考 utils.py:247 把 session_id 写进用量记录 ——
	// 没有它就没法回答「哪个会话花得多」（报告 §2.10）。llm 层只负责透传，
	// 落库在 app/store 侧（见报告里的接线说明）。
	SessionID string
}

// Message 是发往模型的一条消息。
type Message struct {
	Role string `json:"role"`

	Content string `json:"content,omitempty"`

	ToolCalls []ToolCall `json:"tool_calls,omitempty"`

	ToolCallID string `json:"tool_call_id,omitempty"`

	Name string `json:"name,omitempty"`

	// Images 是 data URL 或 http URL 列表，多模态时转成 content 数组。
	Images []string `json:"-"`
}

// ToolCall 是模型请求的一次工具调用。
type ToolCall struct {
	ID   string `json:"id"`
	Type string `json:"type"`

	Function ToolCallFunction `json:"function"`
}

// ToolCallFunction 是工具调用的函数部分。
type ToolCallFunction struct {
	Name string `json:"name"`
	// Arguments 是 JSON 字符串。不同模型可能返回不合法 JSON，需要 repair。
	Arguments string `json:"arguments"`
	// RawArguments 是修复前的原始参数串，修复成功时为空。
	//
	// 参考 openai_client.py:710-717 把原始参数写进异常信息；
	// 我们的修复失败时保留原文，好让「工具报缺少 msg_id」这类问题
	// 能从原始串里看出根因（报告 §2.4c）。
	RawArguments string `json:"-"`
	// ParseError 是参数修复失败的原因，成功时为空。
	ParseError string `json:"-"`
}

// ToolDefinition 是暴露给模型的工具。
type ToolDefinition struct {
	Type     string             `json:"type"`
	Function ToolFunctionDefine `json:"function"`
}

// ArgumentErrorNotice 生成「这条工具调用的参数没解析成功」的回写文案，供回写给模型。
//
// 参考实现在参数解析失败时抛异常（openai_client.py:710-717），由外层
// 重试整轮；我们的口径是「保留调用 + 保留原始串 + 把原因回写给模型」，
// 让模型自己纠正一次，而不是白烧一次完整重试。
//
// 没有失败时返回空串。文案里带原始参数是刻意的 ——
// 模型看到自己吐出的原样文本，比看到「参数格式错误」更容易改对。
func (c ToolCall) ArgumentErrorNotice() string {
	if c.Function.ParseError == "" {
		return ""
	}
	raw := c.Function.RawArguments
	if raw == "" {
		raw = c.Function.Arguments
	}
	return fmt.Sprintf("工具 %s 的参数解析失败：%s；原始参数：%s。请重新调用并给出合法 JSON 对象。",
		c.Function.Name, c.Function.ParseError, clipText(raw, 400))
}

// ToolFunctionDefine 是工具的 schema。
type ToolFunctionDefine struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// Response 是一次模型响应。
type Response struct {
	// Content 是正文。工具调用时可能为空。
	Content string

	// Reasoning 是推理内容（如果服务商返回，或从 think 标签里拆出来）。
	Reasoning string

	// ToolCalls 是模型请求的工具调用。
	ToolCalls []ToolCall

	// TextToolCallsRecovered 记录「从正文里解析出来的工具调用名」。
	//
	// 只在走兜底解析时非空（见 openai.go 的 recoverTextToolCalls）。
	// 它不进请求体，纯粹用于排查：「这个模型到底会不会用标准 tool_calls 字段」
	// 是选型时最常问的问题，而只看日志里的工具名分不出来 ——
	// 兜底出来的调用和原生的调用在日志上长得一样。
	TextToolCallsRecovered []string

	// FinishReason 是结束原因。
	FinishReason string

	// Usage 是用量。
	Usage Usage

	// Model 是实际使用的模型（服务商回写的标识符，可能为空）。
	Model string

	// Duration 是耗时。
	Duration time.Duration

	// SessionID 透传请求里的会话 ID，供用量统计落库。
	SessionID string

	// Failed 标记这次回调对应的调用是失败的。
	//
	// 只有 emit 出来的失败回调会置 true —— 参考实现的用量统计
	// 「成功与失败同口径」（model_task_usage_service.py:24-82），
	// 而我们的 OnComplete 以前失败时 resp 恒为 nil，下游无从记录（报告 §2.10）。
	Failed bool
}

// Usage 是一次调用的 token 用量。
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`

	// CachedTokens 是命中缓存的 prompt token 数（旧字段，等价于 CacheHitTokens）。
	CachedTokens int `json:"cached_tokens"`

	// CacheHitTokens / CacheMissTokens 是缓存命中的输入价口径。
	//
	// 参考 utils.py:194-219 对命中与未命中分别计价；我们原来只解析了
	// cached_tokens，且 app 侧拿不到「未命中多少」（报告 §2.10）。
	// 命中数来源两种字段都认：prompt_tokens_details.cached_tokens 与
	// DeepSeek 系的 prompt_cache_hit_tokens（openai_client.py:640-674）。
	CacheHitTokens  int `json:"cache_hit_tokens"`
	CacheMissTokens int `json:"cache_miss_tokens"`

	// CacheReported 表示服务商是否上报了缓存用量。
	//
	// 区分「没命中」与「服务商没报」是参考的 prompt_cache_reported，
	// 否则 0 命中与 0 上报在统计里长得一样（报告 §1.6 #57）。
	CacheReported bool `json:"cache_reported"`
}

// 角色常量。
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// wrapf 用统一前缀包装错误。
func wrapf(err error, format string, args ...any) error {
	return fmt.Errorf("llm: "+format+": %w", append(args, err)...)
}
