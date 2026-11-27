package llm

// 推理解析模式。
//
// 参考实现 model_configs.py:19-25 的 ReasoningParseMode 四档 + 默认 auto，
// 解析实现在 openai_client.py:721-746（非流式）与 :1078-1097（流式）。
//
// 为什么必须做这件事：本地模型（vLLM / Ollama / 部分中转站）把思考写进
// content 字段并用 <hink>…</hink> 包起来（标签见下方常量）。
// 我们以前只认 reasoning_content / reasoning 字段，
// 于是「思考原文」会被当成正文直接发给用户 ——
// 既污染回复，又把 reasoning 与正文的区分彻底丢掉。

import "strings"

// 推理解析模式取值。与参考的四档逐字一致。
const (
	// ReasoningParseAuto 是默认：有原生字段用原生字段，否则从正文里拆 think 标签。
	ReasoningParseAuto = "auto"
	// ReasoningParseNative 只认原生字段，绝不拆正文。
	ReasoningParseNative = "native"
	// ReasoningParseThinkTag 只从正文里拆 think 标签。
	ReasoningParseThinkTag = "think_tag"
	// ReasoningParseNone 完全不解析：原生推理字段丢弃，正文原样。
	ReasoningParseNone = "none"
)

// think 标签的字面量。参考 openai_client.py:143 的正则用的就是这两个。
const (
	thinkTagOpen  = "<think>"
	thinkTagClose = "</think>"
)

// normalizeReasoningParseMode 把配置值收敛成四档之一。
//
// 未知值回退 auto（参考 openai_client.py:251-266 打一条 warn 再回退，
// 我们在 llm 层没有 logger 句柄，改为静默回退 —— 回退目标与参考一致）。
func normalizeReasoningParseMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case ReasoningParseNative:
		return ReasoningParseNative
	case ReasoningParseThinkTag:
		return ReasoningParseThinkTag
	case ReasoningParseNone:
		return ReasoningParseNone
	case ReasoningParseAuto, "":
		return ReasoningParseAuto
	}
	return ReasoningParseAuto
}

// extractReasoningAndContent 按模式拆分推理与正文。
//
// nativeReasoning 是服务商原生字段（reasoning_content / reasoning）的内容，
// content 是正文。
//
// 与参考 openai_client.py:1302-1312 的非流式分支逐条对应：
//
//	原生推理存在且模式不是 none  → 直接用原生，正文不再拆（参考 :1302-1304）
//	正文非空                     → 按模式拆 think 标签（参考 :1305-1309）
//	其余                         → 都原样（参考 :1310-1312）
//
// mode 为 none 时原生推理被丢弃（参考 :1130 的 reasoning_content 在 none 下为空）。
func extractReasoningAndContent(nativeReasoning, content, mode string) (reasoning, out string) {
	mode = normalizeReasoningParseMode(mode)

	if mode == ReasoningParseNone {
		return "", content
	}
	if nativeReasoning != "" && mode != ReasoningParseThinkTag {
		return nativeReasoning, content
	}
	if content == "" {
		return nativeReasoning, content
	}
	if mode == ReasoningParseNative {
		return nativeReasoning, content
	}

	// auto 与 think_tag 才真的拆正文。
	if r, c, ok := splitThinkTag(content); ok {
		if r != "" {
			return r, c
		}
	}
	return nativeReasoning, content
}

// splitThinkTag 把正文拆成 (推理, 正文)。
//
// 对齐参考 openai_client.py:143-147 的正则：
//
//	(?s)think(.*?)close(.*)     ← 闭合：推理 = 前半，正文 = 后半
//	(?s)think(.*)               ← 未闭合：推理 = 全文，正文 = 空
//	(?s)(.+)                    ← 没有标签：正文 = 全文
//
// 参考用 re.match（锚定开头，允许前置空白由正则自己吃），
// 这里用字符串操作实现等价语义 —— 正则的懒惰量词在 Go 里要开 (?s)，
// 可读性反而不如三步判断。
//
// ok 表示「命中了 think 标签」。分离出 ok 是因为「闭合但推理为空」
// 与「根本没有标签」要区分开：前者应当退回原正文。
func splitThinkTag(s string) (reasoning, content string, ok bool) {
	trimmed := strings.TrimLeft(s, " \t\r\n")
	if !strings.HasPrefix(trimmed, thinkTagOpen) {
		return "", s, false
	}
	rest := trimmed[len(thinkTagOpen):]
	if idx := strings.Index(rest, thinkTagClose); idx >= 0 {
		return strings.TrimSpace(rest[:idx]),
			strings.TrimSpace(rest[idx+len(thinkTagClose):]), true
	}
	// 未闭合：模型被 max_tokens 掐断在思考阶段，整段都是推理。
	return strings.TrimSpace(rest), "", true
}
