package chat

import (
	"strconv"
	"sync"
	"time"
)

// 消息防抖。
//
// 严格照抄 MaiBot 的 chat/debounce/controller.py：
// 消息不立刻处理，先等一小段时间看有没有后续。
// 这批等待规则是它调出来的经验值，原样搬。

// DebounceMode 是防抖档位。
type DebounceMode string

const (
	DebounceOff     DebounceMode = "off"
	DebounceFast    DebounceMode = "fast"
	DebounceNatural DebounceMode = "natural"
	DebounceSteady  DebounceMode = "steady"
)

// WaitTimes 是一档防抖的四组等待时间，外加两个上限。
//
// 上限随档位变化，不是全局常量 —— 这是 1.4.6 的改动：
// 参考实现把 batch_limit / mention_limit 从固定值提到了 WaitTimes 字段上，
// 理由写得很清楚（controller.py:26-30 的 GROUP_WAIT_PROFILES）：
// 档位越「沉稳」，整批与 @ 的上限也该越宽，否则沉稳档刚放宽的单条等待
// 会被 8 秒的整批硬上限直接吃掉，等于没放宽。
type WaitTimes struct {
	Quiet           float64 // 安静开批
	Active          float64 // 活跃开批
	SameAuthor      float64 // 同人续发
	DifferentAuthor float64 // 换人
	BatchLimit      float64 // 整批从第一条起的最长等待
	MentionLimit    float64 // @ 或提及后的最长等待
}

// waitProfiles 是私聊的四档等待时间表。
//
// 数值逐字对齐参考实现 src/chat/debounce/controller.py:22-26 的 WAIT_PROFILES。
var waitProfiles = map[DebounceMode]WaitTimes{
	DebounceFast:    {Quiet: 1.0, Active: 3.0, SameAuthor: 1.0, DifferentAuthor: 0.5, BatchLimit: 8.0, MentionLimit: 1.0},
	DebounceNatural: {Quiet: 2.0, Active: 5.0, SameAuthor: 2.0, DifferentAuthor: 0.5, BatchLimit: 8.0, MentionLimit: 1.0},
	DebounceSteady:  {Quiet: 4.0, Active: 7.0, SameAuthor: 4.0, DifferentAuthor: 2.0, BatchLimit: 8.0, MentionLimit: 1.0},
}

// groupWaitProfiles 是群聊的四档等待时间表。
//
// 对齐参考实现 controller.py:26-30 的 GROUP_WAIT_PROFILES。
//
// 为什么群聊要单独一张表（1.4.6「放宽自然和宽松档位下的防抖时限」）：
// 群里一句话常常被拆成几条发，或者别人插一句话之后本人继续补充。
// 用私聊的时长，机器人在群里会「回得太快、接不上后半句」——
// 用户的体感是「它抢话」。
//
// 注意 fast 档在参考实现里是**直接复用私聊表**（GROUP_WAIT_PROFILES["fast"]
// 就是 WAIT_PROFILES["fast"]），不是重新定义一份同值的表。这里照抄这个意图：
// 引用同一份值，将来改 fast 只改一处。
var groupWaitProfiles = map[DebounceMode]WaitTimes{
	DebounceFast:    waitProfiles[DebounceFast],
	DebounceNatural: {Quiet: 2.5, Active: 6.0, SameAuthor: 2.5, DifferentAuthor: 1.0, BatchLimit: 10.0, MentionLimit: 2.0},
	DebounceSteady:  {Quiet: 5.0, Active: 9.0, SameAuthor: 5.0, DifferentAuthor: 3.0, BatchLimit: 12.0, MentionLimit: 3.5},
}

const (
	// quietThreshold 是「安静/活跃」的判定线：距上一条超 30 秒 = 安静开批。
	quietThreshold = 30.0
	// bareImageMinWait 是裸图开批的最短等待。
	bareImageMinWait = 4.0
)

// waitTimesFor 按场景与档位选表。未知档位（含 off）退回 natural。
//
// **off 不该走到这里**：`Observe` 在入口就短路了（对齐参考实现
// runtime.py:1622-1623 的 `if mode == "off": return`）。
// 这里的兜底只为「配置里写了脏值」时不至于 panic ——
// 真正的 off 语义在 Observe，不在表里。
func waitTimesFor(mode DebounceMode, isGroup bool) WaitTimes {
	table := waitProfiles
	if isGroup {
		table = groupWaitProfiles
	}
	if waits, ok := table[mode]; ok {
		return waits
	}
	return table[DebounceNatural]
}

// Debouncer 是一个聊天流的防抖状态。
//
// 一个 Runtime 一个实例；只管理防抖，不启动后台任务。
type Debouncer struct {
	mu sync.Mutex

	first       *float64 // 批次首条到达时刻（单调时钟秒）
	lastArrival *float64
	lastAuthor  string
	deadline    *float64
	urgent      *float64
	// batchDeadline 是本批的整批上限时刻。
	//
	// 取「所有观察过的上限里的最小值」，不是每次都重算 first+batch_limit。
	// 原因（参考实现 controller.py:78-81 的注释与实现）：
	// 如果中途有消息带着更小的上限进来（例如从 natural 档切到 steady 档，
	// 或者实现改动导致上限变化），后来的消息不该把整批时限**放宽**。
	batchDeadline *float64

	// wasEnabled 记录上一次观察时防抖是否启用（即档位是否不是 off）。
	//
	// 对齐参考实现 runtime.py:180 的 `_message_debounce_was_enabled`：
	// 档位热切换（WebUI 从 natural 改成 off，或反过来）时要 Consume 掉旧批，
	// 否则旧批的 first / batchDeadline 会被新档位继续沿用 ——
	// 表现是「刚关掉防抖，那批消息却仍等满原来的时限」。
	wasEnabled bool
}

// NewDebouncer 创建防抖器。
func NewDebouncer() *Debouncer { return &Debouncer{} }

// Deadline 返回当前批次的截止时刻（单调时钟秒），无批次时返回 0。
func (d *Debouncer) Deadline() (float64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.deadline == nil {
		return 0, false
	}
	return *d.deadline, true
}

// Observe 更新截止时间并返回本次规则说明。
//
// 参数：
//   - now: 当前单调时钟秒
//   - receivedAt: 消息的接收时刻（墙钟 unix 秒）
//   - wallTime: 当前墙钟 unix 秒
//   - isGroup: 是否群聊。群聊与私聊用两张不同的档位表（见 groupWaitProfiles）
//
// 预处理耗时也占用整批/@ 上限 —— 这是原版的细节：
// 用 now - (wallTime - receivedAt) 把墙钟时刻折算到单调时钟上。
//
// **off 档在这里短路**（对齐参考实现 runtime.py:1612-1623）：
//
//	mode = self._get_message_debounce_mode()
//	enabled = mode != "off"
//	if enabled != self._message_debounce_was_enabled:
//	    self._fixed_message_debouncer.consume()   # 热切换时清旧批
//	    self._message_debounce_was_enabled = enabled
//	if mode == "off":
//	    return                                    # 完全不参与防抖
//
// 偏离说明：参考实现里 off 时 debouncer 完全不参与，调度流水线第一步读
// `_get_message_quiet_period_remaining_seconds()` 在 off 时直接返回 0.0
// （runtime.py:1587-1592），消息立刻进判定。我们的 Runtime 没有那个
// 「剩余等待」查询点（`onMessage` 只会按 deadline 起定时器，见
// agent/runtime.go:619-621），所以这里改成「deadline = now」来表达同一件事：
// 调用方立刻拿到 0 延迟，定时器马上触发、立刻消费本批。
// 语义等价（不等待），实现位置不同。
func (d *Debouncer) Observe(
	author string,
	isBareImage, isPureEmoji, atBot, isGroup bool,
	receivedAt, wallTime, now float64,
	mode DebounceMode,
) string {
	d.mu.Lock()
	defer d.mu.Unlock()

	enabled := mode != DebounceOff
	if enabled != d.wasEnabled {
		// 档位在 off 与其它档之间切换：丢掉旧批的状态。
		// 不丢的后果是「刚在 WebUI 关掉防抖，那批消息还沿用原来的整批上限」。
		d.resetBatchLocked()
		d.wasEnabled = enabled
	}

	// 记下到达时刻：off 档不参与防抖，但重新开档时要靠它判断「安静/活跃」。
	// （这一点是补充：参考在 off 时根本不调 observe，所以没有这份时间。）
	arrival := now - max(0, wallTime-receivedAt)
	if d.lastArrival != nil {
		arrival = max(arrival, *d.lastArrival)
	}
	previousArrival := d.lastArrival
	previousAuthor := d.lastAuthor
	d.lastArrival = &arrival
	d.lastAuthor = author

	if !enabled {
		// 立刻可消费：deadline = now。不建批、不设整批/@ 上限。
		immediate := now
		d.deadline = &immediate
		return "消息防抖已关闭，本批不等待"
	}

	waits := waitTimesFor(mode, isGroup)

	newBatch := d.first == nil
	if newBatch {
		first := arrival
		d.first = &first
	}

	// 整批上限取所有观察值的最小值，后来的消息不能把时限放宽。
	batchDeadline := *d.first + waits.BatchLimit
	if d.batchDeadline == nil {
		d.batchDeadline = &batchDeadline
	} else if batchDeadline < *d.batchDeadline {
		d.batchDeadline = &batchDeadline
	}

	if atBot {
		urgent := now - max(0, wallTime-receivedAt) + waits.MentionLimit
		if d.urgent == nil {
			d.urgent = &urgent
		} else if urgent < *d.urgent {
			d.urgent = &urgent
		}
	}

	var reason string

	// 已到期但因模型/工具忙碌尚未消费的批次，不允许被新消息重新延长。
	// 这些消息仍进入原有上下文缓存，一起消费，不为补偿模型忙碌再排一遍队。
	if d.deadline == nil || *d.deadline > now {
		var reasons []string

		limit := *d.batchDeadline
		if d.urgent != nil && *d.urgent < limit {
			limit = *d.urgent
		}

		var wait float64
		if newBatch {
			active := previousArrival != nil && arrival-*previousArrival <= quietThreshold
			if active {
				wait = waits.Active
				reasons = append(reasons, "活跃开批")
			} else {
				wait = waits.Quiet
				reasons = append(reasons, "安静开批")
			}
			if isBareImage {
				reasons = append(reasons, "裸图开批至少 4 秒")
				wait = max(wait, bareImageMinWait)
			}
		} else {
			if author == previousAuthor {
				wait = waits.SameAuthor
				reasons = append(reasons, "同人续发")
			} else {
				wait = waits.DifferentAuthor
				reasons = append(reasons, "换人")
			}
		}

		candidate := arrival + wait

		// 纯表情包仍可把截止时间提前，但不能在已有批次上继续续长。
		if isPureEmoji && !newBatch && d.deadline != nil {
			reasons = append(reasons, "纯表情包不延长等待")
			candidate = min(candidate, *d.deadline)
		}

		if candidate > *d.batchDeadline {
			reasons = append(reasons, "受整批 "+formatFloat(*d.batchDeadline-*d.first)+" 秒上限限制")
		}
		if d.urgent != nil && candidate > *d.urgent {
			reasons = append(reasons, "受@或提及 "+formatFloat(waits.MentionLimit)+" 秒上限限制")
		}

		deadline := min(candidate, limit)
		d.deadline = &deadline

		reason = joinReasons(reasons, wait)
	} else {
		reason = "批次已到期，不再延长等待"
	}
	return reason
}

// Finish 立即结束本批等待，把截止时间压到 now。
//
// 对齐参考实现 controller.py:118-122 的 finish()：
//
//	「立即结束当前批次等待，保留已到期状态，避免后续消息重新延长本批。」
//
// 用途：模型已经决定开始回复时，不必等剩下的防抖时间。
// 与 Consume 的区别是 Finish 不清状态 —— 批次还在，只是「已到期」，
// 后续消息不会再把 deadline 推后（Observe 里 `*d.deadline > now` 的分支会跳过）。
func (d *Debouncer) Finish(now float64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.deadline != nil && *d.deadline > now {
		*d.deadline = now
	}
}

// Consume 表示本批消息已收走。
// 只保留上一条的时间和发言人，用于下一批判断。
func (d *Debouncer) Consume() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.resetBatchLocked()
}

// resetBatchLocked 清掉本批的批次状态，保留 lastArrival / lastAuthor。
//
// 拆出来是因为档位在 off 与其它档之间热切换时也要清批
// （对齐参考实现 runtime.py:1619-1621 的 `consume()` 调用）。
// 调用方必须已持有 d.mu。
func (d *Debouncer) resetBatchLocked() {
	d.first = nil
	d.deadline = nil
	d.urgent = nil
	d.batchDeadline = nil
}

func joinReasons(reasons []string, wait float64) string {
	out := ""
	for i, r := range reasons {
		if i > 0 {
			out += "；"
		}
		out += r
	}
	return out + " " + formatFloat(wait) + " 秒"
}

// formatFloat 按最短形式格式化浮点数：
// 1.0 -> "1"，0.5 -> "0.5"（与 Python 的 :g 接近）。
func formatFloat(f float64) string {
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// Now 返回单调时钟秒，用于防抖计算。
// 用 time.Since 的基准，避免系统时钟被调导致批次错乱。
var monoBase = time.Now()

// Monotonic 返回自进程启动以来的秒数。
func Monotonic() float64 { return time.Since(monoBase).Seconds() }

// WallNow 返回当前墙钟 unix 秒。
func WallNow() float64 { return float64(time.Now().UnixNano()) / 1e9 }
