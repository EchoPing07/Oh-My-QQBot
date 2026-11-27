package tool

import (
	"context"
	"strings"
)

// QueryPersonProfileTool 查询人物画像。
//
// 对应 MaiBot builtin_tool/query_person_profile.py（1.4.8 新增）。
//
// 它与「每轮自动注入画像」（agent/profile.go）不是替代关系：
// 自动注入只覆盖**本轮正在说话的人**（微信群里有几十个人，全量注入会淹没上下文），
// 而工具让模型能主动查「刚才提到的那个人」——例如别人说「上次小红说的那个」。
//
// schema 逐字照抄参考实现 query_person_profile.py:15-42。
type QueryPersonProfileTool struct{}

// NewQueryPersonProfileTool 创建人物画像查询工具。
func NewQueryPersonProfileTool() *QueryPersonProfileTool { return &QueryPersonProfileTool{} }

func (t *QueryPersonProfileTool) Name() string { return "query_person_profile" }

// Description 逐字对齐参考实现 query_person_profile.py:21。
func (t *QueryPersonProfileTool) Description() string {
	return "查询人物画像。当需要查询与某人的关系时使用。"
}

func (t *QueryPersonProfileTool) Schema() map[string]any {
	return objectSchema(map[string]any{
		"person_id": map[string]any{
			"type":        "string",
			"description": "内部人物ID；明确给出时填。",
		},
		"person_name": map[string]any{
			"type":        "string",
			"description": "名称/昵称/关键词；通常填这个。",
		},
		"limit": map[string]any{
			"type":        "integer",
			"description": "证据上限。",
			"default":     PersonProfileLimitDefault,
		},
	}, nil)
}

func (t *QueryPersonProfileTool) Execute(_ context.Context, inv Invocation, rt Runtime) (Result, error) {
	var args struct {
		PersonID   string `json:"person_id"`
		PersonName string `json:"person_name"`
		Limit      int    `json:"limit"`
	}
	if err := inv.Decode(&args); err != nil {
		return ErrorResult("参数解析失败: %v", err), nil
	}

	personID := strings.TrimSpace(args.PersonID)
	personName := strings.TrimSpace(args.PersonName)
	// 两个都空直接失败。
	//
	// 逐字对齐参考实现 query_person_profile.py:99-103：
	// 「query_person_profile 需要提供 person_id 或 person_name 中的一个。」
	if personID == "" && personName == "" {
		return ErrorResult("query_person_profile 需要提供 person_id 或 person_name 中的一个。"), nil
	}

	limit := normalizeProfileLimit(args.Limit)
	if rt == nil {
		return ErrorResult("人物画像查询失败：运行时不可用。"), nil
	}

	profile, ok := rt.LookupPersonProfile(personID, personName, limit)
	if !ok {
		// 未命中也要说清是「查不到」，不能让模型以为工具坏了。
		// 参考实现同样走失败分支（query_person_profile.py:137-143）。
		return ErrorResult("未找到人物画像。"), nil
	}

	text := strings.TrimSpace(profile.ProfileText)
	if text == "" {
		// 逐字对齐参考实现 :145-152 的兜底文案。
		return TextResult("未找到可用的人物画像。"), nil
	}
	return TextResult(text), nil
}

// normalizeProfileLimit 归一 limit。
//
// 逐字对齐参考实现 query_person_profile.py:45-50：
//
//	return max(1, min(limit, 20))
//
// 0 / 负数 / 解析失败都按默认 8 处理（参考的 `int(raw_limit or DEFAULT)` 同义）。
func normalizeProfileLimit(raw int) int {
	if raw <= 0 {
		raw = PersonProfileLimitDefault
	}
	if raw < 1 {
		raw = 1
	}
	if raw > PersonProfileLimitMax {
		raw = PersonProfileLimitMax
	}
	return raw
}

// ExtractProfileTraits 从画像正文里取前 8 行作为要点。
//
// 对应参考实现 query_person_profile.py:53-64 的 _extract_traits：
// 逐行 strip 掉前导 `-` 与空白，最多 8 条。
//
// 目前只用于测试与将来的结构化返回（我们的 Result 没有 structured_content），
// 保留它是为了让「参考实现有这个语义」在代码里可见，
// 避免以后有人以为应该照着画像原文整段给模型。
func ExtractProfileTraits(profileText string) []string {
	traits := make([]string, 0, 8)
	for _, line := range strings.Split(profileText, "\n") {
		clean := strings.TrimSpace(line)
		clean = strings.TrimSpace(strings.TrimPrefix(clean, "-"))
		if clean != "" {
			traits = append(traits, clean)
		}
		if len(traits) >= 8 {
			break
		}
	}
	return traits
}

// 编译期断言：这几个工具都实现了 Tool 接口。
var (
	_ Tool = (*QueryPersonProfileTool)(nil)
	_ Tool = (*QueryMemoryTool)(nil)
	_ Tool = (*ReplyTool)(nil)
	_ Tool = (*WaitTool)(nil)
)