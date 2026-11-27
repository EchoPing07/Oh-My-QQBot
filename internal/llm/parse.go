package llm

// 本文件收敛「解析模型返回的原始文本」的两个小工具。
//
// 此前 memory（摘要）与 learning（黑话含义）各有一份逐字相同的
// stripCodeFence，以及三处同型的「取首 { 到末 }」剥取。

import "strings"

// StripCodeFence 去掉 markdown 代码块围栏。
//
// 模型经常把 JSON 包在 ```json ... ``` 里，或者前后加一句
// 「好的，结果如下」—— 先剥围栏再解析是所有调用方的第一步。
func StripCodeFence(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	// 拆掉开头那一行（``` 或 ```json）。
	if nl := strings.IndexByte(s, '\n'); nl >= 0 {
		s = s[nl+1:]
	} else {
		s = strings.TrimPrefix(s, "```")
	}
	if idx := strings.LastIndex(s, "```"); idx >= 0 {
		s = s[:idx]
	}
	return strings.TrimSpace(s)
}

// ExtractJSONObject 返回文本里第一个 { 到最后一个 } 之间的片段（含两端花括号）。
//
// 没有成对花括号时 ok=false —— 调用方自行决定这是错误
// 还是「模型没给 JSON」的正常分支。
func ExtractJSONObject(raw string) (string, bool) {
	start := strings.Index(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start < 0 || end <= start {
		return "", false
	}
	return raw[start : end+1], true
}
