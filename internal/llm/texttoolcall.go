package llm

// 模型把工具调用写进正文时的兜底解析。
//
// 对应参考实现 `src/llm_models/text_tool_call.py`（406 行）。
//
// # 为什么需要它
//
// 规范的 OpenAI 兼容端点会把工具调用放在 `tool_calls` 字段里。
// 但对接本地模型 / 中转端点 / 部分开源模型时，常见这些形态：
//
//	<tool_call>{"name":"reply","arguments":{...}}</tool_call>
//	<|DSML|function_calls><|DSML|invoke name="reply">...</|DSML|invoke>
//	{"tool_use":{"name":"reply","input":{...}}}
//
// 这些模型**确实想调工具**，只是没用标准字段。不兜底时这一轮的
// `tool_calls` 是空的，于是走「无工具调用」分支 —— 模型的话变成
// 一段没人看的正文，用户看到的是「机器人不理我」。
//
// # 与参考的差异（如实列出）
//
// 参考用 ElementTree 建完整 XML 树，支持嵌套对象参数、数组 item 标签、
// 属性值字符串化、参数 schema 校验、以及「代码引用范围内的标签不算」。
// 我们只实现**三种最常见形态**的扁平解析：
//
//	1. 独立 XML 标签：`<tool_call>` / `<tool_use>` / `<function_call>` 容器
//	2. `invoke` 形态：`<invoke name="X"><parameter name="k">v</parameter></invoke>`
//	   （含 `<|DSML|` 前缀变体）
//	3. JSON 形态：正文里一个含 `name` + `arguments`/`parameters`/`input` 的对象
//
// 不实现嵌套对象/数组参数（模型真要传嵌套结构时会退化成字符串，
// 由工具的参数修复流程（repair.go）兜）。理由：这是**兜底**路径，
// 不是主路径 —— 主路径永远是标准 `tool_calls`。为了兜底把 400 行
// XML 语义搬全，维护成本高于收益。
//
// # 一条硬约束
//
// **解析失败时返回空调用，绝不抛错**。兜底路径出错不该让整轮思考失败 ——
// 那比「这一轮当无工具调用处理」更糟（用户会看到机器人完全没反应）。

import (
	"encoding/json"
	"regexp"
	"strings"
)

// TextToolCall 是从正文里解析出来的一次工具调用。
type TextToolCall struct {
	Name string
	// Arguments 是已解析成 map 的参数。
	Arguments map[string]any
}

// textToolCallBlock 匹配一个「独立工具调用块」。
//
// 三种容器名都要覆盖：Anthropic 用 tool_use，OpenAI 生态用 tool_call，
// 部分模型用 function_call。DSML 前缀（`<|DSML|tool_call>`）也在这里吃掉。
var textToolCallBlock = regexp.MustCompile(
	`(?s)<\|?[｜|]?\s*(?:DSML)?[｜|]?\s*(tool_call|tool_use|function_call)\s*>\s*(.*?)\s*<\s*/?\s*[｜|]?\s*(?:DSML)?[｜|]?\s*(?:tool_call|tool_use|function_call)\s*>`)

// textToolInvokeBlock 匹配 `invoke` 形态（可能在 function_calls 容器里）。
var textToolInvokeBlock = regexp.MustCompile(
	`(?s)<[^>]*?invoke\s+name\s*=\s*"([^"]+)"\s*>(.*?)<\s*/?\s*[^>]*?invoke\s*>`)

// textToolParamTag 匹配 invoke 里的 `<parameter name="k">v</parameter>`。
var textToolParamTag = regexp.MustCompile(
	`(?s)<[^>]*?parameter\s+name\s*=\s*"([^"]+)"\s*>(.*?)<\s*/?\s*[^>]*?parameter\s*>`)

// textToolEmptyContainer 匹配**解析后残留的**空容器标签。
//
// 为什么需要它：invoke 被移除之后，外层 `<function_calls>...</function_calls>`
// 只剩一对空标签（DSML 形态尤其明显）。留着它们会让模型看到
// 「上一轮我写了一对空容器」—— 而那段会进历史、被当成示范。
//
// 只匹配**内容为纯空白**的容器：非空的说明里面还有别的东西
// （可能是正文），那不能删。
var textToolEmptyContainer = regexp.MustCompile(
	`(?s)<[^>]*?(?:function_calls|function_call|calls|tool_call|tool_use)[^>]*>\s*<\s*/[^>]*?>`)

// ExtractTextToolCalls 从正文里解析工具调用，返回清理后的正文与调用列表。
//
// 与参考 `parse_text_tool_calls` 的契约一致：**调用块从正文里移除**。
// 不移除的话，模型看到自己上一轮的调用块还在正文里，会学着继续写 ——
// 而那是「指令回声」那类自我强化的源。
func ExtractTextToolCalls(text string) (string, []TextToolCall) {
	if strings.TrimSpace(text) == "" {
		return text, nil
	}

	var calls []TextToolCall
	cleaned := text

	// 形态一：独立 JSON 容器。
	cleaned = textToolCallBlock.ReplaceAllStringFunc(cleaned, func(block string) string {
		sub := textToolCallBlock.FindStringSubmatch(block)
		if len(sub) < 3 {
			return block
		}
		if call, ok := parseToolCallJSON(sub[2]); ok {
			calls = append(calls, call)
			// 解析成功才移除；失败时保留原文，让日志/推理记录里能看见
			// 模型到底写了什么（否则排查时只能猜）。
			return ""
		}
		return block
	})

	// 形态二：invoke + parameter。
	cleaned = textToolInvokeBlock.ReplaceAllStringFunc(cleaned, func(block string) string {
		sub := textToolInvokeBlock.FindStringSubmatch(block)
		if len(sub) < 3 {
			return block
		}
		name := strings.TrimSpace(sub[1])
		if name == "" {
			return block
		}
		args := map[string]any{}
		for _, m := range textToolParamTag.FindAllStringSubmatch(sub[2], -1) {
			if len(m) < 3 {
				continue
			}
			key := strings.TrimSpace(m[1])
			if key == "" {
				continue
			}
			args[key] = coerceTextValue(strings.TrimSpace(m[2]))
		}
		calls = append(calls, TextToolCall{Name: name, Arguments: args})
		return ""
	})

	// 形态三：正文里一个裸 JSON 对象（`{"name":...,"arguments":...}`）。
	//
	// 只在前面两种都没命中时才试 —— 一个正常的正文里可能就有 JSON
	// （群里在讨论配置），把它当工具调用会误执行。
	// 这条限制是刻意的：宁可漏一个形态，不可误判一次。
	if len(calls) == 0 {
		if call, ok := parseBareJSONToolCall(cleaned); ok {
			calls = append(calls, call)
			cleaned = ""
		}
	}

	if len(calls) == 0 {
		return text, nil
	}

	// 清掉解析后残留的空容器（见 textToolEmptyContainer 的说明）。
	//
	// 循环两轮：嵌套容器（`<calls><function_calls>...`）在第一次
	// 替换后才会变成「空容器」，一轮替换吃不完。
	for i := 0; i < 2; i++ {
		next := textToolEmptyContainer.ReplaceAllString(cleaned, "")
		if next == cleaned {
			break
		}
		cleaned = next
	}
	return strings.TrimSpace(cleaned), calls
}

// parseToolCallJSON 解析 `<tool_call>` 容器里的 JSON。
//
// 兼容三种键名组合（各生态的叫法不同）：
//
//	{"name": "...", "arguments": {...}}
//	{"name": "...", "parameters": {...}}
//	{"type":"function","function":{"name":"...","arguments":"{...}"}}
func parseToolCallJSON(raw string) (TextToolCall, bool) {
	obj, ok := decodeJSONObject(raw)
	if !ok {
		return TextToolCall{}, false
	}

	// 形态：{"type":"function","function":{...}}
	if fn, ok := obj["function"].(map[string]any); ok {
		obj = fn
	}

	name, _ := obj["name"].(string)
	if strings.TrimSpace(name) == "" {
		// 有些模型用 `tool_name`。
		name, _ = obj["tool_name"].(string)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return TextToolCall{}, false
	}

	for _, key := range []string{"arguments", "parameters", "input", "args"} {
		if args, ok := coerceArguments(obj[key]); ok {
			return TextToolCall{Name: name, Arguments: args}, true
		}
	}
	// 没有参数键：当作无参调用（工具可能确实无参，如 list）。
	return TextToolCall{Name: name, Arguments: map[string]any{}}, true
}

// parseBareJSONToolCall 在整段正文里找「唯一一个」像工具调用的 JSON 对象。
//
// 判据刻意严格：必须同时有 name 与 arguments/parameters/input 之一。
// 只有 name 的 JSON（比如群里讨论的一个配置片段）不算。
func parseBareJSONToolCall(text string) (TextToolCall, bool) {
	s := strings.TrimSpace(text)
	if !strings.HasPrefix(s, "{") || !strings.HasSuffix(s, "}") {
		return TextToolCall{}, false
	}
	obj, ok := decodeJSONObject(s)
	if !ok {
		return TextToolCall{}, false
	}
	name, _ := obj["name"].(string)
	if strings.TrimSpace(name) == "" {
		return TextToolCall{}, false
	}
	for _, key := range []string{"arguments", "parameters", "input"} {
		if _, exists := obj[key]; !exists {
			continue
		}
		if call, ok := parseToolCallJSON(s); ok {
			return call, true
		}
	}
	return TextToolCall{}, false
}

// decodeJSONObject 解一个 JSON 对象。
func decodeJSONObject(raw string) (map[string]any, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return nil, false
	}
	return obj, true
}

// coerceArguments 把参数值的几种形态归一成 map。
//
// 模型可能给：
//   - 对象：直接用
//   - JSON 字符串：再解一次（最常见，标准 OpenAI 就是这个形态）
//   - nil/缺失：返回 ok=false 让调用方试下一个键
func coerceArguments(raw any) (map[string]any, bool) {
	switch v := raw.(type) {
	case map[string]any:
		return v, true
	case string:
		if obj, ok := decodeJSONObject(v); ok {
			return obj, true
		}
	}
	return nil, false
}

// coerceTextValue 把 XML 参数里的文本值转成合适的 JSON 类型。
//
// 参考 `_parse_argument` 会按 schema 决定类型；我们没有 schema（这是兜底层，
// 工具声明的 schema 在 registry 侧），所以按内容猜：
// `true`/`false`/数字/JSON 对象或数组能解就解，否则保留字符串。
//
// 猜错的代价很小：工具的 `Decode` 会把 `"60"` 也当成 60（json.Unmarshal
// 对 number 字段接受字符串形态会失败，但我们的工具参数解析有 repair 流程）。
func coerceTextValue(s string) any {
	switch s {
	case "true":
		return true
	case "false":
		return false
	case "null":
		return nil
	}
	// 数字。
	if isNumeric(s) {
		var f float64
		if err := json.Unmarshal([]byte(s), &f); err == nil {
			return f
		}
	}
	// JSON 对象/数组。
	if strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") {
		var v any
		if err := json.Unmarshal([]byte(s), &v); err == nil {
			return v
		}
	}
	return s
}

// isNumeric 判断是否是一个纯数字字符串（含负号与小数点）。
func isNumeric(s string) bool {
	if s == "" {
		return false
	}
	dot := false
	for i, r := range s {
		switch {
		case r >= '0' && r <= '9':
		case (r == '-' || r == '+') && i == 0:
		case r == '.' && !dot:
			dot = true
		default:
			return false
		}
	}
	return true
}