package tool

// 日程工具的测试。
//
// 用假存储 + 假运行时：日程工具的价值在**参数校验与时间解析**，
// 那部分与 SQLite 无关。真存储的行为在 internal/store/schedules_test.go 里测。
//
// 重点守五件参考实现里明确要求的事（都在 schedule.py 有对应对照）：
//  1. 非 owner 分支只有五个动作（没有 delete / trigger）；
//  2. 新增**必须**填时间（非 owner 不能建无定时待办）；
//  3. delay_seconds 与 due_at 二选一；
//  4. 改/完成必须先查真实 todo_id；
//  5. text 上限 200 **字**（按 rune，不是 byte）。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// fakeScheduleStore 是内存里的日程存储。
type fakeScheduleStore struct {
	next   int64
	items  map[int64]*store.Schedule
	lastIn *store.Schedule
}

func newFakeScheduleStore() *fakeScheduleStore {
	return &fakeScheduleStore{next: 1, items: map[int64]*store.Schedule{}}
}

func (f *fakeScheduleStore) Create(_ context.Context, s *store.Schedule) (int64, error) {
	id := f.next
	f.next++
	cp := *s
	cp.ID = id
	if cp.Status == "" {
		cp.Status = store.SchedulePending
	}
	if cp.Revision == 0 {
		cp.Revision = 1
	}
	f.items[id] = &cp
	f.lastIn = &cp
	return id, nil
}

func (f *fakeScheduleStore) List(_ context.Context, sessionID string, includeCompleted bool, _ int) ([]*store.Schedule, error) {
	out := make([]*store.Schedule, 0, len(f.items))
	for _, s := range f.items {
		if s.SessionID != sessionID {
			continue
		}
		if !includeCompleted && s.Status != store.SchedulePending {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

func (f *fakeScheduleStore) Get(_ context.Context, id int64) (*store.Schedule, error) {
	s, ok := f.items[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	return s, nil
}

func (f *fakeScheduleStore) Update(_ context.Context, id int64, p store.SchedulePatch) error {
	s, ok := f.items[id]
	if !ok || s.Status != store.SchedulePending {
		return store.ErrNotFound
	}
	if p.Text != nil {
		s.Text = *p.Text
	}
	if p.DueMS != nil {
		s.DueMS = *p.DueMS
	}
	if p.SetPeople {
		s.TriggerPeople = p.TriggerPeople
	}
	s.Revision++
	return nil
}

func (f *fakeScheduleStore) SetStatus(_ context.Context, id int64, status string) error {
	s, ok := f.items[id]
	if !ok || s.Status != store.SchedulePending {
		return store.ErrNotFound
	}
	s.Status = status
	s.Revision++
	return nil
}

// fakeScheduleRuntime 实现 tool.Runtime 与 tool.ScheduleRuntime。
type fakeScheduleRuntime struct {
	fakeRuntime
	sessionID   string
	sessionName string
	messages    map[string][3]string // msg_id -> {userID, name, "1"}
}

func newFakeScheduleRuntime() *fakeScheduleRuntime {
	return &fakeScheduleRuntime{
		fakeRuntime: fakeRuntime{botName: "木木"},
		sessionID:   "sess-1",
		sessionName: "测试群",
		messages:    map[string][3]string{},
	}
}

func (f *fakeScheduleRuntime) SessionID() string   { return f.sessionID }
func (f *fakeScheduleRuntime) SessionName() string { return f.sessionName }

func (f *fakeScheduleRuntime) FindSourceMessage(msgID string) (string, string, bool) {
	v, ok := f.messages[msgID]
	if !ok {
		return "", "", false
	}
	return v[0], v[1], true
}

// execSchedule 跑一次工具调用。
func execSchedule(t *testing.T, st ScheduleStore, rt *fakeScheduleRuntime, argsJSON string) string {
	t.Helper()
	tool := NewScheduleTool(st)
	res, err := tool.Execute(context.Background(), Invocation{
		Name:      "schedule",
		Arguments: []byte(argsJSON),
	}, rt)
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	return res.Content
}

// TestScheduleSchemaMatchesReference 守 schema 逐字对齐参考的非 owner 分支。
func TestScheduleSchemaMatchesReference(t *testing.T) {
	tool := NewScheduleTool(newFakeScheduleStore())
	schema := tool.Schema()

	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatal("schema 缺少 properties")
	}

	// 动作集合：非 owner 只有五个。
	action, _ := props["action"].(map[string]any)
	enum, _ := action["enum"].([]string)
	want := map[string]bool{"add": true, "list": true, "update": true, "cancel": true, "complete": true}
	if len(enum) != len(want) {
		t.Fatalf("动作数 = %d，期望 5：%v", len(enum), enum)
	}
	for _, a := range enum {
		if !want[a] {
			t.Errorf("多出了参考非 owner 分支没有的动作：%q", a)
		}
	}
	// 明确不许出现 owner 专属动作。
	for _, a := range enum {
		if a == "delete" || a == "trigger" {
			t.Errorf("owner 专属动作 %q 不该出现在非 owner schema 里", a)
		}
	}

	// text 的 1/200 上限。
	text, _ := props["text"].(map[string]any)
	if text["minLength"] != 1 || text["maxLength"] != maxScheduleTextRunes {
		t.Errorf("text 长度约束 = %v/%v，期望 1/%d",
			text["minLength"], text["maxLength"], maxScheduleTextRunes)
	}

	// 二选一必须是 schema 强制的，不能只写在 description 里。
	not, ok := schema["not"].(map[string]any)
	if !ok {
		t.Fatal("缺少 not —— delay_seconds 与 due_at 的二选一必须由 schema 强制")
	}
	req, _ := not["required"].([]string)
	if len(req) != 2 || req[0] != "delay_seconds" || req[1] != "due_at" {
		t.Errorf("not.required = %v，期望 [delay_seconds due_at]", req)
	}

	// required 只有 action。
	topReq, _ := schema["required"].([]string)
	if len(topReq) != 1 || topReq[0] != "action" {
		t.Errorf("required = %v，期望只有 action", topReq)
	}
	if schema["additionalProperties"] != false {
		t.Error("additionalProperties 必须是 false（对齐参考）")
	}
}

// TestScheduleAddRequiresTime 守「非 owner 新增必须填时间」。
//
// 参考 schedule.py:54：owner=false 时「新增必须填写未来时间」。
// 放宽成「没填就当纯待办」会让模型把日程当备忘用 ——
// 那些备忘永远不会到期、也没人看。
func TestScheduleAddRequiresTime(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()

	out := execSchedule(t, st, rt, `{"action":"add","text":"喝水"}`)
	if !strings.Contains(out, "必须填写触发时间") {
		t.Errorf("没填时间应被拒绝，实际 %q", out)
	}
	if len(st.items) != 0 {
		t.Error("被拒绝的日程不该落库")
	}
}

// TestScheduleAddWithDelay 守 delay_seconds 路径。
func TestScheduleAddWithDelay(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()

	before := time.Now()
	out := execSchedule(t, st, rt, `{"action":"add","text":"喝水","delay_seconds":60}`)
	if !strings.Contains(out, "已创建日程") {
		t.Fatalf("创建失败：%s", out)
	}
	if len(st.items) != 1 {
		t.Fatalf("落库条数 = %d，期望 1", len(st.items))
	}
	var got *store.Schedule
	for _, s := range st.items {
		got = s
	}
	// 到期时刻应约等于 now+60s（允许 5 秒误差）。
	want := before.Add(60 * time.Second).UnixMilli()
	if diff := got.DueMS - want; diff < -5000 || diff > 5000 {
		t.Errorf("due_ms 偏差 %d ms，期望约 now+60s", diff)
	}
	if got.SessionID != "sess-1" {
		t.Errorf("session_id = %q，期望 sess-1", got.SessionID)
	}
	if got.SessionName != "测试群" {
		t.Errorf("session_name = %q，期望 测试群", got.SessionName)
	}
}

// TestScheduleAddWithDueAt 守 due_at 的各种格式。
func TestScheduleAddWithDueAt(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()

	future := time.Now().Add(2 * time.Hour).Format("2006-01-02 15:04")
	out := execSchedule(t, st, rt, `{"action":"add","text":"开会","due_at":"`+future+`"}`)
	if !strings.Contains(out, "已创建日程") {
		t.Fatalf("创建失败：%s", out)
	}
}

// TestScheduleAddRejectsPastTime 守「过去的时间被拒绝」。
//
// 不挡的话会建出一条「永远不会到期但看起来正常」的日程 ——
// 那比报错难查得多。
func TestScheduleAddRejectsPastTime(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()

	past := time.Now().Add(-2 * time.Hour).Format("2006-01-02 15:04")
	out := execSchedule(t, st, rt, `{"action":"add","text":"已经过去了","due_at":"`+past+`"}`)
	if !strings.Contains(out, "必须是未来时间") {
		t.Errorf("过去时间应被拒绝，实际 %q", out)
	}
}

// TestScheduleAddRejectsBothTimeFields 守「二选一」的运行时兜底。
//
// schema 的 not 已经挡住同时填，但模型可以绕过 schema 直接调工具
// （测试、探针工具都会），所以运行时也要判。
func TestScheduleAddRejectsBothTimeFields(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()

	out := execSchedule(t, st, rt, `{"action":"add","text":"x","delay_seconds":60,"due_at":"2030-01-01 08:00"}`)
	if !strings.Contains(out, "只能填一个") {
		t.Errorf("同时填应被拒绝，实际 %q", out)
	}
}

// TestScheduleAddRejectsBadTimeFormat 守「格式错误给出可操作提示」。
func TestScheduleAddRejectsBadTimeFormat(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()

	out := execSchedule(t, st, rt, `{"action":"add","text":"x","due_at":"明天早上"}`)
	if !strings.Contains(out, "无法解析") {
		t.Errorf("格式错误应说明，实际 %q", out)
	}
	// 提示里必须给出可照抄的例子，否则用户不知道该写成什么样。
	if !strings.Contains(out, "2026-11-28T08:00:00+08:00") && !strings.Contains(out, "2006-01-02 15:04") {
		t.Errorf("错误提示应给出格式示例，实际 %q", out)
	}
}

// TestScheduleAddRejectsTooLongText 守 text 上限按 **rune** 而不是 byte。
//
// 按 byte 判会把「200 字」变成「67 个汉字」，而中文使用者
// 永远碰不到那个上限 —— 那等于没有上限。
func TestScheduleAddRejectsTooLongText(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()

	// 恰好 200 个汉字：应该通过。
	ok200 := strings.Repeat("字", maxScheduleTextRunes)
	out := execSchedule(t, st, rt, `{"action":"add","text":"`+ok200+`","delay_seconds":60}`)
	if !strings.Contains(out, "已创建日程") {
		t.Errorf("恰好 200 字应通过（按 rune 判），实际 %q", out)
	}

	// 201 个汉字：应该被拒。
	too201 := strings.Repeat("字", maxScheduleTextRunes+1)
	out = execSchedule(t, st, rt, `{"action":"add","text":"`+too201+`","delay_seconds":60}`)
	if !strings.Contains(out, "最多 200 字") {
		t.Errorf("201 字应被拒绝，实际 %q", out)
	}
}

// TestScheduleTriggerMessageResolvesPeople 守「按 msg_id 反查发起人」。
func TestScheduleTriggerMessageResolvesPeople(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()
	rt.messages["m1"] = [3]string{"u1", "小明", "1"}
	rt.messages["m2"] = [3]string{"u2", "小红", "1"}

	out := execSchedule(t, st, rt,
		`{"action":"add","text":"一起吃饭","delay_seconds":60,"trigger_message_ids":["m1","m2"]}`)
	if !strings.Contains(out, "已创建日程") {
		t.Fatalf("创建失败：%s", out)
	}
	var got *store.Schedule
	for _, s := range st.items {
		got = s
	}
	if len(got.TriggerPeople) != 2 {
		t.Fatalf("发起人数 = %d，期望 2：%+v", len(got.TriggerPeople), got.TriggerPeople)
	}
	if got.TriggerPeople[0].UserID != "u1" || got.TriggerPeople[0].Name != "小明" {
		t.Errorf("第一个发起人 = %+v", got.TriggerPeople[0])
	}
}

// TestScheduleTriggerMessageDedupesPeople 守「同一个人只记一次」。
func TestScheduleTriggerMessageDedupesPeople(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()
	rt.messages["m1"] = [3]string{"u1", "小明", "1"}
	rt.messages["m2"] = [3]string{"u1", "小明", "1"}

	execSchedule(t, st, rt,
		`{"action":"add","text":"x","delay_seconds":60,"trigger_message_ids":["m1","m2"]}`)
	var got *store.Schedule
	for _, s := range st.items {
		got = s
	}
	if len(got.TriggerPeople) != 1 {
		t.Errorf("同一人发两条消息应只记一个发起人，实际 %+v", got.TriggerPeople)
	}
}

// TestScheduleUpdateRequiresTodoID 守「改必须先查真实 id」。
func TestScheduleUpdateRequiresTodoID(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()

	for _, action := range []string{"update", "cancel", "complete"} {
		out := execSchedule(t, st, rt, `{"action":"`+action+`"}`)
		if !strings.Contains(out, "真实 todo_id") {
			t.Errorf("%s 没填 todo_id 应被拒绝，实际 %q", action, out)
		}
		out = execSchedule(t, st, rt, `{"action":"`+action+`","todo_id":"abc"}`)
		if !strings.Contains(out, "真实 todo_id") {
			t.Errorf("%s 填了非数字 id 应被拒绝，实际 %q", action, out)
		}
	}
}

// TestScheduleUpdateChangesText 守 update 的正常路径。
func TestScheduleUpdateChangesText(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()

	execSchedule(t, st, rt, `{"action":"add","text":"原内容","delay_seconds":60}`)
	var id int64
	for k := range st.items {
		id = k
	}

	out := execSchedule(t, st, rt, `{"action":"update","todo_id":"1","text":"新内容"}`)
	if !strings.Contains(out, "已修改日程") {
		t.Fatalf("修改失败：%s", out)
	}
	if st.items[id].Text != "新内容" {
		t.Errorf("text = %q，期望 新内容", st.items[id].Text)
	}
}

// TestScheduleUpdateWithoutChanges 守「什么都没填时明确告知」。
func TestScheduleUpdateWithoutChanges(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()
	execSchedule(t, st, rt, `{"action":"add","text":"x","delay_seconds":60}`)

	out := execSchedule(t, st, rt, `{"action":"update","todo_id":"1"}`)
	if !strings.Contains(out, "没有要修改的内容") {
		t.Errorf("空更新应明确告知，实际 %q", out)
	}
}

// TestScheduleCompleteAndCancel 守两个状态动作。
func TestScheduleCompleteAndCancel(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()

	execSchedule(t, st, rt, `{"action":"add","text":"甲","delay_seconds":60}`)
	execSchedule(t, st, rt, `{"action":"add","text":"乙","delay_seconds":60}`)

	if out := execSchedule(t, st, rt, `{"action":"complete","todo_id":"1"}`); !strings.Contains(out, "已完成") {
		t.Errorf("完成回执不对：%q", out)
	}
	if st.items[1].Status != store.ScheduleDone {
		t.Errorf("状态 = %q，期望 done", st.items[1].Status)
	}

	if out := execSchedule(t, st, rt, `{"action":"cancel","todo_id":"2"}`); !strings.Contains(out, "已取消") {
		t.Errorf("取消回执不对：%q", out)
	}
	if st.items[2].Status != store.ScheduleCancelled {
		t.Errorf("状态 = %q，期望 cancelled", st.items[2].Status)
	}

	// 重复完成要报错而不是静默成功。
	out := execSchedule(t, st, rt, `{"action":"complete","todo_id":"1"}`)
	if !strings.Contains(out, "失败") {
		t.Errorf("重复完成应报错，实际 %q", out)
	}
}

// TestScheduleListEmpty 守空列表的文案。
func TestScheduleListEmpty(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()

	out := execSchedule(t, st, rt, `{"action":"list"}`)
	if !strings.Contains(out, "没有待办日程") {
		t.Errorf("空列表文案不对：%q", out)
	}
	out = execSchedule(t, st, rt, `{"action":"list","include_completed":true}`)
	if !strings.Contains(out, "没有日程") {
		t.Errorf("含已完成时的空列表文案不对：%q", out)
	}
}

// TestScheduleListReturnsTodoID 守「列表里必须有可用的 id」。
//
// 模型要靠它做后续 update/complete —— 列表里没有 id 时
// 它只能猜，而猜错的表现是「改了一条不存在的日程」。
func TestScheduleListReturnsTodoID(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()

	execSchedule(t, st, rt, `{"action":"add","text":"甲","delay_seconds":60}`)
	out := execSchedule(t, st, rt, `{"action":"list"}`)
	if !strings.Contains(out, `"id":"1"`) {
		t.Errorf("列表里应带 id（字符串形态，对齐参考的 uuid）：%q", out)
	}
	if !strings.Contains(out, "due_local") {
		t.Errorf("应带本地可读时间（模型直接引用，不必自己换算）：%q", out)
	}
}

// TestScheduleRejectsUnknownAction 守「owner 专属动作被明确拒绝」。
func TestScheduleRejectsUnknownAction(t *testing.T) {
	st := newFakeScheduleStore()
	rt := newFakeScheduleRuntime()

	for _, action := range []string{"delete", "trigger", "随便写"} {
		out := execSchedule(t, st, rt, `{"action":"`+action+`"}`)
		if !strings.Contains(out, "不支持") {
			t.Errorf("%q 应被拒绝，实际 %q", action, out)
		}
	}
}

// TestScheduleRuntimeWithoutCapability 守「运行时缺能力时给明确错误而不是 panic」。
func TestScheduleRuntimeWithoutCapability(t *testing.T) {
	st := newFakeScheduleStore()
	// 用只有 tool.Runtime、没有 ScheduleRuntime 的假运行时。
	res, err := NewScheduleTool(st).Execute(context.Background(), Invocation{
		Name:      "schedule",
		Arguments: []byte(`{"action":"list"}`),
	}, &fakeRuntime{botName: "木木"})
	if err != nil {
		t.Fatalf("不该返回错误（应写成工具结果）: %v", err)
	}
	if !strings.Contains(res.Content, "日程功能不可用") {
		t.Errorf("缺能力时应给明确提示，实际 %q", res.Content)
	}
}