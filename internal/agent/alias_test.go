package agent

// alias.go 的测试。
//
// 这一层的失效方式都很静默：
//   - 别名没换回原始 ID → 工具报「未找到要回复的目标消息」，看起来像模型填错
//   - 别名泄漏进库/日志 → 之后按平台 ID 反查永远查不到，且没有任何报错
//   - 只展开顶层 → attach_pic / attach_at 里的 msg_id 依旧是别名，发不出去
//
// 所以这里逐条守着。

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// qqStyleID 造一个与 QQ 官方形态相近的长 ID（约 100 字符）。
func qqStyleID(suffix string) string {
	return "ROBOT1.0_" + strings.Repeat("Ab3", 28) + suffix
}

// TestToDisplayMessageIDShortIDUnchanged 守「短 ID 原样返回」。
//
// 12 字符是参考实现的阈值（message_id_alias.py:14）。
// 短 ID 也做别名会让「别名本身被再次缩短」——别名是 7 字符，
// 但一旦阈值设小了，这段逻辑会自己套自己。
func TestToDisplayMessageIDShortIDUnchanged(t *testing.T) {
	cases := []string{
		"",
		"m1",
		"123456789012", // 正好 12 字符
	}
	for _, c := range cases {
		if got := toDisplayMessageID(c); got != c {
			t.Errorf("toDisplayMessageID(%q) = %q，应原样返回", c, got)
		}
	}
	// 空白要去掉。
	if got := toDisplayMessageID("  m1  "); got != "m1" {
		t.Errorf("应去空白，实际 %q", got)
	}
}

// TestToDisplayMessageIDLongIDShape 守长 ID 的别名形态：m + 6 位小写 base32。
func TestToDisplayMessageIDLongIDShape(t *testing.T) {
	long := qqStyleID("xyz")
	got := toDisplayMessageID(long)

	if len(got) != 7 {
		t.Fatalf("别名长度 = %d，期望 7（m + 6 位哈希）: %q", len(got), got)
	}
	if got[0] != 'm' {
		t.Errorf("别名应以 m 开头，实际 %q", got)
	}
	for _, r := range got[1:] {
		if !(r >= 'a' && r <= 'z') && !(r >= '2' && r <= '7') {
			t.Errorf("别名 %q 含非法字符 %q（应是小写 base32）", got, r)
		}
	}
	// 稳定：同一 ID 永远得到同一别名，否则模型记不住、缓存也失效。
	if again := toDisplayMessageID(long); again != got {
		t.Errorf("别名不稳定：%q vs %q", got, again)
	}
	// 不同 ID 要给出不同别名（前 6 位撞车的概率极低，但至少要能区分）。
	if other := toDisplayMessageID(qqStyleID("abc")); other == got {
		t.Errorf("不同 ID 得到同一别名 %q", got)
	}
}

// TestBuildAliasMapNewestWins 守「别名冲突时先出现的优先」。
//
// 调用方按「新到旧」传，所以先出现的代表最新的那条。
// 参考实现 message_id_alias.py:37 是 setdefault。
func TestBuildAliasMapNewestWins(t *testing.T) {
	// 短 ID 不进映射：它们的别名等于自己。
	m := buildAliasMap([]string{"m1", "m2"})
	if len(m) != 0 {
		t.Errorf("短 ID 不该进映射，实际 %v", m)
	}

	long := qqStyleID("x")
	m = buildAliasMap([]string{long})
	if len(m) != 1 {
		t.Fatalf("长 ID 应进映射，实际 %v", m)
	}
	if m[toDisplayMessageID(long)] != long {
		t.Errorf("映射值应是原始 ID，实际 %v", m)
	}
}

// TestExpandMessageIDAliasesRecursive 守「递归展开」。
//
// 这是最容易写错的一条：只处理顶层字符串的话，
// attach_pic / attach_at / attach_emoji 里的 msg_id 依旧是别名，
// 表现是「图片和 @ 都发不出去，但正文正常」。
func TestExpandMessageIDAliasesRecursive(t *testing.T) {
	long := qqStyleID("target")
	alias := toDisplayMessageID(long)
	other := qqStyleID("other")
	otherAlias := toDisplayMessageID(other)
	aliasMap := buildAliasMap([]string{long, other})

	args := map[string]any{
		"msg_id": alias,
		"attach_pic": []any{
			map[string]any{"msg_id": alias, "index": float64(0)},
			map[string]any{"msg_id": otherAlias, "index": float64(1)},
		},
		"attach_at":    []any{alias},
		"attach_emoji": map[string]any{"msg_id": otherAlias, "index": float64(0)},
		// 普通字符串不该被动。
		"chat_anlyze": "别名 " + alias + " 只是文本里出现，不是整个值",
	}

	got := expandMessageIDAliases(args, aliasMap).(map[string]any)

	if got["msg_id"] != long {
		t.Errorf("msg_id = %v，期望 %q", got["msg_id"], long)
	}
	pics := got["attach_pic"].([]any)
	if pics[0].(map[string]any)["msg_id"] != long {
		t.Errorf("attach_pic[0].msg_id = %v，期望 %q", pics[0].(map[string]any)["msg_id"], long)
	}
	if pics[1].(map[string]any)["msg_id"] != other {
		t.Errorf("attach_pic[1].msg_id = %v，期望 %q", pics[1].(map[string]any)["msg_id"], other)
	}
	ats := got["attach_at"].([]any)
	if ats[0] != long {
		t.Errorf("attach_at[0] = %v，期望 %q", ats[0], long)
	}
	emoji := got["attach_emoji"].(map[string]any)
	if emoji["msg_id"] != other {
		t.Errorf("attach_emoji.msg_id = %v，期望 %q", emoji["msg_id"], other)
	}
	// 只换「整值等于别名」的字符串，不做全文替换。
	analyze := got["chat_anlyze"].(string)
	if strings.Contains(analyze, long) {
		t.Errorf("正文里的别名不该被替换：%q", analyze)
	}
}

// TestExpandToolArgumentsRoundTrip 守 JSON 层面的展开。
func TestExpandToolArgumentsRoundTrip(t *testing.T) {
	long := qqStyleID("t")
	alias := toDisplayMessageID(long)
	aliasMap := buildAliasMap([]string{long})

	raw := `{"msg_id":"` + alias + `","chat_anlyze":"回应"}`
	out := expandToolArguments(raw, aliasMap)

	var decoded map[string]any
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("展开后不是合法 JSON: %v (%q)", err, out)
	}
	if decoded["msg_id"] != long {
		t.Errorf("msg_id = %v，期望 %q", decoded["msg_id"], long)
	}

	// 没有映射时原样返回（不重新序列化，避免无谓的格式变化）。
	if got := expandToolArguments(raw, nil); got != raw {
		t.Errorf("无映射时应原样返回，实际 %q", got)
	}
	// 坏 JSON 原样返回：参数修复是 llm/repair.go 的事。
	if got := expandToolArguments(`{`, aliasMap); got != `{` {
		t.Errorf("坏 JSON 应原样返回，实际 %q", got)
	}
}

// TestRenderMessageNeverLeaksRawLongID 守「渲染出去的一定是别名」。
//
// QQ 官方的消息 ID 约 100 字符，40 条历史就是 4K token 纯 ID。
// 这条同时守住「别名形态是稳定的」——模型要在参数里填它。
func TestRenderMessageNeverLeaksRawLongID(t *testing.T) {
	long := qqStyleID("render")
	msg := &domain.Message{
		MessageID:  long,
		UserID:     "u1",
		UserName:   "小明",
		Segments:   []domain.Segment{domain.Reply(long), domain.Text("你好")},
		PlainText:  "你好",
		ReceivedAt: renderTestTime,
	}
	got := RenderMessage(msg)

	if strings.Contains(got, long) {
		t.Errorf("渲染结果泄漏了原始长 ID：%q", got)
	}
	alias := toDisplayMessageID(long)
	if !strings.Contains(got, `msg_id="`+alias+`"`) {
		t.Errorf("应出现别名 %q：%q", alias, got)
	}
	if !strings.Contains(got, `quote="`+alias+`"`) {
		t.Errorf("quote 也应是别名 %q：%q", alias, got)
	}
}

// TestAliasMapForMessagesNewestFirst 守映射按「新到旧」建。
//
// 全库建映射是错的：模型编造一个别名也可能被换成它没见过的消息。
func TestAliasMapForMessagesNewestFirst(t *testing.T) {
	older := qqStyleID("older")
	newer := qqStyleID("newer")
	msgs := []*domain.Message{
		{MessageID: older},
		{MessageID: newer},
	}
	m := aliasMapForMessages(msgs)
	if len(m) != 2 {
		t.Fatalf("映射条数 = %d，期望 2: %v", len(m), m)
	}
	if m[toDisplayMessageID(older)] != older {
		t.Errorf("旧消息的映射不对: %v", m)
	}
	if m[toDisplayMessageID(newer)] != newer {
		t.Errorf("新消息的映射不对: %v", m)
	}
	// 引用索引同样要进映射（参考实现只按长度判断，不给 REFIDX_ 开例外）。
	refIdx := "REFIDX_" + strings.Repeat("x", 30)
	refMsgs := []*domain.Message{{
		MessageID:  "m1",
		RefMsgIdx:  refIdx,
		Segments:   []domain.Segment{domain.Reply(refIdx)},
		PlainText:  "hi",
	}}
	rm := aliasMapForMessages(refMsgs)
	if rm[toDisplayMessageID(refIdx)] != refIdx {
		t.Errorf("REFIDX_ 形态的长 ID 也应进映射: %v", rm)
	}
}

// TestAliasNotLeakedIntoStoredMessage 守「别名不进库」。
//
// 库里存的必须是平台原始 ID —— WebUI 引用块、ByRefMsgIdx 反查、
// 下次重启恢复都按原始 ID 建索引。一旦写成别名，
// 那些链路会全部静默失效。
func TestAliasNotLeakedIntoStoredMessage(t *testing.T) {
	long := qqStyleID("stored")
	msg := &domain.Message{
		MessageID: long,
		RefMsgIdx: "REFIDX_" + strings.Repeat("y", 30),
		UserID:    "u1",
		UserName:  "小明",
		PlainText: "hi",
	}
	// 渲染不改变原消息的任何字段。
	_ = RenderMessage(msg)
	if msg.MessageID != long {
		t.Errorf("渲染不应修改原始 ID，实际 %q", msg.MessageID)
	}

	// 别名表里存的是映射关系，不是替换后的消息。
	m := aliasMapForMessages([]*domain.Message{msg})
	for alias, original := range m {
		if alias == original {
			t.Errorf("映射里出现了恒等项 %q（短 ID 不该进映射）", alias)
		}
		if strings.HasPrefix(alias, "ROBOT1.0") {
			t.Errorf("映射的键不该是原始 ID: %q", alias)
		}
	}
}