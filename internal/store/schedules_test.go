package store

// 日程存储的测试。
//
// 重点守三件「错了不报错」的事：
//  1. ClaimDue 必须是原子的「取走并标记」—— 分两步做会让同一条日程
//     被触发两次，而「同一条提醒发两遍」用户一眼就能看见；
//  2. 更新只允许改 pending 的 —— 已完成的再改会让「它到底触发过没有」不可考；
//  3. 发起人 JSON 的脏数据不能拖垮整个列表查询。

import (
	"context"
	"testing"
	"time"
)

// TestScheduleCreateAndGet 守最基本的写入/读回。
func TestScheduleCreateAndGet(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)

	id, err := db.Schedules().Create(ctx, &Schedule{
		SessionID:   "sess-1",
		SessionName: "测试群",
		Text:        "提醒我喝水",
		DueMS:       time.Now().Add(time.Hour).UnixMilli(),
		TriggerPeople: []ScheduleTriggerPerson{
			{UserID: "u1", Name: "小明"},
		},
	})
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	if id <= 0 {
		t.Fatalf("id = %d，期望正数", id)
	}

	got, err := db.Schedules().Get(ctx, id)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if got.Text != "提醒我喝水" {
		t.Errorf("text = %q", got.Text)
	}
	if got.Status != SchedulePending {
		t.Errorf("新日程状态 = %q，期望 pending", got.Status)
	}
	if got.Kind != ScheduleKindBot {
		t.Errorf("kind = %q，期望 bot（默认）", got.Kind)
	}
	if len(got.TriggerPeople) != 1 || got.TriggerPeople[0].UserID != "u1" {
		t.Errorf("发起人没存进去: %+v", got.TriggerPeople)
	}
	if got.Revision != 1 {
		t.Errorf("revision = %d，期望 1", got.Revision)
	}
}

// TestScheduleClaimDueIsAtomic 守「取走并标记」的原子性。
//
// 这是本文件最重要的一条：分两步做（先查再改）会让扫描协程与手动完成
// 撞上，结果是同一条日程被触发两次。
func TestScheduleClaimDueIsAtomic(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	now := time.Now()

	// 一条已到期、一条还没到期。
	dueID, err := db.Schedules().Create(ctx, &Schedule{
		SessionID: "s", Text: "已到期",
		DueMS: now.Add(-time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	futureID, err := db.Schedules().Create(ctx, &Schedule{
		SessionID: "s", Text: "还没到",
		DueMS: now.Add(time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}

	claimed, err := db.Schedules().ClaimDue(ctx, now.UnixMilli(), 10)
	if err != nil {
		t.Fatalf("领取失败: %v", err)
	}
	if len(claimed) != 1 {
		t.Fatalf("领取了 %d 条，期望 1（只有已到期那条）", len(claimed))
	}
	if claimed[0].ID != dueID {
		t.Errorf("领到的是 id=%d，期望 %d", claimed[0].ID, dueID)
	}
	if claimed[0].Status != ScheduleDone {
		t.Errorf("领取后状态 = %q，期望 done", claimed[0].Status)
	}
	if claimed[0].FiredMS == 0 {
		t.Error("领取后应记录 FiredMS（排查「为什么晚了几分钟」用）")
	}

	// 第二次领取必须空手而归 —— 这是原子性的核心断言。
	// 若实现是「先查再改」，第二次还会返回同一条。
	again, err := db.Schedules().ClaimDue(ctx, now.UnixMilli(), 10)
	if err != nil {
		t.Fatalf("第二次领取失败: %v", err)
	}
	if len(again) != 0 {
		t.Errorf("第二次领取了 %d 条，期望 0（已被抢走）", len(again))
	}

	// 未到期那条必须还在 pending。
	future, err := db.Schedules().Get(ctx, futureID)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if future.Status != SchedulePending {
		t.Errorf("未到期的日程状态被改了: %q", future.Status)
	}
}

// TestScheduleUpdateOnlyPending 守「只允许改 pending 的」。
func TestScheduleUpdateOnlyPending(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	now := time.Now()

	id, err := db.Schedules().Create(ctx, &Schedule{
		SessionID: "s", Text: "原始内容",
		DueMS: now.Add(time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}

	// pending 时可以改。
	newText := "改过的内容"
	if err := db.Schedules().Update(ctx, id, SchedulePatch{Text: &newText}); err != nil {
		t.Fatalf("更新失败: %v", err)
	}
	got, _ := db.Schedules().Get(ctx, id)
	if got.Text != newText {
		t.Errorf("text = %q，期望 %q", got.Text, newText)
	}
	if got.Revision != 2 {
		t.Errorf("revision = %d，期望 2（每次更新 +1）", got.Revision)
	}

	// 完成之后不许再改。
	if err := db.Schedules().SetStatus(ctx, id, ScheduleDone); err != nil {
		t.Fatalf("完成失败: %v", err)
	}
	if err := db.Schedules().Update(ctx, id, SchedulePatch{Text: &newText}); err == nil {
		t.Error("已完成的日程不该允许修改")
	}
}

// TestScheduleSetStatusIdempotentGuard 守「重复完成会报错而不是静默成功」。
//
// 静默成功会让工具回执说「已完成」而实际什么都没变 ——
// 用户看到「完成」但列表里还在，会以为是界面没刷新。
func TestScheduleSetStatusRejectsRepeat(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)

	id, err := db.Schedules().Create(ctx, &Schedule{SessionID: "s", Text: "x", DueMS: time.Now().Add(time.Hour).UnixMilli()})
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	if err := db.Schedules().SetStatus(ctx, id, ScheduleDone); err != nil {
		t.Fatalf("第一次完成失败: %v", err)
	}
	if err := db.Schedules().SetStatus(ctx, id, ScheduleCancelled); err == nil {
		t.Error("已完成的日程再取消应报错")
	}
}

// TestScheduleListScopesBySession 守「list 只看当前会话」。
func TestScheduleListScopesBySession(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	due := time.Now().Add(time.Hour).UnixMilli()

	for _, sess := range []string{"s-a", "s-a", "s-b"} {
		if _, err := db.Schedules().Create(ctx, &Schedule{SessionID: sess, Text: "x", DueMS: due}); err != nil {
			t.Fatalf("创建失败: %v", err)
		}
	}

	list, err := db.Schedules().List(ctx, "s-a", false, 10)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(list) != 2 {
		t.Errorf("s-a 的日程数 = %d，期望 2（不该看到 s-b 的）", len(list))
	}

	all, err := db.Schedules().ListAll(ctx, 10)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(all) != 3 {
		t.Errorf("全库日程数 = %d，期望 3", len(all))
	}
}

// TestScheduleListExcludesCompletedByDefault 守 include_completed 的默认行为。
func TestScheduleListExcludesCompletedByDefault(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	due := time.Now().Add(time.Hour).UnixMilli()

	pendingID, _ := db.Schedules().Create(ctx, &Schedule{SessionID: "s", Text: "待办", DueMS: due})
	doneID, _ := db.Schedules().Create(ctx, &Schedule{SessionID: "s", Text: "已做", DueMS: due})
	if err := db.Schedules().SetStatus(ctx, doneID, ScheduleDone); err != nil {
		t.Fatalf("完成失败: %v", err)
	}

	list, err := db.Schedules().List(ctx, "s", false, 10)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(list) != 1 || list[0].ID != pendingID {
		t.Errorf("默认只列 pending，实际 %d 条", len(list))
	}

	withDone, err := db.Schedules().List(ctx, "s", true, 10)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(withDone) != 2 {
		t.Errorf("include_completed=true 应列 2 条，实际 %d", len(withDone))
	}
}

// TestScheduleDirtyTriggerPeopleDegrades 守「发起人 JSON 脏数据不拖垮列表」。
//
// 同 messages.additional 的处理：一条脏 JSON 不该让整个查询失败 ——
// 那会让「有一个日程建坏了 → 整页列表空」这种极难排查的现象出现。
func TestScheduleDirtyTriggerPeopleDegrades(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)

	id, err := db.Schedules().Create(ctx, &Schedule{SessionID: "s", Text: "x", DueMS: time.Now().Add(time.Hour).UnixMilli()})
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	// 直接写坏 JSON。
	if _, err := db.sql.ExecContext(ctx, `UPDATE schedules SET trigger_people = ? WHERE id = ?`, "{bad json", id); err != nil {
		t.Fatalf("写入脏数据失败: %v", err)
	}

	list, err := db.Schedules().List(ctx, "s", false, 10)
	if err != nil {
		t.Fatalf("脏数据不该让查询失败: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("条数 = %d，期望 1", len(list))
	}
	if len(list[0].TriggerPeople) != 0 {
		t.Errorf("脏 JSON 应退化成空列表，实际 %+v", list[0].TriggerPeople)
	}
}

// TestScheduleEmptyTriggerPeopleIsEmptyArray 守「空列表序列化成 []，不是 null」。
//
// AGENTS 第 67 条：数组字段返回 null 会让前端 forEach 直接抛错。
func TestScheduleEmptyTriggerPeopleIsEmptyArray(t *testing.T) {
	raw, err := marshalPeople(nil)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	if raw != "[]" {
		t.Errorf("空列表序列化 = %q，期望 \"[]\"", raw)
	}
}

// TestScheduleCountPending 守概览页用的计数。
func TestScheduleCountPending(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	due := time.Now().Add(time.Hour).UnixMilli()

	a, _ := db.Schedules().Create(ctx, &Schedule{SessionID: "s", Text: "a", DueMS: due})
	db.Schedules().Create(ctx, &Schedule{SessionID: "s", Text: "b", DueMS: due})
	if err := db.Schedules().SetStatus(ctx, a, ScheduleDone); err != nil {
		t.Fatalf("完成失败: %v", err)
	}

	n, err := db.Schedules().CountPending(ctx)
	if err != nil {
		t.Fatalf("计数失败: %v", err)
	}
	if n != 1 {
		t.Errorf("待触发数 = %d，期望 1", n)
	}
}