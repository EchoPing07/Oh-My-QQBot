package llm

import (
	"encoding/json"
)

// 工具参数按声明过滤。
//
// 参考实现 core/tooling.py:22-49 的 filter_tool_arguments：
// 只保留 schema 里声明过的键，值本身原样不做任何转换。
// 消费点在 maisaka/tool_arguments.py:10-31，作用于「写入上下文之前」。
//
// 我们为什么需要：模型的工具参数是多塞的 —— glm-5.3-flash 会把
// reply_reference 输出两次（AGENTS 第 3 条），也有些模型爱加
// `explanation` 这类自己发明的字段。原来这些键原样反序列化进工具
// （tool/registry.go:57-62 的 Invocation.Decode），工具自己忽略或报错。
// 忽略还好，报错就会白烧一轮 —— 而根因只是模型多写了一个字段。
//
// 实现范围：只做「按 schema properties 白名单递归过滤」。
// 参考还处理 $ref / patternProperties / allOf-anyOf-oneOf / additionalProperties，
// 我们的工具 schema 都是自己写的内联对象（tool/*.go 的 objectSchema），
// 一个都不用到，引入那套遍历只会增加无人覆盖的分支。
// 遇到这四类关键字时**跳过过滤**（保守：宁可放过，不可错删真实参数）。

// FilterToolArguments 按 schema 过滤参数里未声明的键。
//
// schema 是工具声明的 parameters（形如 {"type":"object","properties":{...}}）。
// schema 为空或不是对象时原样返回 —— 不知道声明了什么就不能删东西。
//
// 返回过滤后的 JSON 串；输入无法解析时原样返回（参数修复是 repair.go 的事，
// 这里不做第二次修复，避免两层修出来的东西都对不上原始意图）。
func FilterToolArguments(raw string, schema map[string]any) string {
	if len(schema) == 0 {
		return raw
	}
	filtered, changed := filterJSONBySchema([]byte(raw), schema)
	if !changed {
		return raw
	}
	return filtered
}

// filterJSONBySchema 递归过滤一段 JSON 文本，返回过滤后的串与是否改动过。
func filterJSONBySchema(raw []byte, schema map[string]any) (string, bool) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", false
	}
	out, changed := filterValue(v, schema)
	if !changed {
		return "", false
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// filterValue 按 schema 过滤单个值。
func filterValue(v any, schema map[string]any) (any, bool) {
	if len(schema) == 0 {
		return v, false
	}
	// 出现这几类关键字时放弃过滤：它们的语义是「允许额外字段」，
	// 而我们的实现在拼不出来时宁可放过。
	if !schemaFilterable(schema) {
		return v, false
	}

	switch typed := v.(type) {
	case map[string]any:
		return filterObject(typed, schema)
	case []any:
		return filterArray(typed, schema)
	default:
		return v, false
	}
}

// schemaFilterable 判断这个 schema 节点能否安全地按白名单过滤。
func schemaFilterable(schema map[string]any) bool {
	if _, ok := schema["$ref"]; ok {
		return false
	}
	if _, ok := schema["patternProperties"]; ok {
		return false
	}
	for _, kw := range []string{"allOf", "anyOf", "oneOf"} {
		if _, ok := schema[kw]; ok {
			return false
		}
	}
	// additionalProperties 为 true 或对象 = 允许任意键，不能过滤。
	switch ap := schema["additionalProperties"].(type) {
	case bool:
		if ap {
			return false
		}
	case map[string]any:
		return false
	}
	return true
}

// filterObject 过滤对象里未声明的键。
func filterObject(obj map[string]any, schema map[string]any) (any, bool) {
	props, hasProps := schema["properties"].(map[string]any)
	if !hasProps {
		// 没有 properties 声明就无从判断白名单，原样返回。
		return obj, false
	}

	out := make(map[string]any, len(obj))
	changed := false
	for key, value := range obj {
		childSchema, declared := props[key].(map[string]any)
		if !declared {
			// 未声明的键：删掉。这就是 filter_tool_arguments 的全部作用。
			changed = true
			continue
		}
		if filtered, sub := filterValue(value, childSchema); sub {
			out[key] = filtered
			changed = true
			continue
		}
		out[key] = value
	}
	if !changed {
		return obj, false
	}
	return out, true
}

// filterArray 对数组元素按 items schema 逐个过滤。
func filterArray(items []any, schema map[string]any) (any, bool) {
	itemSchema, ok := schema["items"].(map[string]any)
	if !ok {
		return items, false
	}
	out := make([]any, len(items))
	changed := false
	for i, item := range items {
		if filtered, sub := filterValue(item, itemSchema); sub {
			out[i] = filtered
			changed = true
			continue
		}
		out[i] = item
	}
	if !changed {
		return items, false
	}
	return out, true
}

// toolSchemaByName 从请求的工具清单里取某个工具的参数 schema。
//
// 工具名重复时取第一个（注册表本身不允许重名，这里是防御性写法）。
func toolSchemaByName(defs []ToolDefinition, name string) map[string]any {
	for _, def := range defs {
		if def.Function.Name == name {
			return def.Function.Parameters
		}
	}
	return nil
}
