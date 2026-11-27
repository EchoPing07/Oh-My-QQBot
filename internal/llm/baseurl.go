package llm

// base_url 规范化。
//
// 参考实现 openai_compat.py:28-47 的 normalize_openai_base_url：
//   - 去空白
//   - 没有 "://" 时补 "http://"
//   - 路径以 /chat/completions 结尾时剥掉（用户常把完整端点粘进 base_url）
//   - 其余情况去尾部斜杠
//
// 为什么必须做：我们原来五处都是 strings.TrimRight(base, "/") + "/chat/completions"
// （openai.go:132、probe.go:188,343,461、embedding/client.go:241）——
// 用户把完整端点粘进去时拼出 .../chat/completions/chat/completions → 404，
// 而 404 在探活的提示里又指向「模型标识符写错」，排查时南辕北辙（AGENTS 第 41 条）。

import (
	"net/url"
	"strings"
)

// chatCompletionsSuffix 是完整聊天接口的路径后缀。
const chatCompletionsSuffix = "/chat/completions"

// NormalizeBaseURL 规范化 OpenAI 兼容服务商的基础地址。
//
// 只在「路径确实以 /chat/completions 结尾」时才用 url 重新拼装，
// 其余情况原样去尾部斜杠 —— 与参考 :47 的 `base_url.rstrip("/")` 一致，
// 不做多余的 URL 归一化（改编码、去空 query 等都会改变用户写的地址）。
func NormalizeBaseURL(raw string) string {
	base := strings.TrimSpace(raw)
	if base == "" {
		return ""
	}
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}

	parsed, err := url.Parse(base)
	if err != nil {
		// 解析不了就按最朴素的规则处理，交给 http.Client 去报具体错误。
		return strings.TrimRight(base, "/")
	}

	path := strings.TrimRight(parsed.Path, "/")
	if strings.HasSuffix(path, chatCompletionsSuffix) {
		// 剥掉后缀后重新拼回完整地址（scheme + host + 剩余路径 + 查询串）。
		// 参考用 parsed_url._replace(path=...).geturl()，查询串是保留的 ——
		// 有的端点靠 ?api-version= 区分版本，丢了会变成「地址对但版本错」。
		parsed.Path = strings.TrimRight(strings.TrimSuffix(path, chatCompletionsSuffix), "/")
		parsed.RawPath = "" // 清掉转义形式，避免 String() 用旧 path 拼
		return strings.TrimRight(parsed.String(), "/")
	}
	return strings.TrimRight(base, "/")
}

// ChatCompletionsEndpoint 由基础地址拼出聊天接口地址。
func ChatCompletionsEndpoint(baseURL string) string {
	return NormalizeBaseURL(baseURL) + chatCompletionsSuffix
}

// EmbeddingsEndpoint 由基础地址拼出向量接口地址。
func EmbeddingsEndpoint(baseURL string) string {
	return NormalizeBaseURL(baseURL) + "/embeddings"
}

// ModelsEndpoint 由基础地址拼出模型列表地址。
func ModelsEndpoint(baseURL string) string {
	return NormalizeBaseURL(baseURL) + "/models"
}
