package tool

// 群管理工具：禁言 / 踢人 / 撤回。
//
// 对应参考实现 refs/MaiBot/src/plugins/built_in/qq_official_adapter/plugin.py：
//   - set_mute        plugin.py:1515-1593（工具定义）+ 1687-1755（共用策略）
//   - kick_member     plugin.py:1595-1667
//   - recall_message  plugin.py:1757-1783 + 1785-1860（共用实现）
//
// # 为什么现在才加
//
// AGENTS.md 早期记过「禁言 / 撤回 API 已删除」，理由是当时那两个低层方法
// 零调用方（第 56 条）。1.4.8 的参考实现明确了这三个是**给模型用的工具**，
// 所以正确形态是「工具 + 低层方法」，不是留一个没人调的低层方法。
//
// # 与参考实现的分层对应
//
// 参考实现把「策略」和「请求」分在同一个类里，我们拆成两层：
//   - internal/qq/admin.go     只管 参数 → 官方请求 → 结果判定（无策略）
//   - 本文件                   只管 白名单 / 保护名单 / 时长上下限 / 自身保护
//
// # 为什么工具自己持有依赖，而不是从 Runtime 取
//
// 参考实现通过宿主能力 `ctx.message.get_by_id` 反查消息，再自己调 OpenAPI。
// 我们这边的对应物是 store.MessageRepo + qq.Client，两者都在装配层（app.go）
// 拿得到。把它们注入到工具里而不是加到 `Runtime` 接口上，有两个直接好处：
//   - `Runtime` 的实现方在 internal/agent，本轮不允许改动
//   - 群管理是纯粹的「平台动作」，不依赖本轮思考状态，塞进 Runtime 反而
//     让每加一个平台动作就扩一次 Runtime 接口（正是第 56 条警告的那种膨胀）

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
)

// GroupAdminAPI 是群管理工具需要的平台能力。
//
// 签名与 qq.Client 的方法一一对应（internal/qq/admin.go），
// 这样装配层直接把 *qq.Client 传进来即可，不需要适配器。
type GroupAdminAPI interface {
	// SetMemberMute 设置成员禁言，seconds == 0 表示解除禁言。
	SetMemberMute(ctx context.Context, groupOpenID, memberOpenID string, seconds int) error
	// RemoveMember 把成员移出群，不拉黑。
	RemoveMember(ctx context.Context, groupOpenID, memberOpenID string) error
	// RecallMessage 撤回消息；scene 取 group / private。
	RecallMessage(ctx context.Context, scene, targetOpenID, messageID string) error
}

// AdminMessageLookup 按平台消息 ID 反查消息。
//
// *store.MessageRepo 直接满足它（ByMessageID 未命中返回 nil, nil）。
type AdminMessageLookup interface {
	ByMessageID(ctx context.Context, messageID string) (*domain.Message, error)
}

// AdminSessionLookup 按会话 ID 查会话。
//
// 只有撤回单聊**机器人自己发的**消息时才用（见 recallTargetOpenID 的说明）。
// *store.SessionRepo 直接满足它。
type AdminSessionLookup interface {
	Get(ctx context.Context, id string) (*domain.Session, error)
}

// 参考实现写死的时长边界（settings.py:116-117）。
//
// 官方上限 30 天，min 60 秒。留成常量而不是配置项：这两条是**平台约束**，
// 不是部署偏好，改了官方也不认（settings.py 的 ge/le 也是硬编码）。
const (
	// defaultMuteMinDuration 是最短禁言时长（秒）。
	defaultMuteMinDuration = 60
	// defaultMuteMaxDuration 是最长禁言时长（秒），官方上限 30 天。
	defaultMuteMaxDuration = 2592000
)

// AdminOptions 是三个群管理工具共用的依赖与策略。
//
// 策略字段全部来自参考实现的 [mute] / [kick] / [recall] 配置段
// （settings.py:101-146），语义逐条对齐：
//   - AllowedGroups 留空 = 不限制（settings.py:109）
//   - ProtectedUsers 留空 = 不保护任何人（settings.py:114）
//   - 时长上下限只在「施加禁言」时生效，解除禁言不受限（plugin.py:1710 注释）
type AdminOptions struct {
	// API 是平台能力，必填。为 nil 时工具会明确报「未接线」而不是假装成功。
	API GroupAdminAPI
	// Lookup 用于按 msg_id 反查消息，必填。
	Lookup AdminMessageLookup
	// Sessions 用于撤回单聊里机器人自己发的消息时反查对话对方，可选。
	//
	// 为 nil 时退化为「用消息上的 UserID」，那条路径对单聊自发言是错的
	// （详见 recallTargetOpenID）；装配层应当接上。
	Sessions AdminSessionLookup
	// AllowedGroups 是允许操作的群（group OpenID）。留空不限制。
	AllowedGroups []string
	// ProtectedUsers 是不允许被禁言 / 踢人的用户（user OpenID）。留空不限制。
	ProtectedUsers []string
	// BotIDs 返回机器人自身的 ID（网关回填的账号 + 统一账号 ID），
	// 用于禁止踢自己 —— 参考实现 plugin.py:1654-1655。
	//
	// 用取值函数而不是一次性切片：机器人 openid 由网关 READY 事件回填，
	// 装配工具时它还是空的。存一份切片就等于「永远拿不到自己的 ID」，
	// 保护逻辑会静默失效（同 reply.go 的 enableReplyAt 用法）。
	BotIDs func() []string
	// MinDuration / MaxDuration 是禁言时长上下限（秒），<=0 时用默认值。
	MinDuration int
	MaxDuration int
}

// adminBase 是三个工具共用的依赖与策略求值。
type adminBase struct {
	opts AdminOptions
}

// ready 检查依赖是否接线。
//
// 显式报错而不是 panic 或静默成功：工具被注册了但依赖没接线，
// 「假装成功」会让模型以为禁言生效了，群里却什么都没变。
func (b adminBase) ready() error {
	if b.opts.API == nil {
		return fmt.Errorf("群管理接口未接线（缺少平台 API）")
	}
	if b.opts.Lookup == nil {
		return fmt.Errorf("群管理接口未接线（缺少消息查询）")
	}
	return nil
}

// clampDuration 按参考实现 plugin.py:1699-1700 的顺序做钳制。
//
//	duration = max(mute_settings.min_duration, min(duration, mute_settings.max_duration))
//
// 注意先 min 后 max 的嵌套顺序不能换：换成先 max 后 min，
// 当 min > max（配置写反）时会得到 min，而参考实现得到 max。
func (b adminBase) clampDuration(seconds int) int {
	if seconds <= 0 {
		return 0
	}
	lo, hi := b.opts.MinDuration, b.opts.MaxDuration
	if lo <= 0 {
		lo = defaultMuteMinDuration
	}
	if hi <= 0 {
		hi = defaultMuteMaxDuration
	}
	if seconds < lo {
		seconds = lo
	}
	if seconds > hi {
		seconds = hi
	}
	return seconds
}

// groupAllowed 判断群是否在白名单内（留空 = 不限制）。
func (b adminBase) groupAllowed(groupOpenID string) bool {
	if len(b.opts.AllowedGroups) == 0 {
		return true
	}
	for _, id := range b.opts.AllowedGroups {
		if strings.TrimSpace(id) == groupOpenID {
			return true
		}
	}
	return false
}

// userProtected 判断用户是否在保护名单里。
//
// 与参考实现的差异（必须记下来，否则后来人会以为是漏做）：
// 参考实现 _member_identity_ids（plugin.py:383-389）在**开启映射**时
// 会同时匹配 OpenID、Union ID、关联 QQ 号；我们不做 OpenID 映射
// （见 AGENTS.md 与 /assign_id 的收口结论），只有原始 OpenID，
// 所以这里只匹配 UserID。这是「关掉映射时的参考实现行为」，不是简化。
func (b adminBase) userProtected(userID string) bool {
	if userID == "" {
		return false
	}
	for _, id := range b.opts.ProtectedUsers {
		if strings.TrimSpace(id) == userID {
			return true
		}
	}
	return false
}

// isBotSelf 判断目标是不是机器人自己。
func (b adminBase) isBotSelf(id string) bool {
	if id == "" || b.opts.BotIDs == nil {
		return false
	}
	for _, botID := range b.opts.BotIDs() {
		if strings.TrimSpace(botID) != "" && strings.TrimSpace(botID) == id {
			return true
		}
	}
	return false
}

// loadMessage 按 msg_id 反查消息，统一处理「查不到」。
func (b adminBase) loadMessage(ctx context.Context, msgID, notFoundHint string) (*domain.Message, Result, bool) {
	msg, err := b.opts.Lookup.ByMessageID(ctx, msgID)
	if err != nil {
		return nil, ErrorResult("查询消息 %s 失败: %v", msgID, err), false
	}
	if msg == nil {
		return nil, ErrorResult(notFoundHint, msgID), false
	}
	return msg, Result{}, true
}

// displayName 取目标成员的可读名字。
//
// 顺序照抄参考实现 plugin.py:1574-1578：
//
//	user_cardname || user_nickname || user_id
func displayName(msg *domain.Message) string {
	if card := strings.TrimSpace(msg.UserCardName); card != "" {
		return card
	}
	if name := strings.TrimSpace(msg.UserName); name != "" {
		return name
	}
	return msg.UserID
}

// unboundOpenID 判断一个 ID 是不是「纯数字」（没绑定的群号 / QQ 号）。
//
// 参考实现 plugin.py:1701 / 1646 / 1832 都用 isdigit() 做这个判断：
// 纯数字说明这条消息不是经本适配器收发的，拿它拼官方路径必然失败。
func unboundOpenID(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return true
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// parseMuteDuration 解析 duration 参数。
//
// 对齐参考实现 plugin.py:1548-1553：接受数字或数字字符串
// （int(str(duration).strip())），非法值与负数各有独立文案。
//
// 用 any 接参数而不是 int：模型经常把整数写成字符串 "60"，
// 用 int 直接解会让整次调用失败，而参考实现是容忍的。
func parseMuteDuration(raw any) (int, error) {
	var text string
	switch v := raw.(type) {
	case nil:
		return 0, fmt.Errorf("禁言时长必须为非负整数（秒），0 表示解除禁言")
	case bool:
		// bool 在 Python 里是 int 的子类，参考实现 _set_member_mute
		// 专门排除了它（plugin.py:1697）。我们同样不接受。
		return 0, fmt.Errorf("禁言时长必须为非负整数（秒），0 表示解除禁言")
	case float64:
		// JSON 数字统一解成 float64；只接受整数值，避免 60.5 被静默截断。
		if v != float64(int(v)) {
			return 0, fmt.Errorf("禁言时长必须为非负整数（秒），0 表示解除禁言")
		}
		text = strconv.Itoa(int(v))
	case string:
		text = strings.TrimSpace(v)
	default:
		text = strings.TrimSpace(fmt.Sprint(v))
	}

	seconds, err := strconv.Atoi(text)
	if err != nil {
		return 0, fmt.Errorf("禁言时长必须为非负整数（秒），0 表示解除禁言")
	}
	if seconds < 0 {
		return 0, fmt.Errorf("禁言时长不能为负数")
	}
	return seconds, nil
}

// SetMuteTool 设置群成员禁言状态，duration = 0 解除禁言。
//
// 对应参考实现 plugin.py:1515-1593 的 tool_set_mute。
//
// 官方接口是按「到期时间」设置禁言的（最长 30 天），不是按秒，
// 换算在 internal/qq/admin.go 里做；这里只负责策略与文案。
type SetMuteTool struct{ adminBase }

// NewSetMuteTool 创建禁言工具。
func NewSetMuteTool(opts AdminOptions) *SetMuteTool { return &SetMuteTool{adminBase{opts: opts}} }

func (t *SetMuteTool) Name() string { return "set_mute" }

// ChatScope 实现 tool.Scoped：群管理工具只在群聊暴露。
//
// 私聊里没有群成员可禁言 —— 暴露它只会让模型多一次必然失败的调用。
func (t *SetMuteTool) ChatScope() ChatScope { return ScopeGroup }

// Description 逐字对齐参考实现 plugin.py:1518-1521。
//
// 三句都必须留着：
//   - 「duration 为正整数时禁言对应秒数，0 表示解除禁言」——缺了它模型
//     不会想到同一个工具既能禁言也能解禁
//   - 「msg_id 使用目标成员发过的消息 ID，群和用户均从该消息解析」——缺了它
//     模型会去编一个 openid
//   - 「机器人须有群管理员权限」——缺了它模型会把权限失败当成自己参数错
func (t *SetMuteTool) Description() string {
	return "设置 QQ 群成员的禁言状态：duration 为正整数时禁言对应秒数，0 表示解除禁言。" +
		"msg_id 使用目标成员发过的消息 ID，群和用户均从该消息解析；机器人须有群管理员权限。"
}

// Schema 逐字对齐参考实现 plugin.py:1522-1535。
func (t *SetMuteTool) Schema() map[string]any {
	return objectSchema(map[string]any{
		"msg_id": map[string]any{
			"type":        "string",
			"description": "目标成员发过的消息 ID。",
		},
		"duration": map[string]any{
			"type":        "integer",
			"description": "禁言秒数；0 解除禁言，正整数施加禁言，不能为负数。",
		},
		"reason": map[string]any{
			"type":        "string",
			"description": "设置禁言状态的原因，可选。",
		},
	}, []string{"msg_id", "duration"})
}

// muteArgs 是 set_mute 的参数。
// Duration 用 any 接：模型常把整数写成字符串（见 parseMuteDuration）。
type muteArgs struct {
	MsgID    string `json:"msg_id"`
	Duration any    `json:"duration"`
	Reason   string `json:"reason"`
}

func (t *SetMuteTool) Execute(ctx context.Context, inv Invocation, _ Runtime) (Result, error) {
	if err := t.ready(); err != nil {
		return ErrorResult("%v", err), nil
	}

	var args muteArgs
	if err := inv.Decode(&args); err != nil {
		return ErrorResult("参数解析失败: %v", err), nil
	}

	seconds, err := parseMuteDuration(args.Duration)
	if err != nil {
		return ErrorResult("%v", err), nil
	}
	if seconds > 0 {
		seconds = t.clampDuration(seconds)
	}

	msgID := strings.TrimSpace(args.MsgID)
	if msgID == "" {
		return ErrorResult("缺少目标消息 ID"), nil
	}

	msg, failed, ok := t.loadMessage(ctx, msgID, "未找到消息 %s 或其缺少发送者信息")
	if !ok {
		return failed, nil
	}
	// 群聊判定在最前：参考实现 plugin.py:1580-1583 先确认这是群消息，
	// 再看发送者 —— 私聊消息根本不存在「群成员」这个概念。
	if !msg.IsGroup || strings.TrimSpace(msg.GroupID) == "" {
		return ErrorResult("禁言仅支持群聊，目标消息不属于群聊"), nil
	}
	if strings.TrimSpace(msg.UserID) == "" {
		return ErrorResult("未找到消息 %s 或其缺少发送者信息", msgID), nil
	}

	groupOpenID := strings.TrimSpace(msg.GroupID)
	memberOpenID := strings.TrimSpace(msg.UserID)
	target := displayName(msg)

	// 检查顺序逐条照抄参考实现 _set_member_mute（plugin.py:1701-1716）：
	// 群 OpenID 可解析 → 白名单 → 保护名单 → 成员 OpenID 可解析。
	//
	// 顺序有意义，不是风格问题：白名单外直接拒绝，不必去查成员 OpenID；
	// 而保护名单的文案要用成员的可读名字，所以在解析成员 OpenID 之前。
	if unboundOpenID(groupOpenID) {
		return ErrorResult("无法解析群 %s 的 OpenID", groupOpenID), nil
	}
	if !t.groupAllowed(groupOpenID) {
		return ErrorResult("群 %s 不在禁言白名单内", groupOpenID), nil
	}
	// 保护名单只在施加禁言时生效，解除禁言不受限
	// （plugin.py:1710 的 `if duration > 0 and ...`）。
	if seconds > 0 && t.userProtected(memberOpenID) {
		return ErrorResult("用户 %s 在禁言保护名单中，无法被禁言", target), nil
	}
	if unboundOpenID(memberOpenID) {
		// 参考实现 plugin.py:1713-1716 的原文是：
		//
		//	f"无法解析 {target_display_name} 的 OpenID，需其消息经本适配器接收或先 /assign_id 绑定"
		//
		// 我们**去掉了后半句「或先 /assign_id 绑定」**。偏离理由见 AGENTS 第 1 条：
		// 我们的 /assign_id 是安慰剂 —— 它会写库，但没有任何读取方
		// （映射只影响「统一 ID ↔ OpenID 互转」，而我们从 codec 起就直接用原始
		// OpenID，从未引入统一 ID 这一层）。让模型去建议用户执行一个
		// 实际无效的命令，等于伪造成功，比不给提示更糟。
		//
		// 实际影响很小：入站消息的 UserID 恒为 codec 取出的 OpenID
		// （qq/codec.go 的 firstNonEmptyStr 取 member_openid/user_openid），
		// 纯数字只可能来自人工播种的脏数据，所以这条分支基本走不到。
		return ErrorResult("无法解析 %s 的 OpenID，需其消息经本适配器接收", target), nil
	}

	if err := t.opts.API.SetMemberMute(ctx, groupOpenID, memberOpenID, seconds); err != nil {
		return ErrorResult("%v", err), nil
	}

	reason := strings.TrimSpace(args.Reason)
	logx.Get("tool.admin").Info("群成员禁言",
		"group", groupOpenID, "user", target, "member_openid", memberOpenID,
		"duration", seconds, "reason", reason)

	if seconds == 0 {
		return TextResult(fmt.Sprintf("已解除 %s 的禁言。", target)), nil
	}
	return TextResult(fmt.Sprintf("已禁言 %s，时长 %d 秒。", target, seconds)), nil
}

// KickMemberTool 把成员移出群，不拉黑。
//
// 对应参考实现 plugin.py:1595-1667 的 tool_kick_member。
//
// 参考实现里它的默认开关是 **关闭**（settings.py:136 `default=False`），
// 理由是「需要 QQ 官方移除群成员接口权限」。我们这一版照抄了那份权限说明，
// 但**没有**开关可关：配置结构在 internal/config，本轮不在可改范围内。
// 详见交付报告里「没改但必须知道」一节。
type KickMemberTool struct{ adminBase }

// NewKickMemberTool 创建踢人工具。
func NewKickMemberTool(opts AdminOptions) *KickMemberTool {
	return &KickMemberTool{adminBase{opts: opts}}
}

func (t *KickMemberTool) Name() string { return "kick_member" }

// ChatScope 实现 tool.Scoped：只在群聊暴露（私聊没有「群成员」）。
func (t *KickMemberTool) ChatScope() ChatScope { return ScopeGroup }

// Description 逐字对齐参考实现 plugin.py:1598-1601。
//
// 「不加入群黑名单」这句必须留：那是模型判断「该不该用这个工具」的关键区别
// ——踢人可逆，拉黑不可逆。
func (t *KickMemberTool) Description() string {
	return "将指定成员移出 QQ 群，不加入群黑名单。msg_id 使用目标成员发过的消息 ID，" +
		"群和用户均从该消息解析。需要机器人具备群管理权限及 QQ 官方移除成员接口权限。"
}

// Schema 逐字对齐参考实现 plugin.py:1602-1611。
func (t *KickMemberTool) Schema() map[string]any {
	return objectSchema(map[string]any{
		"msg_id": map[string]any{
			"type":        "string",
			"description": "要移出群的成员发过的消息 ID。",
		},
		"reason": map[string]any{
			"type":        "string",
			"description": "移出群的原因，可选，仅用于操作日志。",
		},
	}, []string{"msg_id"})
}

// kickArgs 是 kick_member 的参数。
type kickArgs struct {
	MsgID  string `json:"msg_id"`
	Reason string `json:"reason"`
}

func (t *KickMemberTool) Execute(ctx context.Context, inv Invocation, _ Runtime) (Result, error) {
	if err := t.ready(); err != nil {
		return ErrorResult("%v", err), nil
	}

	var args kickArgs
	if err := inv.Decode(&args); err != nil {
		return ErrorResult("参数解析失败: %v", err), nil
	}

	msgID := strings.TrimSpace(args.MsgID)
	if msgID == "" {
		return ErrorResult("缺少目标消息 ID"), nil
	}

	msg, failed, ok := t.loadMessage(ctx, msgID, "未找到消息 %s")
	if !ok {
		return failed, nil
	}
	if !msg.IsGroup || strings.TrimSpace(msg.GroupID) == "" {
		return ErrorResult("踢人仅支持群聊，目标消息不属于群聊"), nil
	}
	if strings.TrimSpace(msg.UserID) == "" {
		return ErrorResult("目标消息缺少发送者信息"), nil
	}

	groupOpenID := strings.TrimSpace(msg.GroupID)
	memberOpenID := strings.TrimSpace(msg.UserID)

	// 编码顺序照抄参考实现 plugin.py:1646-1655：
	// OpenID 可解析性 → 白名单 → 保护名单 → 自身保护。
	if unboundOpenID(groupOpenID) || unboundOpenID(memberOpenID) {
		return ErrorResult("无法解析目标群或成员的官方 OpenID"), nil
	}
	if !t.groupAllowed(groupOpenID) {
		return ErrorResult("群 %s 不在踢人白名单内", groupOpenID), nil
	}
	if t.userProtected(memberOpenID) {
		return ErrorResult("用户 %s 在踢人保护名单中，无法被移除", memberOpenID), nil
	}
	if t.isBotSelf(memberOpenID) {
		return ErrorResult("不能通过踢人工具移除机器人自身"), nil
	}

	if err := t.opts.API.RemoveMember(ctx, groupOpenID, memberOpenID); err != nil {
		return ErrorResult("%v", err), nil
	}

	reason := strings.TrimSpace(args.Reason)
	logx.Get("tool.admin").Info("群成员移出",
		"group", groupOpenID, "member_openid", memberOpenID, "reason", reason)
	return TextResult(fmt.Sprintf("已将 %s 移出群 %s。", memberOpenID, groupOpenID)), nil
}

// recallTargetOpenID 解析撤回的目标会话 OpenID。
//
// 这段对应参考实现 plugin.py:1809-1830，其中单聊分支有个**真实的坑**：
//
//	# 入站单聊消息带发送者 OpenID；机器人自发消息只有目标用户的统一 ID，需反查。
//	user_id = str(additional_config.get("platform_io_target_user_id") or "").strip()
//	openid = ... or self._resolve_user_openid(user_id)
//
// 我们这边出站消息入库时（agent/outbound.go:60）**UserID 填的是机器人自己的
// accountID**，私聊也不例外。所以对「单聊里机器人自己发的那句」直接用
// msg.UserID 拼路径，会打到 /v2/users/<机器人自己>/messages/... ——
// 而官方要求的是**对话对方的 OpenID**。
//
// 后果很具体：撤回「机器人自己说错的话」是单聊里唯一允许的撤回场景，
// 也就是这条路径错了等于私聊撤回全废。而它不报错，只会 404 或撤错人。
//
// 修法用同库里的会话记录反查：出站消息落库时 SessionID 已经填好比话对方
// 算出来的会话 key（Hub 按 platform/account/scope/target 算），
// 会话的 TargetID 就是对话对方 OpenID，比另外造一套反查表可靠。
func (t *RecallMessageTool) recallTargetOpenID(ctx context.Context, msg *domain.Message) (string, bool) {
	// 入站私聊消息的 UserID 就是发送者 OpenID，直接可用（参考实现同款判断：
	// additional_config 里有 qq_official_user_openid 时优先用它）。
	if !msg.IsSelf {
		return strings.TrimSpace(msg.UserID), true
	}

	// 自发言：群聊仍用 GroupID（那条是对的），单聊必须反查对方。
	if t.opts.Sessions != nil && strings.TrimSpace(msg.SessionID) != "" {
		sess, err := t.opts.Sessions.Get(ctx, msg.SessionID)
		if err != nil {
			return "", false
		}
		if sess != nil {
			if target := strings.TrimSpace(sess.TargetID); target != "" {
				return target, true
			}
		}
	}
	return "", false
}

// RecallMessageTool 撤回一条消息。
//
// 对应参考实现 plugin.py:1757-1783 的 tool_recall_message。
//
// 会话目标（群 / 用户 OpenID）从被撤回消息本身解析，与参考实现一致
// （plugin.py:1809-1830）：调用方只需要给 msg_id，不需要知道这是哪个会话。
type RecallMessageTool struct{ adminBase }

// NewRecallMessageTool 创建撤回工具。
func NewRecallMessageTool(opts AdminOptions) *RecallMessageTool {
	return &RecallMessageTool{adminBase{opts: opts}}
}

func (t *RecallMessageTool) Name() string { return "recall_message" }

// ChatScope 实现 tool.Scoped：只在群聊暴露。
//
// 私聊撤回确实存在（撤自己说的），但那条路径需要从 sessionID 反查
// 对话对方，而工具参数里没有这个信息 —— 参考也只对群聊开放它。
func (t *RecallMessageTool) ChatScope() ChatScope { return ScopeGroup }

// Description 逐字对齐参考实现 plugin.py:1760-1764。
//
// 「超过 2 分钟不可撤回」「管理员身份能撤谁的消息」这两句是模型唯一的
// 判断依据，删了它就会反复尝试撤回很久以前的消息。
func (t *RecallMessageTool) Description() string {
	return "撤回一条 QQ 消息。发送超过 2 分钟的消息不可撤回；" +
		"群聊中机器人是群管理员时可撤回自己和普通群成员的消息，否则只能撤回自己发送的消息；" +
		"单聊只能撤回机器人自己发送的消息。msg_id 使用聊天记录中的消息 ID。"
}

// Schema 逐字对齐参考实现 plugin.py:1765-1772。
func (t *RecallMessageTool) Schema() map[string]any {
	return objectSchema(map[string]any{
		"msg_id": map[string]any{
			"type":        "string",
			"description": "要撤回的消息 ID，来自聊天记录中的消息 ID。",
		},
	}, []string{"msg_id"})
}

// recallArgs 是 recall_message 的参数。
type recallArgs struct {
	MsgID string `json:"msg_id"`
}

func (t *RecallMessageTool) Execute(ctx context.Context, inv Invocation, _ Runtime) (Result, error) {
	if err := t.ready(); err != nil {
		return ErrorResult("%v", err), nil
	}

	var args recallArgs
	if err := inv.Decode(&args); err != nil {
		return ErrorResult("参数解析失败: %v", err), nil
	}

	msgID := strings.TrimSpace(args.MsgID)
	if msgID == "" {
		return ErrorResult("缺少目标消息 ID"), nil
	}

	msg, failed, ok := t.loadMessage(ctx, msgID, "未找到消息 %s")
	if !ok {
		return failed, nil
	}

	// 会话目标从消息本身解析（plugin.py:1809-1830）：
	// 群聊用 group_openid，单聊用对话对方 user_openid。
	scene := domain.ScopePrivate
	scopeText := "单聊"
	var groupID string
	if msg.IsGroup {
		scene = domain.ScopeGroup
		groupID = strings.TrimSpace(msg.GroupID)
		scopeText = "群 " + groupID
		// 白名单只约束群聊：参考实现 settings.py:128 明写「单聊不受此限制」。
		if !t.groupAllowed(groupID) {
			return ErrorResult("群 %s 不在撤回白名单内", groupID), nil
		}
	}

	targetOpenID := groupID
	if !msg.IsGroup {
		resolved, ok := t.recallTargetOpenID(ctx, msg)
		if !ok {
			return ErrorResult("无法解析消息 %s 所在会话的 OpenID", msgID), nil
		}
		targetOpenID = resolved
	}
	if unboundOpenID(targetOpenID) {
		return ErrorResult("无法解析消息 %s 所在会话的 OpenID", msgID), nil
	}

	if err := t.opts.API.RecallMessage(ctx, scene, targetOpenID, msgID); err != nil {
		return ErrorResult("%v", err), nil
	}

	logx.Get("tool.admin").Info("撤回消息", "scene", scene, "target", targetOpenID, "msg_id", msgID)
	return TextResult(fmt.Sprintf("已撤回消息 %s（%s）。", msgID, scopeText)), nil
}
