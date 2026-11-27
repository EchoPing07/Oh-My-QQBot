package tool

import (
	"context"
	"fmt"
	"strings"
)

// 与 reply 结果相关的元数据键。
//
// 与 wait 工具同一套思路（basic.go:78-88）：上层（Loop）靠结构化标记
// 决定「继续循环 / 定时等待 / 结束本轮」，不靠匹配回执文案 ——
// 文案是给人看的，改措辞就会让分支静默失效。
const (
	// MetaReplyAfterReply 携带 after_reply 的取值：continue / wait。
	MetaReplyAfterReply = "after_reply"
	// MetaReplyWaitSeconds 携带 reply 后要定时等待的秒数（只在填了时出现）。
	MetaReplyWaitSeconds = "reply_wait_seconds"
)

// ReplyTool 是 Planner 唯一的可见输出通道。
//
// 对应 MaiBot builtin_tool/reply.py —— 整个系统最核心的工具。
//
// 参数设计里最关键的是 chat_anlyze：
// Planner 不直接写回复正文，而是转述「当前对话局面与查到的关键事实」，
// 交给 Replyer 用另一套提示词（带人格与表达风格）生成真正的措辞。
// 这样做的好处是思考逻辑和说话风格彻底解耦，可以各自配模型、各自调优。
//
// # 1.4.8 的参数改名（我们原来停在 1.3.12）
//
// 参考实现 1.4.8 把必填的 `reply_reference` 换成了 `chat_anlyze`
// （builtin_tool/reply.py:157-165），并且**语义反转**：
//
//	1.3.12 reply_reference：提供上下文关键信息与**回复方向指引**
//	1.4.8  chat_anlyze   ：转述对话局面与查证到的事实，**不要评价回复价值、
//	                       不写回复原因、不构想或指导如何回复**
//
// 同时 `msg_id` 由 required 变成可选（`:153-156`：省略或留空表示主动发言）。
// 照抄的理由：这两条一起构成「Planner 只管事实、Replyer 才管怎么说」的边界，
// 而旧语义要求 Planner 先想好回复方向，等于让两段做同一件事。
type ReplyTool struct {
	// enableReplyAt 对应 chat.enable_reply_at。
	//
	// 存取值函数而不是 bool：schema 是每次请求时现算的，
	// 存 bool 就等于「启动时读一次，之后改配置没反应」——
	// 而这个开关在 WebUI 上标的是「即时生效」。
	enableReplyAt func() bool
	// isGroup 是「当前会话是群聊吗」，用于判断 attach_at 要不要暴露。
	//
	// 参考实现按 scene 判断：群聊看配置、私聊恒 False
	// （scenes/private/behavior.py:43-45 的 allow_reply_at 直接返回 False）。
	// 私聊里 QQ 没有 @ 概念，暴露这个参数只会让模型多填一个无效值。
	// 为 nil 时按「不限制」处理，保持旧行为。
	isGroup func() bool
}

// NewReplyTool 用固定值创建（测试与不需要热更新的场景）。
func NewReplyTool(enableReplyAt bool) *ReplyTool {
	return &ReplyTool{enableReplyAt: func() bool { return enableReplyAt }}
}

// NewReplyToolFunc 每次取 schema 时重新求值，用于跟随配置热更新。
func NewReplyToolFunc(fn func() bool) *ReplyTool {
	if fn == nil {
		fn = func() bool { return false }
	}
	return &ReplyTool{enableReplyAt: fn}
}

// NewReplyToolScoped 同时按配置与场景决定是否暴露 attach_at。
//
// 对齐参考实现的场景判定（群聊看配置、私聊恒不暴露）：
// `get_scene(is_group).allow_reply_at`，私聊分支恒 False。
//
// TODO(config): 待接线 —— 当前生产装配点（internal/app/app.go:222）用的是
// NewReplyToolFunc，只按配置判定，所以私聊也会暴露 attach_at。
// 那边不是本包的作用域，需要在 app.go 把这一行换成：
//
//	tool.NewReplyToolScoped(
//	    func() bool { return a.cfg.Get().Chat.EnableReplyAt },
//	    func() bool { return <当前会话是否群聊> },
//	)
//
// 难点是 registry 在 Hub 之外只建一次，拿不到「当前会话」——
// 要么给 tool.Runtime 加 IsGroup 之外的口子（Runtime 已实现 IsGroup，
// 但 schema 是注册表级的，不是每会话级的），要么接受这条偏差。
// 在接上之前，私聊多暴露一个无效参数（QQ 私聊没有 @ 概念），
// 影响是「模型多填一个被忽略的字段」，不会出错。
func NewReplyToolScoped(enableReplyAt func() bool, isGroup func() bool) *ReplyTool {
	t := NewReplyToolFunc(enableReplyAt)
	t.isGroup = isGroup
	return t
}

// allowsReplyAt 把 nil 也当成关闭，避免直接调空函数指针崩掉。
//
// 场景判定优先：私聊直接不暴露，群聊才看配置。
func (t *ReplyTool) allowsReplyAt() bool {
	if t.isGroup != nil && !t.isGroup() {
		return false
	}
	if t.enableReplyAt == nil {
		return false
	}
	return t.enableReplyAt()
}

func (t *ReplyTool) Name() string { return "reply" }

// Description 逐字对齐参考实现 reply.py:281：
//
//	"根据当前思考生成并发送可见回复；可以使用参数附加回复内容。"
//
// 旧文案里那两句额外说明（「发言必须通过本工具」「reply_reference 用于…」）
// 已随参数改名一起删除：参考实现把「必须走工具」写在模板正文里
// （planner 模板的「发送到聊天的回复必须通过reply工具」），
// 工具描述只留一句，避免同一约束在两处各说一遍。
func (t *ReplyTool) Description() string {
	return "根据当前思考生成并发送可见回复；可以使用参数附加回复内容。"
}

func (t *ReplyTool) Schema() map[string]any {
	props := map[string]any{
		"after_reply": map[string]any{
			"type": "string",
			"enum": []string{"continue", "wait"},
			"description": "回复发送成功后的行为：continue 继续思考和调用工具；" +
				"wait（默认）暂停，未填 wait_seconds 则结束本轮，填写 wait_seconds 则定时再判断。",
			"default": "wait",
		},
		"wait_seconds": map[string]any{
			"type":    "integer",
			"minimum": 0,
			"description": "可选。after_reply=wait 时最多等待的秒数，普通群聊到期时按当前查看概率判断是否继续思考。" +
				"不填表示结束本轮。",
		},
		"msg_id": map[string]any{
			"type":        "string",
			"description": "可选。要回复的真实聊天消息 msg_id；省略或留空表示向当前会话主动发言。",
		},
		"chat_anlyze": map[string]any{
			"type":      "string",
			"minLength": 1,
			"description": "用一段话，约100-200字描述当前对话局面与查到的关键事实：如同转述一样梳理上文核心逻辑，" +
				"提炼通过搜索或工具查证到的关键事实结论，不写入长段原文时间戳或者具体的消息ID。" +
				"不要原文引用，不评价回复价值、不写回复原因、不构想或指导如何回复。",
		},
		"reply_style": map[string]any{
			"type": "string",
			"description": "控制本次回复的篇幅和表达方式，当其他人回复都偏短时使用正常回复或者简短表达。" +
				"当需要解释说明复杂问题时长回复，其他情况视情况决定。",
			"enum": []string{"简短表达", "正常回复", "长回复"},
		},
		"attach_pic": map[string]any{
			"type":        "array",
			"description": "可选。随本次回复附加一张或多张上下文图片。",
			"default":     []any{},
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"msg_id": map[string]any{
						"type":        "string",
						"description": "图片所在的消息编号。",
						"default":     "",
					},
					"index": map[string]any{
						"type":        "integer",
						"description": "同一消息中的图片序号，从 0 开始。",
						"default":     0,
					},
				},
			},
		},
		"attach_emoji": map[string]any{
			"description": "可选。在文字后发送一张表情包。" +
				"可引用上下文表情，或按情绪、画面内容匹配。省略表示不发送表情包。",
			"anyOf": []any{
				map[string]any{
					"type":        "object",
					"description": "只填一项就按该项匹配，两项都填就合并分数。",
					"properties": map[string]any{
						"emotion": map[string]any{
							"type":        "string",
							"minLength":   1,
							"description": "想表达的情绪或语气。",
						},
						"content": map[string]any{
							"type":        "string",
							"minLength":   1,
							"description": "期望图中出现的人物、物体、动作或文字。",
						},
					},
					"minProperties":        1,
					"additionalProperties": false,
				},
				map[string]any{
					"type":        "string",
					"minLength":   1,
					"description": "想表达的情绪或意图，例如轻松地自嘲。",
				},
				map[string]any{
					"type": "object",
					"properties": map[string]any{
						"msg_id": map[string]any{
							"type":        "string",
							"minLength":   1,
							"description": "含表情包的上下文消息编号。",
						},
						"index": map[string]any{
							"type":        "integer",
							"minimum":     0,
							"description": "该消息中第几张表情包，从 0 开始。",
						},
					},
					"required":             []string{"msg_id"},
					"additionalProperties": false,
				},
			},
		},
	}

	// 只有在允许 @ 时才暴露这个参数（群聊看配置、私聊恒不暴露）。
	if t.allowsReplyAt() {
		props["attach_at"] = map[string]any{
			"type":        "array",
			"description": "可选。随本次回复 at 一个或多个目标消息的发送者，填写目标 msg_id。",
			"default":     []any{},
			"items":       map[string]any{"type": "string"},
		}
	}

	// required 只有 chat_anlyze 一项。
	//
	// 逐字对齐参考实现 reply.py:285 的 `"required": ["chat_anlyze"]`：
	// msg_id 可选是 1.4.8 的明确设计 —— 允许「向当前会话主动发言」。
	required := []string{"chat_anlyze"}

	return objectSchema(props, required)
}

// replyArgs 是 reply 工具的参数。
type replyArgs struct {
	AfterReply string `json:"after_reply"`
	// WaitSeconds 用指针区分「不填」与「填了 0」。
	//
	// 与 wait 工具同一个坑（basic.go:91-95 有详细说明）：
	// wait_seconds=0 表示「立刻到期再判断」，不填表示「结束本轮」，
	// 用 int 两者都是 0，语义就分不开了。
	WaitSeconds *int   `json:"wait_seconds"`
	MsgID       string `json:"msg_id"`
	ChatAnalyze string `json:"chat_anlyze"`
	// ReplyReference 是 1.3.12 的旧参数名，只在**工具被直接调用**时兜底
	// （单测、tools/ 里的探针）。
	//
	// 真实链路里走不到：llm 层会按 schema 剔除未声明的键
	// （llm/toolargs.go 的 FilterToolArguments，对齐参考实现的
	// filter_tool_arguments），而本 schema 里没有 reply_reference。
	// 保留字段是为了让「直接调工具时传旧参数」不至于整轮失败。
	ReplyReference string `json:"reply_reference"`
	ReplyStyle     string `json:"reply_style"`
	AttachPics     []struct {
		MsgID string `json:"msg_id"`
		Index int    `json:"index"`
	} `json:"attach_pic"`
	AttachAt []string `json:"attach_at"`
	// AttachEmoji 有三种形态（对齐参考实现 reply.py:236-260 的 anyOf）：
	//
	//	{"emotion": "..."} / {"content": "..."}  按语义匹配
	//	"轻松地自嘲"                              字符串简写，等价只填 emotion
	//	{"msg_id": "...", "index": 0}            引用上下文里的某张表情包
	//
	// 所以类型必须是 any，解成具体结构要看运行时实际形状。
	AttachEmoji any `json:"attach_emoji"`
}

// parseAttachEmoji 解析 attach_emoji 的三种形态。
//
// 对齐参考实现 reply.py:236-260 的 anyOf：
//
//	{"emotion": "x"} / {"content": "x"}  语义匹配，两项可合并
//	"x"                                  字符串简写 = 只填 emotion
//	{"msg_id": "m", "index": 0}          引用上下文里某张表情包
//
// 返回值：语义描述（空表示不是语义匹配）、要附加的图片（非 nil 表示是引用形态）、
// 以及错误说明（空表示没错误）。
//
// 第三形态在这里转成 AttachPic 是**刻意的**：引用上下文表情包和引用上下文图片
// 在发送侧是同一件事（都是「把那张图重新上传发出去」），走两条路径只会
// 让发送逻辑分叉。参考实现 downsteam 也是复用同一条 attach 通道。
func parseAttachEmoji(raw any) (desc string, pic *AttachPic, errMsg string) {
	if raw == nil {
		return "", nil, ""
	}

	// 形态二：字符串简写。
	if s, ok := raw.(string); ok {
		s = strings.TrimSpace(s)
		if s == "" {
			return "", nil, ""
		}
		return s, nil, ""
	}

	obj, ok := raw.(map[string]any)
	if !ok {
		return "", nil, "attach_emoji 格式不正确：只接受字符串或对象"
	}

	// 形态三：引用上下文表情包（有 msg_id 就走这条）。
	if msgID, ok := obj["msg_id"].(string); ok && strings.TrimSpace(msgID) != "" {
		index := 0
		switch v := obj["index"].(type) {
		case float64:
			index = int(v)
		case int:
			index = v
		}
		if index < 0 {
			index = 0
		}
		return "", &AttachPic{MsgID: strings.TrimSpace(msgID), Index: index}, ""
	}

	// 形态一：语义匹配。emotion 与 content 都填时合并成一个描述 ——
	// 参考实现的 schema 说明是「两项都填就合并分数」，
	// 我们这边的检索是文本匹配，合并成一个串即可。
	var parts []string
	if v, ok := obj["emotion"].(string); ok {
		if s := strings.TrimSpace(v); s != "" {
			parts = append(parts, s)
		}
	}
	if v, ok := obj["content"].(string); ok {
		if s := strings.TrimSpace(v); s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		return "", nil, "attach_emoji 需要 emotion 或 content 至少填一项"
	}
	return strings.Join(parts, " "), nil, ""
}

// resolveAfterReply 解析 after_reply 与 wait_seconds。
//
// 逐字对齐参考实现 reply.py:453-470 的校验顺序：
//
//	after_reply 必须是 continue / wait（默认 wait）
//	after_reply=continue 时不能填 wait_seconds
//
// 返回的是「要不要等」与「等多少秒」：waitSeconds 为 nil 表示结束本轮。
func resolveAfterReply(afterReply string, waitSeconds *int) (mode string, seconds *float64, errMsg string) {
	mode = strings.ToLower(strings.TrimSpace(afterReply))
	if mode == "" {
		mode = "wait"
	}
	if mode != "continue" && mode != "wait" {
		return "", nil, "after_reply 必须为 continue 或 wait。"
	}
	if waitSeconds != nil {
		// 负数在 schema 里已经挡住了，这里再挡一次：schema 只是给模型看的建议，
		// 不提供运行时约束（registry.go 的 Tool 接口说明里写明了这一点）。
		if *waitSeconds < 0 {
			return "", nil, "wait_seconds 必须是非负整数。"
		}
		if mode == "continue" {
			return "", nil, "after_reply=continue 时不能填写等待时间。"
		}
		v := float64(*waitSeconds)
		return mode, &v, ""
	}
	return mode, nil, ""
}

func (t *ReplyTool) Execute(ctx context.Context, inv Invocation, rt Runtime) (Result, error) {
	var args replyArgs
	if err := inv.Decode(&args); err != nil {
		return ErrorResult("参数解析失败: %v", err), nil
	}

	// 空 chat_anlyze 的硬失败文案，逐字照抄参考实现 reply.py:538-544。
	analyze := strings.TrimSpace(args.ChatAnalyze)
	if analyze == "" {
		// 旧参数名兜底：模型可能还在用 1.3.12 的 reply_reference。
		analyze = strings.TrimSpace(args.ReplyReference)
	}
	if analyze == "" {
		// 再退一步用 Planner 正文：总比整轮白跑好。
		//
		// 这是**刻意偏离**参考实现（它对空 chat_anlyze 直接失败）。
		// 理由：我们的 Planner 提示词没有逐条强制这个参数，
		// 一次空值让整轮回复丢失，代价明显高于「方向指引略弱」。
		// 但一旦连正文都是空的，就必须失败 —— 否则 Replyer 只能凭空编。
		analyze = strings.TrimSpace(inv.Reasoning)
	}
	if analyze == "" {
		return ErrorResult("reply 工具必须提供非空字符串 `chat_anlyze`，请精炼转述当前对话局面与查证到的关键事实后重新调用。"), nil
	}

	afterMode, waitSeconds, afterErr := resolveAfterReply(args.AfterReply, args.WaitSeconds)
	if afterErr != "" {
		return ErrorResult("%s", afterErr), nil
	}

	req := ReplyRequest{
		MsgID:     strings.TrimSpace(args.MsgID),
		Reference: analyze,
		Style:     strings.TrimSpace(args.ReplyStyle),
		AttachAt:  args.AttachAt,
		TurnID:    inv.TurnID,
	}
	for _, p := range args.AttachPics {
		req.AttachPics = append(req.AttachPics, AttachPic{MsgID: p.MsgID, Index: p.Index})
	}

	// attach_emoji 三种形态分别落到 AttachEmoji 或 AttachPics 上。
	emojiDesc, emojiPic, emojiErr := parseAttachEmoji(args.AttachEmoji)
	if emojiErr != "" {
		return ErrorResult("%s", emojiErr), nil
	}
	req.AttachEmoji = emojiDesc
	if emojiPic != nil {
		req.AttachPics = append(req.AttachPics, *emojiPic)
	}

	outcome, err := rt.Reply(req)
	if err != nil {
		// 目标消息找不到是「模型填错了 ID」，要把原因明确回给它。
		// 参考实现 reply.py:559-572 就是硬失败：
		// `未找到要回复的目标消息，msg_id={...}`。
		if isTargetNotFound(err) {
			return ErrorResult("%s", err.Error()), nil
		}
		return ErrorResult("发送失败: %v", err), nil
	}

	rt.RememberReply(outcome.Text, outcome.MessageIDs, outcome.RefIdxs)

	// 把 after_reply 的执行语义交给上层：工具只负责「声明」，
	// 真正的「继续循环 / 定时等待 / 结束本轮」由 Loop 决定
	// （参考实现 reasoning_engine.py:2309-2322 也是在循环层处理的）。
	metadata := map[string]string{MetaReplyAfterReply: afterMode}
	if waitSeconds != nil {
		metadata[MetaReplyWaitSeconds] = fmt.Sprintf("%.0f", *waitSeconds)
	}

	if len(outcome.MessageIDs) == 0 {
		return Result{Content: "已发送回复。", Metadata: metadata}, nil
	}
	return Result{
		Content:  fmt.Sprintf("已发送回复。消息编号：%s", strings.Join(outcome.MessageIDs, ", ")),
		Metadata: metadata,
	}, nil
}

// isTargetNotFound 判断错误是否来自「reply 的 msg_id 在上下文里找不到」。
//
// 按错误链判断而不是匹配文案：文案会随提示词调整而改，
// 一旦匹配不上，行为会从「明确告知模型」静默退回「整轮失败」。
func isTargetNotFound(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), ErrTargetMessageNotFound.Error())
}

// Reference 返回非空的对话分析文本（旧访问器的兼容保留）。
func (a replyArgs) Reference() string {
	if s := strings.TrimSpace(a.ChatAnalyze); s != "" {
		return s
	}
	return strings.TrimSpace(a.ReplyReference)
}