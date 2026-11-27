package agent

// 【黑话参考】块的组装。
//
// 对应参考实现 maisaka/jargon_context_matcher.py:68-104 的
// build_jargon_reference_message：每轮 Planner 前扫一遍最近的用户发言，
// 命中已学黑话就把「词：义」附进请求。
//
// 为什么必须有这一步：黑话的含义由 4/8/25/100 四个阈值触发推断，
// 每次推断要调三次模型。在注入之前，那些产物**只进库和管理页**，
// 对机器人行为零影响 —— 花的模型调用 100% 白费
// （docs/align/06 §3.8 记的 P0）。
//
// 放在 Loop 上而不是 tool.Runtime 接口上：它要直接查 store，
// 而 store 是 Runtime 的字段、不是工具侧该知道的东西。
// buildProfileInjection 同理 —— 两者都属于「组装请求」这一步的职责。

import (
	"context"
	"strings"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/learning"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/tool"
)

// maxJargonCandidates 是注入时最多取多少条候选。
//
// 对齐参考 jargon_context_matcher.py:24 的 MAX_JARGON_REFERENCE_MATCHES = 10
// （那是**匹配结果**的上限；我们在候选阶段就用同一个数，
// 因为只有命中的才会进注入块，先取少一点更省）。
const maxJargonCandidates = 10

// recentOtherUserWindow 是匹配黑话时回看多少条历史。
const recentOtherUserWindow = 20

// buildJargonInjection 拼出本轮要注入的【黑话参考】块。
//
// 空串表示不注入（功能关闭、库空、或者近期发言里没命中任何黑话）。
// rt 用接口类型是为了与 buildProfileInjection 的调用形式一致；
// 内部做一次类型断言拿 *Runtime（要读 history 与 store，这些不在
// tool.Runtime 契约里）。断言失败就当作「没有运行时」返回空串 ——
// 测试里的假 Runtime 走的就是这条路。
func (l *Loop) buildJargonInjection(rt tool.Runtime) string {
	if l.cfg == nil || rt == nil {
		return ""
	}
	real, ok := rt.(*Runtime)
	if !ok || real == nil || real.store == nil {
		return ""
	}
	rt = real
	if !l.cfg.Get().Learning.JargonEnabled {
		return ""
	}

	// 只在真的有近期对话时查库：空文本永远匹配不到任何词，
	// 但白跑一次 SQL（这是每轮 Planner 一次的热路径）。
	recent := real.recentOtherUserText()
	if recent == "" {
		return ""
	}

	ctx, cancel := context.WithTimeout(real.ctx, 3*time.Second)
	defer cancel()

	items, err := real.store.Memory().ListJargonCandidates(ctx, real.sessionID, maxJargonCandidates)
	if err != nil {
		real.log.Warn("读取黑话候选失败", "session", real.sessionID, "err", err)
		return ""
	}
	if len(items) == 0 {
		return ""
	}

	return BuildJargonInjection(recent, JargonItemsFromLearning(learning.JargonCandidatesFrom(items)))
}

// recentOtherUserText 拼出「近期别人说过的话」，一行一条。
//
// 只用别人说的话：参考 :349-362 的打分也是在对方发言里找命中，
// 而机器人自己刚说过的话会让「这个词又出现了」的判断失真
// （自己用过的词当然在自己上下文里）。
func (r *Runtime) recentOtherUserText() string {
	if len(r.history) == 0 {
		return ""
	}
	start := len(r.history) - recentOtherUserWindow
	if start < 0 {
		start = 0
	}
	var b strings.Builder
	for _, m := range r.history[start:] {
		if m == nil || m.IsSelf {
			continue
		}
		text := strings.TrimSpace(m.PlainText)
		if text == "" {
			continue
		}
		b.WriteString(text)
		b.WriteByte('\n')
	}
	return b.String()
}