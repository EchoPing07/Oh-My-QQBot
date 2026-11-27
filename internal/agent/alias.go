package agent

import (
	"crypto/sha1"
	"encoding/base32"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// 模型可见的消息 ID 短别名。
//
// 逐字照抄参考实现 refs/MaiBot/src/maisaka/context/message_id_alias.py。
//
// # 为什么需要
//
// QQ 官方的消息 ID 形如 `ROBOT1.0_<约 90 字符的 base64>`，整段放进上下文
// 会让输入 token 成倍增加：40 条历史 ≈ 4K token 纯 ID。
// 而且模型抄错一个字符，`reply` / `attach_pic` 里的 msg_id 就查不到。
//
// 参考实现的做法是：**展示给模型的** ID 换成 `m` + 6 位小写 base32(sha1)，
// 模型调用工具时再按当前聊天历史换回原始 ID；
// 数据库、日志与平台收发始终使用原始 ID。
//
// # 三条硬约束（抄的时候必须一起抄）
//
//  1. 不超过 12 字符的 ID（例如 NapCat 的数字 ID）原样显示 ——
//     这也保证别名本身不会被再次缩短（别名是 7 字符）。
//  2. 映射只按「本次请求实际发送过的历史」建，不能全库建：
//     否则模型编一个不存在的别名也可能被换成它没见过的消息。
//  3. 换回时必须递归：`attach_pic` / `attach_at` / `attach_emoji`
//     里的 msg_id 藏在数组与对象里，只处理顶层必然漏。
const (
	// maxPlainMessageIDLength 是不做别名的 ID 长度上限。
	// 对应参考实现 message_id_alias.py:14 的 MAX_PLAIN_MESSAGE_ID_LENGTH = 12。
	maxPlainMessageIDLength = 12
	// messageIDAliasPrefix 是别名的固定前缀。
	// 对应参考实现 message_id_alias.py:15 的 ALIAS_PREFIX = "m"。
	messageIDAliasPrefix = "m"
	// messageIDAliasHashLength 是别名的哈希长度。
	// 对应参考实现 message_id_alias.py:16 的 ALIAS_HASH_LENGTH = 6。
	messageIDAliasHashLength = 6
)

// DisplayMessageID 是 toDisplayMessageID 的导出版本。
//
// 给测试与 tools/ 下的探针用：它们要断言「模型看到的 ID 是哪个形态」，
// 而算别名是这套规则的一部分（重复实现一遍必然漂移）。
func DisplayMessageID(messageID string) string { return toDisplayMessageID(messageID) }

// toDisplayMessageID 返回展示给模型的 ID：长 ID 换成稳定别名，短 ID 原样返回。
//
// 逐字对齐参考实现 message_id_alias.py:19-26：
//
//	if len(normalized) <= 12: return normalized
//	digest = sha1(normalized)
//	return "m" + base32(digest).lower()[:6]
func toDisplayMessageID(messageID string) string {
	normalized := strings.TrimSpace(messageID)
	// 按 rune 数判断而不是字节数：Python 的 len(str) 数的是字符，
	// 参考实现 message_id_alias.py:23 就是 `len(normalized_message_id) <= 12`。
	// 用字节数会让含中文的 ID 提前触发别名，与参考行为不一致。
	if utf8.RuneCountInString(normalized) <= maxPlainMessageIDLength {
		return normalized
	}
	sum := sha1.Sum([]byte(normalized))
	encoded := base32.StdEncoding.EncodeToString(sum[:])
	encoded = strings.ToLower(encoded)
	if len(encoded) < messageIDAliasHashLength {
		return messageIDAliasPrefix + encoded
	}
	return messageIDAliasPrefix + encoded[:messageIDAliasHashLength]
}

// buildAliasMap 按给定顺序建立「别名 → 原始 ID」映射。
//
// 语义与参考实现 message_id_alias.py:29-38 一致：
//   - 长 ID 才有别名（短 ID 的别名等于自己，不进映射）
//   - **别名冲突时先出现的优先**（setdefault），所以调用方要按「新到旧」传
//
// 「新的优先」的实际意义：同一会话里同名冲突（sha1 前 6 位撞车）时，
// 模型指的显然是它最近看到的那个。
func buildAliasMap(messageIDs []string) map[string]string {
	aliasMap := make(map[string]string, len(messageIDs))
	for _, raw := range messageIDs {
		id := strings.TrimSpace(raw)
		alias := toDisplayMessageID(id)
		if alias == id {
			continue
		}
		if _, exists := aliasMap[alias]; exists {
			continue
		}
		aliasMap[alias] = id
	}
	return aliasMap
}

// expandMessageIDAliases 递归地把工具参数里等于别名的字符串换回原始 ID。
//
// 逐字对齐参考实现 message_id_alias.py:41-52：
// 字符串 → 查表；map → 逐值递归；list → 逐项递归；其余原样返回。
//
// 注意作用域：它换的是**字符串内容恰好等于别名**的值，
// 所以顺手覆盖了 `attach_pic[].msg_id`、`attach_at[]`、
// `attach_emoji.msg_id` 这些嵌在数组/对象里的字段 ——
// 只处理顶层的话，「引用某条消息」的参数会带着别名发给平台，发不出去。
func expandMessageIDAliases(value any, aliasMap map[string]string) any {
	if len(aliasMap) == 0 {
		return value
	}
	switch v := value.(type) {
	case string:
		if expanded, ok := aliasMap[strings.TrimSpace(v)]; ok {
			return expanded
		}
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = expandMessageIDAliases(item, aliasMap)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = expandMessageIDAliases(item, aliasMap)
		}
		return out
	default:
		return value
	}
}

// expandToolArguments 把工具调用参数（JSON 字符串）里的别名换成原始 ID。
//
// 解析失败时原样返回：参数修复与校验在别处（llm/repair.go 与各工具自己），
// 这里只做「能换就换」。硬失败会让一个坏参数连带丢失全部工具的调用机会。
func expandToolArguments(raw string, aliasMap map[string]string) string {
	if len(aliasMap) == 0 || strings.TrimSpace(raw) == "" {
		return raw
	}
	var decoded any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return raw
	}
	expanded := expandMessageIDAliases(decoded, aliasMap)
	body, err := json.Marshal(expanded)
	if err != nil {
		return raw
	}
	return string(body)
}

// aliasMapForMessages 按「新到旧」为一批消息建别名映射。
//
// 顺序与参考实现 runtime.py:1126-1132 的
// `reversed(self._chat_history)` 一致：最后一个参数最新，
// 所以从尾部往前传。
func aliasMapForMessages(messages []*domain.Message) map[string]string {
	ids := make([]string, 0, len(messages))
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m == nil {
			continue
		}
		if id := strings.TrimSpace(m.MessageID); id != "" {
			ids = append(ids, id)
		}
		// 引用索引同样按长度处理（参考只按长度判断，不为 REFIDX_ 开例外）。
		// 漏了它，「引用某条消息」的参数会被模型填成别名而发不出去。
		for _, quoteID := range QuoteIDs(m) {
			if q := strings.TrimSpace(quoteID); q != "" {
				ids = append(ids, q)
			}
		}
		if idx := strings.TrimSpace(m.RefMsgIdx); idx != "" {
			ids = append(ids, idx)
		}
	}
	return buildAliasMap(ids)
}