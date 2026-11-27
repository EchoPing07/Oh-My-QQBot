package app

// 日程到期扫描与投递。
//
// 对应参考实现 `src/services/schedules/service.py:107-170`：
//
//	_run() 每秒 tick 一次 → claim_due（原子领取）→ dispatch（投递进会话）
//
// # 与参考的三处差异
//
//  1. **扫描间隔**：参考每秒 tick 一次（它还有桌面提醒要即时），
//     我们每 15 秒一次 —— 日程的粒度是分钟级，「晚 15 秒」无感知，
//     而每秒查一次 SQLite 是纯浪费（参考是读内存里的 JSON）。
//  2. **不按 kind 过滤**：参考在桌面提醒离线时只投递 kind=bot。
//     我们没有桌面提醒（不做桌宠），所以两种 kind 都投递 ——
//     投递方式一样：给它所属会话的 runtime 塞一条内部任务。
//  3. **失败不重试**：参考把失败写回 finish(error) 并保留可查；
//     我们标 failed 后不再重试。重试一分钟后大概率还是同样的失败
//     （会话没了 / 模型挂了），而且会让「同一条提醒连响三遍」。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
)

// scheduleTickInterval 是到期扫描间隔。
//
// 15 秒：日程的粒度是分钟级，晚 15 秒无感知；
// 而参考的每秒一次是因为它要同时驱动桌面提醒。
const scheduleTickInterval = 15 * time.Second

// startScheduleSweeper 启动日程到期扫描。
//
// 与保留期清理（retention.go）同一套启动方式：一个 goroutine、
// 一个 ticker、退出时靠 a.ctx 收尾。
func (a *App) startScheduleSweeper() {
	if a.db == nil {
		return
	}

	a.wg.Add(1)
	go func() {
		defer a.wg.Done()

		ticker := time.NewTicker(scheduleTickInterval)
		defer ticker.Stop()

		for {
			select {
			case <-a.ctx.Done():
				return
			case <-ticker.C:
				a.sweepSchedules()
			}
		}
	}()

	a.log.Info("日程调度已启动", "interval_sec", int(scheduleTickInterval.Seconds()))
}

// sweepSchedules 领取到期日程并逐条投递。
//
// 每轮独立超时：一条投递卡住不该让整轮挂死，
// 而「整轮挂死」的表现是之后所有日程都不再触发 —— 极难发现。
func (a *App) sweepSchedules() {
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
	defer cancel()

	claimed, err := a.db.Schedules().ClaimDue(ctx, time.Now().UnixMilli(), 20)
	if err != nil {
		a.log.Warn("领取到期日程失败", "err", err)
		return
	}
	if len(claimed) == 0 {
		return
	}

	for _, s := range claimed {
		if err := a.dispatchSchedule(ctx, s); err != nil {
			// 标 failed 而不是留在 done：done 表示「已经做过」，
			// 而这次什么都没发生。混在一起会让「日程到期了但没动静」
			// 完全无从排查 —— 界面上两条都是「已完成」。
			if serr := a.db.Schedules().SetStatus(ctx, s.ID, store.ScheduleFailed); serr != nil {
				// SetStatus 只允许改 pending 的，此时它已是 done，
				// 所以这条会返回 ErrNotFound。属预期，只记 debug。
				a.log.Debug("标记日程失败状态未生效", "id", s.ID, "err", serr)
			}
			a.log.Warn("日程投递失败", "id", s.ID, "session", s.SessionID, "text", s.Text, "err", err)
			continue
		}
		a.log.Info("日程已投递", "id", s.ID, "session", s.SessionID, "text", s.Text)
	}
}

// dispatchSchedule 把一条到期日程投递进它所属的会话。
//
// 投递方式是「造一条内部消息塞进 hub」——与网页对话、QQ 入站走同一条
// Dispatch 链路。这样：
//   - 到期唤醒和真实用户发言对模型是同一种输入（参考也是这么做的：
//     `runtime.enqueue_internal_task`）；
//   - 不需要另写一套「唤醒 runtime」的路径，也就不会有两套行为分叉。
func (a *App) dispatchSchedule(ctx context.Context, s *store.Schedule) error {
	if a.hub == nil {
		return fmt.Errorf("路由器未就绪")
	}
	if s.SessionID == "" {
		return fmt.Errorf("日程没有所属会话")
	}

	text, err := a.renderScheduleDue(s)
	if err != nil {
		return err
	}

	// 内部消息：自己发起、带 @ 语义（必须触发 Planner，而不是被门控抽签挡掉）。
	//
	// IsAt = true 是关键：日程到期是「必须处理」的事件，
	// 让它去抽 talk_value 的签会让低频群里的提醒静默失效 ——
	// 用户设了「明早八点提醒我」，结果机器人因为「这个群我不太想说话」
	// 而什么都不说，这比没有日程功能更糟。
	msg := &domain.Message{
		MessageID:  fmt.Sprintf("schedule-%d-%d", s.ID, s.DueMS),
		SessionID:  s.SessionID,
		Platform:   "schedule",
		UserID:     "system",
		UserName:   "日程",
		PlainText:  text,
		IsAt:       true,
		ReceivedAt: time.Now(),
	}
	msg.Segments = []domain.Segment{domain.Text(text)}

	// 从 sessionID 反推路由信息。
	//
	// hub.Dispatch 需要 scene 与 target：日程表里只存了 session_id，
	// 而 session_id 是 (platform, account, scope, target) 拼出来的 ——
	// 用 Sessions().Get 拿回来比在日程表里再冗余存一份更可靠
	// （冗余存的字段会与真实会话不一致，而且没人会发现）。
	sess, err := a.db.Sessions().Get(ctx, s.SessionID)
	if err != nil || sess == nil {
		return fmt.Errorf("日程所属会话不存在: %s", s.SessionID)
	}

	a.hub.Dispatch(msg, sess.Scope, sess.TargetID, sess.AccountID)
	return nil
}

// renderScheduleDue 渲染「日程到期」提示词。
//
// 对应参考的 `load_prompt("schedule_due", schedule=payload)`
// （service.py:152-155），模板逐字照抄
// `prompts/zh-CN/instructions/schedule/schedule_due.prompt`。
//
// payload 只带参考那四个字段（id / text / due_at / trigger_people）：
// 多带 status 之类会让模型以为那是它要维护的状态。
func (a *App) renderScheduleDue(s *store.Schedule) (string, error) {
	payload := map[string]any{
		"id":     fmt.Sprintf("%d", s.ID),
		"text":   s.Text,
		"due_at": time.UnixMilli(s.DueMS).Format(time.RFC3339),
	}
	if len(s.TriggerPeople) > 0 {
		payload["trigger_people"] = s.TriggerPeople
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("序列化日程失败: %w", err)
	}

	// 模板走 Manager（用户可覆盖），兜底用内嵌原文 ——
	// 与其它提示词同一条加载路径，否则「改了模板没生效」这类问题
	// 在日程上会单独出现一次。
	text := ""
	if a.prompts != nil {
		if rendered, rerr := a.prompts.RenderNamed("schedule_due", map[string]string{"schedule": string(raw)}); rerr == nil {
			text = rendered
		}
	}
	if strings.TrimSpace(text) == "" {
		text = "有一个日程时间到了！\n" + string(raw) +
			"\n你被这个日程唤醒了，可以考虑下一步要做什么事，进行操作后记得变更日程状态。"
	}
	return strings.TrimSpace(text), nil
}

