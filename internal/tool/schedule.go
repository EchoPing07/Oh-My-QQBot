package tool

// 日程工具：让机器人能「在特定时间点做某件事」。
//
// 对应参考实现 `src/maisaka/builtin_tool/schedule.py`
// + `src/services/schedules/`（store/repository/service 三件）。
//
// # 为什么需要它
//
// 参考的 1.4.4 changelog 把它列为主要功能：「麦麦现在可以设定一个日程
// 并在指定时间唤醒」。在此之前，模型表达不了「明天早上提醒我」
// 这类意图 —— 它只能 wait，而 wait 的生命周期不出这一轮思考。
//
// # 只做非 owner 的五个动作（刻意偏离）
//
// 参考按 `is_owner_chat(session_id)` 分两套 schema：
// 非 owner 有 add/list/update/cancel/complete 五个动作；
// owner 额外多 delete/trigger 两个，以及 kind/condition/evidence 三组参数
// （桌宠的「条件待办」与「桌面提醒」）。
//
// 我们没有「主人内部聊天」这个概念（不做桌宠，见 AGENTS 第四节），
// 所以恒等价于 owner=false。**schema 逐字照抄非 owner 分支**，
// 包括那句「新增必须填写未来时间。」与 `not: {required: [delay_seconds, due_at]}`。
//
// # 与参考的三处形态差异
//
//  1. 参考的 todo_id 是字符串（它的 store 用 uuid）；我们用 int64 的库 id，
//     但对外仍以字符串暴露 —— 保持与参考的参数形态一致，
//     模型不需要知道我们的 id 是数字。
//  2. 参考的 `due_at` 是 ISO 8601 字符串；我们接受同样的字符串，
//     解析失败时给出「格式应为 2006-01-02 15:04」这类可操作提示。
//  3. 参考的 `trigger_people` 从 `trigger_message_ids` 反查发起人；
//     我们一样按 msg_id 反查（不信任模型给的 user_id）。

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// ScheduleRuntime 是日程工具需要的**额外**运行时能力。
//
// 用接口断言而不是往 tool.Runtime 里加方法：只有日程工具需要这两项，
// 而 tool.Runtime 是所有工具共用的接口 —— 往里加只服务一个工具的
// 方法会让每个假实现都多写一个空方法（fake_runtime_test.go 就是被
// 这种东西撑大的）。断言失败时工具给出明确错误而不是 panic。
type ScheduleRuntime interface {
	// SessionName 返回当前会话显示名（可能为空）。
	SessionName() string
	// FindSourceMessage 按 msg_id 反查当前会话里的一条消息，
	// 返回发言人的 user_id 与显示名。找不到时 ok=false。
	FindSourceMessage(msgID string) (userID, name string, ok bool)
}

// ScheduleStore 是日程存储的最小接口。
//
// 用接口而不是直接依赖 *store.ScheduleRepo：工具单测里要能注入假存储，
// 而真存储需要一个完整的 SQLite（tool 包不该为此连库）。
type ScheduleStore interface {
	Create(ctx context.Context, s *store.Schedule) (int64, error)
	List(ctx context.Context, sessionID string, includeCompleted bool, limit int) ([]*store.Schedule, error)
	Get(ctx context.Context, id int64) (*store.Schedule, error)
	Update(ctx context.Context, id int64, p store.SchedulePatch) error
	SetStatus(ctx context.Context, id int64, status string) error
}

// maxScheduleTextRunes 是事项内容的长度上限。
//
// 逐字对齐参考 schedule.py:31 的 `"maxLength": 200`。
// 按 rune 而不是 byte：中文 200 字约 600 字节，按 byte 切会把
// 「200 字」变成「67 个汉字」。
const maxScheduleTextRunes = 200

// ScheduleTool 是日程工具。
type ScheduleTool struct {
	store ScheduleStore
}

// NewScheduleTool 创建日程工具。
//
// st 是日程存储（生产传 *store.ScheduleRepo，单测传假实现）。
func NewScheduleTool(st ScheduleStore) *ScheduleTool {
	return &ScheduleTool{store: st}
}

// schedRT 从通用运行时里取出日程需要的那部分能力。
//
// 返回 ok=false 时调用方给明确错误 —— 单测里的假 Runtime 没有实现它，
// 那种情况下「日程不可用」比 panic 好。
func schedRT(rt Runtime) (ScheduleRuntime, bool) {
	if rt == nil {
		return nil, false
	}
	sr, ok := rt.(ScheduleRuntime)
	return sr, ok
}

func (t *ScheduleTool) Name() string { return "schedule" }

// Description 逐字对齐参考 schedule.py:40-53 的**非 owner** 文案拼接结果。
//
// 参考是分段拼的（base + owner 追加 + 共同尾句），owner=false 时
// 实际文本是：
//
//	创建，查询或者修改日程，日程可以在定时唤起提醒，当需要在特定时间点做事时使用。
//	新增必须填写未来时间。
//	修改前先查询真实 todo_id；update 省略时间保留计划。创建日程只登记任务。
func (t *ScheduleTool) Description() string {
	return "创建，查询或者修改日程，日程可以在定时唤起提醒，当需要在特定时间点做事时使用。" +
		"新增必须填写未来时间。" +
		"修改前先查询真实 todo_id；update 省略时间保留计划。创建日程只登记任务。"
}

// Schema 逐字对齐参考 schedule.py:19-60 的非 owner 分支。
//
// 三个容易抄错的地方，都在这里写清：
//   - `action` 的 enum 只有五个（owner 才有 delete/trigger）；
//   - `text` 的 minLength/maxLength 是 1/200；
//   - 顶层有 `not: {required: [delay_seconds, due_at]}` ——
//     「二选一」不是靠 description 说的，是 schema 强制的。
//     少了它，模型同时填两个时我们的代码得自己判，而判漏了
//     就是「按哪个算」说不清。
func (t *ScheduleTool) Schema() map[string]any {
	props := map[string]any{
		"action": map[string]any{
			"type": "string",
			"enum": []string{"add", "list", "update", "cancel", "complete"},
		},
		"trigger_message_ids": map[string]any{
			"type":  "array",
			"items": map[string]any{"type": "string", "minLength": 1},
			"description": "用户发起日程时，填写每位发起人在当前聊天中的一条消息 ID，以记录姓名和平台用户 ID。" +
				"自主创建可省略；update 省略保留原记录，传列表替换，传空列表清除。",
		},
		"text": map[string]any{
			"type": "string", "minLength": 1, "maxLength": maxScheduleTextRunes,
			"description": "事项内容，add 必填",
		},
		"delay_seconds": map[string]any{
			"type": "number", "exclusiveMinimum": 0,
			"description": "多少秒后触发，与 due_at 二选一",
		},
		"due_at": map[string]any{
			"type":        "string",
			"description": "未来 ISO 8601 时间，建议带时区",
		},
		"todo_id": map[string]any{
			"type": "string", "minLength": 1,
			"description": "操作已有事项时填写查询返回的真实 id",
		},
		"include_completed": map[string]any{
			"type":        "boolean",
			"description": "list 时包含已完成或取消的事项，默认 false",
		},
	}
	out := objectSchema(props, []string{"action"})
	out["additionalProperties"] = false
	// 二选一：不能同时填 delay_seconds 与 due_at。
	out["not"] = map[string]any{"required": []string{"delay_seconds", "due_at"}}
	return out
}

// scheduleArgs 是参数。
//
// 指针表示「有没有填」：`delay_seconds = 0` 与不填是两件事
// （0 被 schema 的 exclusiveMinimum 挡住，但反序列化仍要先分得开）。
type scheduleArgs struct {
	Action            string   `json:"action"`
	TriggerMessageIDs []string `json:"trigger_message_ids"`
	Text              string   `json:"text"`
	DelaySeconds      *float64 `json:"delay_seconds"`
	DueAt             string   `json:"due_at"`
	TodoID            string   `json:"todo_id"`
	IncludeCompleted  bool     `json:"include_completed"`
}

// Execute 执行日程操作。
func (t *ScheduleTool) Execute(ctx context.Context, inv Invocation, rt Runtime) (Result, error) {
	var args scheduleArgs
	if err := inv.Decode(&args); err != nil {
		return TextResult("参数解析失败: " + err.Error()), nil
	}

	action := strings.TrimSpace(args.Action)
	if action == "" {
		return TextResult("缺少 action 参数"), nil
	}
	switch action {
	case "list", "add", "update", "cancel", "complete":
	default:
		return TextResult(fmt.Sprintf("当前聊天不支持此日程操作：%q（只支持 add / list / update / cancel / complete）", action)), nil
	}

	sr, ok := schedRT(rt)
	if !ok {
		return TextResult("日程功能不可用：当前运行时没有提供日程所需的能力"), nil
	}

	switch action {
	case "list":
		return t.doList(ctx, rt, args), nil
	case "add":
		return t.doAdd(ctx, sr, rt, args), nil
	case "update":
		return t.doUpdate(ctx, sr, rt, args), nil
	case "cancel":
		return t.doSetStatus(ctx, sr, rt, args, store.ScheduleCancelled), nil
	default: // complete
		return t.doSetStatus(ctx, sr, rt, args, store.ScheduleDone), nil
	}
}

// doList 列出当前会话的日程。
func (t *ScheduleTool) doList(ctx context.Context, rt Runtime, args scheduleArgs) Result {
	items, err := t.store.List(ctx, rt.SessionID(), args.IncludeCompleted, 50)
	if err != nil {
		return TextResult("查询日程失败: " + err.Error())
	}
	return TextResult(formatSchedules(items, args.IncludeCompleted))
}

// doAdd 新建日程。
func (t *ScheduleTool) doAdd(ctx context.Context, sr ScheduleRuntime, rt Runtime, args scheduleArgs) Result {
	text := strings.TrimSpace(args.Text)
	if text == "" {
		return TextResult("事项内容不能为空")
	}
	if len([]rune(text)) > maxScheduleTextRunes {
		return TextResult(fmt.Sprintf("事项内容最多 %d 字，当前 %d 字", maxScheduleTextRunes, len([]rune(text))))
	}

	dueMS, errMsg := resolveDue(args.DelaySeconds, args.DueAt, time.Now())
	if errMsg != "" {
		return TextResult(errMsg)
	}
	// 非 owner 分支：新增**必须**填写未来时间（schedule.py:54）。
	//
	// 这条不能放宽成「没填就当作纯待办」：参考的 owner 才有
	// 「记录无定时待办」的能力，而非 owner 的模型一旦能建无定时待办，
	// 就会把它当「备忘」用 —— 而那些备忘永远不会到期、也没人看。
	if dueMS == 0 {
		return TextResult("新增日程必须填写触发时间（delay_seconds 或 due_at）")
	}

	people := t.resolvePeople(sr, args.TriggerMessageIDs)

	id, err := t.store.Create(ctx, &store.Schedule{
		SessionID:     rt.SessionID(),
		SessionName:   sr.SessionName(),
		Text:          text,
		DueMS:         dueMS,
		Kind:          store.ScheduleKindBot,
		TriggerPeople: people,
	})
	if err != nil {
		return TextResult("创建日程失败: " + err.Error())
	}

	s, err := t.store.Get(ctx, id)
	if err != nil {
		return TextResult(fmt.Sprintf("日程已创建（id=%d），但读取回执失败: %v", id, err))
	}
	return TextResult("已创建日程：\n" + formatSchedule(s))
}

// doUpdate 修改日程。
func (t *ScheduleTool) doUpdate(ctx context.Context, sr ScheduleRuntime, rt Runtime, args scheduleArgs) Result {
	id, ok := parseScheduleID(args.TodoID)
	if !ok {
		return TextResult("请先查询并填写真实 todo_id")
	}

	patch := store.SchedulePatch{}
	if args.Text != "" {
		text := strings.TrimSpace(args.Text)
		if text == "" {
			return TextResult("事项内容不能为空")
		}
		if len([]rune(text)) > maxScheduleTextRunes {
			return TextResult(fmt.Sprintf("事项内容最多 %d 字", maxScheduleTextRunes))
		}
		patch.Text = &text
	}
	if args.DelaySeconds != nil || strings.TrimSpace(args.DueAt) != "" {
		dueMS, errMsg := resolveDue(args.DelaySeconds, args.DueAt, time.Now())
		if errMsg != "" {
			return TextResult(errMsg)
		}
		if dueMS == 0 {
			return TextResult("新的触发时间必须是未来时间")
		}
		patch.DueMS = &dueMS
	}
	// trigger_message_ids：省略 = 保留原记录，传列表 = 替换，传空列表 = 清除。
	//
	// 「省略」与「传空数组」在 JSON 里都是 len==0，分不开 ——
	// 所以只有**显式传了**（含空数组）才更新。这里用 nil 判断：
	// encoding/json 把缺失字段与 null 都解成 nil，而 `[]` 解成非 nil 的空切片。
	if args.TriggerMessageIDs != nil {
		patch.SetPeople = true
		patch.TriggerPeople = t.resolvePeople(sr, args.TriggerMessageIDs)
	}

	if patch.Text == nil && patch.DueMS == nil && !patch.SetPeople {
		return TextResult("没有要修改的内容（text / delay_seconds / due_at / trigger_message_ids 都没填）")
	}

	if err := t.store.Update(ctx, id, patch); err != nil {
		return TextResult(fmt.Sprintf("修改日程 %d 失败: %v（可能已完成或不存在，先 list 查一下）", id, err))
	}
	s, err := t.store.Get(ctx, id)
	if err != nil {
		return TextResult(fmt.Sprintf("已修改日程 %d，但读取回执失败: %v", id, err))
	}
	return TextResult("已修改日程：\n" + formatSchedule(s))
}

// doSetStatus 完成或取消。
func (t *ScheduleTool) doSetStatus(ctx context.Context, sr ScheduleRuntime, rt Runtime, args scheduleArgs, status string) Result {
	id, ok := parseScheduleID(args.TodoID)
	if !ok {
		return TextResult("请先查询并填写真实 todo_id")
	}
	if err := t.store.SetStatus(ctx, id, status); err != nil {
		return TextResult(fmt.Sprintf("操作日程 %d 失败: %v（可能已完成或不存在，先 list 查一下）", id, err))
	}
	label := "已完成"
	if status == store.ScheduleCancelled {
		label = "已取消"
	}
	return TextResult(fmt.Sprintf("日程 %d %s", id, label))
}

// resolvePeople 按 msg_id 反查发起人。
//
// 参考 schedule.py:110-126 的逻辑：把每个 msg_id 换成
// `{user_id, name}`，找不到就报错（**不信任模型给的 user_id**）。
//
// 我们放宽成「跳过找不到的」而不是整条失败：@ 只是锦上添花，
// 为了一个拼错的 msg_id 让整条日程建不起来不值。
// 代价是 `trigger_message_ids` 拼错时不会报错 —— 在回执里注明即可。
func (t *ScheduleTool) resolvePeople(sr ScheduleRuntime, msgIDs []string) []store.ScheduleTriggerPerson {
	if len(msgIDs) == 0 {
		return nil
	}
	out := make([]store.ScheduleTriggerPerson, 0, len(msgIDs))
	seen := make(map[string]struct{}, len(msgIDs))
	for _, id := range msgIDs {
		userID, name, ok := sr.FindSourceMessage(strings.TrimSpace(id))
		if !ok || userID == "" {
			continue
		}
		if _, dup := seen[userID]; dup {
			continue
		}
		seen[userID] = struct{}{}
		out = append(out, store.ScheduleTriggerPerson{UserID: userID, Name: name})
	}
	return out
}

// resolveDue 把 delay_seconds / due_at 归一成毫秒时间戳。
//
// 返回 (0, "") 表示两个都没填。返回 (0, errMsg) 表示格式错误。
//
// 参考 schedule.py:186-196 的 `_normalize` 做同样的事：两者二选一，
// due_at 用 `datetime.fromisoformat` 解析、要求是未来时间。
func resolveDue(delay *float64, dueAt string, now time.Time) (int64, string) {
	dueAt = strings.TrimSpace(dueAt)

	if delay != nil && dueAt != "" {
		// schema 的 `not` 已经挡住同时填，这里再挡一次：
		// 模型可能绕过 schema 直接调工具（测试、探针工具都会）。
		return 0, "delay_seconds 与 due_at 只能填一个"
	}

	if delay != nil {
		if *delay <= 0 {
			return 0, "delay_seconds 必须大于 0"
		}
		// 上限一年：更远的「提醒」几乎必然是模型算错了时间。
		if *delay > 365*24*3600 {
			return 0, "delay_seconds 太大（最多一年）"
		}
		return now.Add(time.Duration(*delay * float64(time.Second))).UnixMilli(), ""
	}

	if dueAt == "" {
		return 0, ""
	}

	t, err := parseScheduleTime(dueAt, now.Location())
	if err != nil {
		return 0, err.Error()
	}
	if !t.After(now) {
		return 0, fmt.Sprintf("due_at 必须是未来时间（现在 %s，填的是 %s）",
			now.Format("2006-01-02 15:04"), t.Format("2006-01-02 15:04"))
	}
	return t.UnixMilli(), ""
}

// parseScheduleTime 解析模型给出的时间字符串。
//
// 接受 ISO 8601 的几种常见形态以及「2006-01-02 15:04」这种无时区写法。
// 无时区时按本地时区解释 —— 模型说「明天早上八点」指的是用户所在时区，
// 不是 UTC。这一点必须写清，否则「八点的提醒十二点才响」。
func parseScheduleTime(s string, loc *time.Location) (time.Time, error) {
	layouts := []string{
		time.RFC3339,          // 2026-11-28T08:00:00+08:00
		time.RFC3339Nano,      // 带纳秒
		"2006-01-02T15:04:05", // 无时区
		"2006-01-02T15:04",    // 无时区、无秒
		"2006-01-02 15:04:05", // 空格分隔
		"2006-01-02 15:04",    // 空格分隔、无秒
		"2006-01-02",          // 只有日期
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf(
		"due_at 格式无法解析：%q。请用 ISO 8601（如 2026-11-28T08:00:00+08:00）或 %q",
		s, "2006-01-02 15:04")
}

// parseScheduleID 把字符串 id 解析成 int64。
//
// 对外用字符串是为了与参考的参数形态一致（参考用 uuid），
// 内部是自增主键 —— 模型不需要知道这个差别。
func parseScheduleID(raw string) (int64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// formatSchedules 渲染日程列表。
//
// 用 JSON 而不是自然语言列表：模型要从中读 todo_id 做后续操作，
// 结构化输出比「1. xxx（明天八点）」可靠得多 ——
// 后者需要模型再从自然语言里把 id 抠出来。
func formatSchedules(items []*store.Schedule, includeCompleted bool) string {
	if len(items) == 0 {
		if includeCompleted {
			return "当前聊天没有日程。"
		}
		return "当前聊天没有待办日程。"
	}
	out := make([]map[string]any, 0, len(items))
	for _, s := range items {
		out = append(out, scheduleToMap(s))
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return "渲染日程失败: " + err.Error()
	}
	return "日程列表：\n" + string(raw)
}

// formatSchedule 渲染单条日程。
func formatSchedule(s *store.Schedule) string {
	raw, err := json.Marshal(scheduleToMap(s))
	if err != nil {
		return fmt.Sprintf("id=%d %s", s.ID, s.Text)
	}
	return string(raw)
}

// scheduleToMap 把日程转成给模型看的字段集。
//
// `due_local` 是本地时区的可读时间：参考 schedule.py:196-198 也补了
// `due_at_local`。没有它时模型看到的是一个 Unix 毫秒数，
// 想回答「几点提醒的」还得自己换算 —— 而它算错不会有人发现。
func scheduleToMap(s *store.Schedule) map[string]any {
	out := map[string]any{
		"id":       strconv.FormatInt(s.ID, 10),
		"text":     s.Text,
		"kind":     s.Kind,
		"status":   s.Status,
		"revision": strconv.FormatInt(s.Revision, 10),
	}
	if s.DueMS > 0 {
		due := time.UnixMilli(s.DueMS)
		out["due_at"] = due.Format(time.RFC3339)
		out["due_local"] = due.Format("2006-01-02 15:04")
	} else {
		out["due_at"] = nil
	}
	if len(s.TriggerPeople) > 0 {
		people := make([]map[string]string, 0, len(s.TriggerPeople))
		for _, p := range s.TriggerPeople {
			people = append(people, map[string]string{"user_id": p.UserID, "name": p.Name})
		}
		out["trigger_people"] = people
	}
	return out
}