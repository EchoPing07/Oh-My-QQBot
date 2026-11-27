// Package capability 定义插件能力（capability）的权威清单与端口接口。
//
// # 什么是「能力」
//
// 参考实现里叫 capability：插件不能直接访问宿主内部，所有交互都通过
// 一个个具名的能力端口完成，每个能力都要在插件 manifest 的 capabilities
// 数组里声明授权（见 maibot-plugin-sdk 的 guide.md）。
//
// # 清单从哪来
//
// 本文件的 104 项是从 refs/MaiBot v1.4.8 逐条抓出来的，不是凭印象凑的：
//
//	refs/MaiBot/src/plugin_runtime/capabilities/registry.py
//	  → 81 项用 _register("...") 字面量注册
//	  →  3 项用 cap_service.register_capability("...") 直接注册
//	       （webui.claim_upload / internal_chat.identity / internal_chat.send）
//	  → 20 项在 for 循环里批量注册：
//	       personality.{list,get_current,switch}                           = 3
//	       desktop_pet.{status,show,hide,say,set_thinking,refresh_buttons} = 6
//	       desktop_pet.ANIMATION_ACTIONS 里的 6 项                          = 6
//	       files.{list,read_text,download,upload,send}                     = 5
//
// # 一个必须记住的口径陷阱
//
// **只 grep `_register("...")` 字面量会漏掉 20 项。**
// 第一次统计时我就漏了：算出 84 项（81+3），漏掉 4 个 for 循环。
// 只对 84 项会让人误判「我们少实现了 20 项」，或者将来补清单时对不上。
//
// 抓全量的正确做法是三条命令一起跑：
//
//	git show v1.4.8:src/plugin_runtime/capabilities/registry.py \
//	  | Select-String '_register\("([a-z_.0-9]+)"' -AllMatches
//	git show v1.4.8:src/plugin_runtime/capabilities/registry.py \
//	  | Select-String 'register_capability\("([a-z_.0-9]+)"' -AllMatches
//	git show v1.4.8:src/plugin_runtime/capabilities/registry.py | grep 'for .* in'
//
// 与 1.3.12 的差异（升级到 1.4.8 时同步的）：
//
//	新增 maisaka.reply.generate / runtime.set_status_badges / web.search / web.fetch
//	删除 component.update_plugin_config
//	新增 personality.*（3）/ desktop_pet.*（12）/ files.*（5）这 20 项
//
// # 最核心的约定：未接线必须报错，绝不伪造成功
//
// 插件调用一个宿主没注入的能力时，必须拿到明确的「未接线」错误。
// 不允许返回「看起来成功的空结果」—— 那会让插件以为自己发出去了一条消息，
// 而群里什么都没有，排查成本极高。
//
// 这条约定来自 MaiGo（另一个 Go 版 MaiBot 复刻项目）的 CAPABILITIES.md，
// 它的原文是「不会伪造成功」。这是它那份文档里最值得抄的一条。
package capability

import (
	"errors"
	"fmt"
	"sort"
	"sync"
)

// ErrNotWired 表示某项能力端口没有被宿主注入实现。
//
// 与 plugin.ErrNotWired 是同一个语义。这里单独定义一份是为了避免
// plugin 包与 capability 包互相依赖 —— capability 是 plugin 的依赖方，
// 不是被依赖方。
var ErrNotWired = errors.New("capability: 能力端口未接线")

// Name 是能力名。
//
// 用字符串而不是枚举，是因为能力名要和参考实现逐字对齐，
// 也是未来插件 manifest 里 capabilities 数组的取值。
type Name string

// 能力清单，按参考实现的分组排列。
//
// 常量名照能力名直译（点号换成下划线），方便 grep。
const (
	// ===== send.* 发送（7 项）=====

	// SendText 发送纯文本。args: stream_id, text
	SendText Name = "send.text"
	// SendEmoji 发送表情包。args: stream_id, emoji_hash 或 description
	SendEmoji Name = "send.emoji"
	// SendImage 发送图片。args: stream_id, image_base64 或 path
	SendImage Name = "send.image"
	// SendForward 发送合并转发。args: stream_id, messages[]
	SendForward Name = "send.forward"
	// SendHybrid 发送图文混合。args: stream_id, segments[]
	SendHybrid Name = "send.hybrid"
	// SendCommand 以命令形式发送。args: stream_id, command
	SendCommand Name = "send.command"
	// SendCustom 发送平台自定义结构。args: stream_id, payload
	SendCustom Name = "send.custom"

	// ===== llm.* 模型（5 项）=====

	// LLMGenerate 调用模型生成。args: prompt, model_name?, temperature?
	LLMGenerate Name = "llm.generate"
	// LLMGenerateWithTools 带工具调用的生成。args: prompt, tools[]
	LLMGenerateWithTools Name = "llm.generate_with_tools"
	// LLMEmbed 向量化。args: text 或 texts[]
	LLMEmbed Name = "llm.embed"
	// LLMTranscribeAudio 语音转文字。args: audio_base64, format?
	LLMTranscribeAudio Name = "llm.transcribe_audio"
	// LLMGetAvailableModels 列出可用模型。
	LLMGetAvailableModels Name = "llm.get_available_models"

	// ===== config.* 配置（3 项）=====

	// ConfigGet 读宿主配置的某个键。args: key
	ConfigGet Name = "config.get"
	// ConfigGetPlugin 读本插件自己的配置。
	ConfigGetPlugin Name = "config.get_plugin"
	// ConfigGetAll 读全部配置（脱敏后）。
	ConfigGetAll Name = "config.get_all"

	// ===== database.* 数据库（5 项）=====

	// DatabaseQuery 执行查询。args: sql, params[]
	DatabaseQuery Name = "database.query"
	// DatabaseSave 保存一条记录。args: table, record
	DatabaseSave Name = "database.save"
	// DatabaseGet 按主键取记录。args: table, id
	DatabaseGet Name = "database.get"
	// DatabaseDelete 按主键删记录。args: table, id
	DatabaseDelete Name = "database.delete"
	// DatabaseCount 统计记录数。args: table, where?
	DatabaseCount Name = "database.count"

	// ===== chat.* 聊天流（7 项）=====

	// ChatGetAllStreams 取全部聊天流。args: platform?
	ChatGetAllStreams Name = "chat.get_all_streams"
	// ChatGetAvatar 取头像。args: platform, target_id, target_type
	//
	// 对应参考实现的「适配器与 SDK 的头像查询接口」（1.3.2 引入）：
	// 适配器实现时声明公开 API adapter.avatar.get，未声明的视为不支持头像。
	ChatGetAvatar Name = "chat.get_avatar"
	// ChatGetGroupStreams 取全部群聊流。args: platform?
	ChatGetGroupStreams Name = "chat.get_group_streams"
	// ChatGetPrivateStreams 取全部私聊流。args: platform?
	ChatGetPrivateStreams Name = "chat.get_private_streams"
	// ChatOpenSession 打开或创建聊天流。args: platform, chat_type, group_id/user_id
	ChatOpenSession Name = "chat.open_session"
	// ChatGetStreamByGroupID 按群号找聊天流。args: group_id, platform?
	ChatGetStreamByGroupID Name = "chat.get_stream_by_group_id"
	// ChatGetStreamByUserID 按用户 ID 找私聊流。args: user_id, platform?
	ChatGetStreamByUserID Name = "chat.get_stream_by_user_id"

	// ===== message.* 消息（6 项）=====

	// MessageGetByTime 按时间范围取消息。args: start, end, platform?
	MessageGetByTime Name = "message.get_by_time"
	// MessageGetByTimeInChat 按时间范围取某个聊天流的消息并构建可读文本。
	MessageGetByTimeInChat Name = "message.get_by_time_in_chat"
	// MessageGetByID 按消息 ID 取消息。args: message_id
	MessageGetByID Name = "message.get_by_id"
	// MessageGetRecent 取最近消息。args: stream_id, limit?
	MessageGetRecent Name = "message.get_recent"
	// MessageCountNew 统计新消息数。args: stream_id, after?
	MessageCountNew Name = "message.count_new"
	// MessageBuildReadable 把消息构建成可读文本。args: messages[]
	MessageBuildReadable Name = "message.build_readable"

	// ===== maisaka.* 对话运行（4 项）=====

	// MaisakaContextAppend 向聊天流上下文追加一条消息。
	MaisakaContextAppend Name = "maisaka.context.append"
	// MaisakaContextResolveImage 读取上下文里的图片。
	MaisakaContextResolveImage Name = "maisaka.context.resolve_image"
	// MaisakaProactiveTrigger 请求主动处理一轮对话。
	MaisakaProactiveTrigger Name = "maisaka.proactive.trigger"
	// MaisakaReplyGenerate 长文生成（1.4.8 新增，需 Host 1.3.13+）。
	MaisakaReplyGenerate Name = "maisaka.reply.generate"

	// ===== person.* 用户（3 项）=====

	// PersonGetID 按平台用户 ID 取 person_id。args: platform, user_id
	PersonGetID Name = "person.get_id"
	// PersonGetIDByName 按用户名取 person_id。args: person_name
	PersonGetIDByName Name = "person.get_id_by_name"
	// PersonGetValue 取用户字段值。args: person_id, field_name
	PersonGetValue Name = "person.get_value"

	// ===== emoji.* 表情包（8 项）=====

	// EmojiGetByDescription 按描述检索表情包。
	EmojiGetByDescription Name = "emoji.get_by_description"
	// EmojiGetRandom 随机取一个表情包。
	EmojiGetRandom Name = "emoji.get_random"
	// EmojiGetCount 统计表情包数量。
	EmojiGetCount Name = "emoji.get_count"
	// EmojiGetEmotions 列出全部情绪标签。
	EmojiGetEmotions Name = "emoji.get_emotions"
	// EmojiGetAll 列出全部表情包。
	EmojiGetAll Name = "emoji.get_all"
	// EmojiGetInfo 取单个表情包信息。args: emoji_hash
	EmojiGetInfo Name = "emoji.get_info"
	// EmojiRegister 注册一个表情包。args: binary_base64, description?
	EmojiRegister Name = "emoji.register"
	// EmojiDelete 删除表情包。args: emoji_hash
	EmojiDelete Name = "emoji.delete"

	// ===== frequency.* 频率控制（3 项）=====

	// FrequencyGetCurrentTalkValue 取当前开口率。
	FrequencyGetCurrentTalkValue Name = "frequency.get_current_talk_value"
	// FrequencySetAdjust 设置调节值。
	FrequencySetAdjust Name = "frequency.set_adjust"
	// FrequencyGetAdjust 取调节值。
	FrequencyGetAdjust Name = "frequency.get_adjust"

	// ===== tool.* 工具（1 项）=====

	// ToolGetDefinitions 取全部可给模型用的工具定义。
	ToolGetDefinitions Name = "tool.get_definitions"

	// ===== api.* 插件间接口（4 项）=====

	// APICall 调用其他插件声明的 API。args: plugin_id, api_name, args
	APICall Name = "api.call"
	// APIGet 取某个 API 的元信息。
	APIGet Name = "api.get"
	// APIList 列出全部 API。
	APIList Name = "api.list"
	// APIReplaceDynamic 替换插件的动态 API 集合。
	APIReplaceDynamic Name = "api.replace_dynamic"

	// ===== component.* 组件与插件管理（10 项）=====

	// ComponentGetAllPlugins 取全部插件（含未加载）。
	ComponentGetAllPlugins Name = "component.get_all_plugins"
	// ComponentGetPluginInfo 取单个插件信息。
	ComponentGetPluginInfo Name = "component.get_plugin_info"
	// ComponentGetPluginConfigSchema 取插件的配置 Schema。
	ComponentGetPluginConfigSchema Name = "component.get_plugin_config_schema"
	// ComponentListLoadedPlugins 列出已加载插件。
	ComponentListLoadedPlugins Name = "component.list_loaded_plugins"
	// ComponentListRegisteredPlugins 列出已注册插件。
	ComponentListRegisteredPlugins Name = "component.list_registered_plugins"
	// ComponentEnable 启用组件。
	ComponentEnable Name = "component.enable"
	// ComponentDisable 停用组件。
	ComponentDisable Name = "component.disable"
	// ComponentLoadPlugin 加载插件。
	ComponentLoadPlugin Name = "component.load_plugin"
	// ComponentUnloadPlugin 卸载插件。
	ComponentUnloadPlugin Name = "component.unload_plugin"
	// ComponentReloadPlugin 重载插件。
	ComponentReloadPlugin Name = "component.reload_plugin"

	// ===== knowledge.* 知识库（1 项）=====

	// KnowledgeSearch 检索知识库。args: query, limit?
	KnowledgeSearch Name = "knowledge.search"

	// ===== market.* 插件市场（3 项）=====

	// MarketSearch 搜索插件市场。
	MarketSearch Name = "market.search"
	// MarketGetDetail 取插件详情。
	MarketGetDetail Name = "market.get_detail"
	// MarketGetReadme 取插件 README。
	MarketGetReadme Name = "market.get_readme"

	// ===== statistics.* 统计（7 项）=====

	// StatisticsLocalModels 模型维度汇总。
	StatisticsLocalModels Name = "statistics.local.models"
	// StatisticsLocalModelTrend 模型调用趋势。
	StatisticsLocalModelTrend Name = "statistics.local.model_trend"
	// StatisticsLocalTokenTrend Token 使用趋势。
	StatisticsLocalTokenTrend Name = "statistics.local.token_trend"
	// StatisticsLocalTokenDistribution Token 使用分布。
	StatisticsLocalTokenDistribution Name = "statistics.local.token_distribution"
	// StatisticsLocalMessageTrend 消息量趋势。
	StatisticsLocalMessageTrend Name = "statistics.local.message_trend"
	// StatisticsLocalToolTrend 工具调用趋势。
	StatisticsLocalToolTrend Name = "statistics.local.tool_trend"
	// StatisticsLocalOnlineTimeTrend 在线时长趋势。
	StatisticsLocalOnlineTimeTrend Name = "statistics.local.online_time_trend"

	// ===== 其余单项 =====

	// RenderHTML2PNG 把 HTML 渲染成 PNG。args: html, selector?
	RenderHTML2PNG Name = "render.html2png"
	// RuntimeSetStatusBadges 设置运行时状态徽章（1.4.8 新增）。
	RuntimeSetStatusBadges Name = "runtime.set_status_badges"
	// WebSearch 联网搜索（1.4.8 新增）。args: query, max_results?
	WebSearch Name = "web.search"
	// WebFetch 读取网页正文（1.4.8 新增）。args: url
	WebFetch Name = "web.fetch"

	// ===== internal_chat.* 内部统一聊天（2 项）=====

	// InternalChatIdentity 取内部统一聊天的主人身份。
	InternalChatIdentity Name = "internal_chat.identity"
	// InternalChatSend 以主人身份发一条消息。args: text
	InternalChatSend Name = "internal_chat.send"

	// ===== personality.* 人设备选（3 项）=====
	//
	// 参考实现里这三项在 registry.py 的 for 循环里批量注册
	// （`for action in ("list", "get_current", "switch")`）。
	// 需要 SDK 2.20.0+ 与提供 personality.* 的 Host。

	// PersonalityList 列出全部备选人设。
	PersonalityList Name = "personality.list"
	// PersonalityGetCurrent 取当前人设。
	PersonalityGetCurrent Name = "personality.get_current"
	// PersonalitySwitch 按名称切换人设并持久化。args: name
	PersonalitySwitch Name = "personality.switch"

	// ===== desktop_pet.* 桌宠（12 项）=====
	//
	// 参考实现里分两段循环注册：
	//   `for action in ("status","show","hide","say","set_thinking","refresh_buttons")`
	//   `for action in desktop_pet.ANIMATION_ACTIONS`
	//
	// 本项目明确不做电脑操作 / 桌面端，这 12 项长期会是未接线状态。
	// 保留在清单里是为了「权威清单完整」—— 否则将来核对时会
	// 误以为参考实现只有 92 项。

	// DesktopPetStatus 桌宠状态。
	DesktopPetStatus Name = "desktop_pet.status"
	// DesktopPetShow 显示桌宠。
	DesktopPetShow Name = "desktop_pet.show"
	// DesktopPetHide 隐藏桌宠。
	DesktopPetHide Name = "desktop_pet.hide"
	// DesktopPetSay 让桌宠说一句话。
	DesktopPetSay Name = "desktop_pet.say"
	// DesktopPetSetThinking 设置桌宠的思考状态。
	DesktopPetSetThinking Name = "desktop_pet.set_thinking"
	// DesktopPetRefreshButtons 刷新桌宠按钮。
	DesktopPetRefreshButtons Name = "desktop_pet.refresh_buttons"
	// DesktopPetGetSkin 取桌宠皮肤。
	DesktopPetGetSkin Name = "desktop_pet.get_skin"
	// DesktopPetListAnimations 列出可用动画。
	DesktopPetListAnimations Name = "desktop_pet.list_animations"
	// DesktopPetPlayAnimation 播放指定动画。
	DesktopPetPlayAnimation Name = "desktop_pet.play_animation"
	// DesktopPetPlayEvent 播放事件动画。
	DesktopPetPlayEvent Name = "desktop_pet.play_event"
	// DesktopPetStopAnimation 停止当前动画。
	DesktopPetStopAnimation Name = "desktop_pet.stop_animation"
	// DesktopPetAnimationStatus 查动画状态。
	DesktopPetAnimationStatus Name = "desktop_pet.animation_status"

	// ===== files.* 文件能力（5 项）=====
	//
	// 参考实现 `for name in ("files.list","files.read_text","files.download",
	// "files.upload","files.send")`，实现来自 src/files/capability.py。
	// 需要配套启用主程序文件服务。

	// FilesList 列出文件。
	FilesList Name = "files.list"
	// FilesReadText 读取文本文件。
	FilesReadText Name = "files.read_text"
	// FilesDownload 下载文件。
	FilesDownload Name = "files.download"
	// FilesUpload 上传文件。
	FilesUpload Name = "files.upload"
	// FilesSend 发送文件到聊天。
	FilesSend Name = "files.send"

	// ===== webui.* WebUI（1 项）=====

	// WebUIClaimUpload 领取 WebUI 上传的图片。
	WebUIClaimUpload Name = "webui.claim_upload"
)

// all 是权威清单，顺序与参考实现的注册顺序一致（便于对照）。
//
// 新增能力必须同时加到 all 里，否则 SelfCheck 会报「常量不在清单」，
// 测试会失败 —— 这就是防止「加了常量却忘了登记」的护栏。
var all = []Name{
	SendText, SendEmoji, SendImage, SendForward, SendHybrid, SendCommand, SendCustom,

	LLMGenerate, LLMGenerateWithTools, LLMEmbed, LLMTranscribeAudio, LLMGetAvailableModels,

	ConfigGet, ConfigGetPlugin, ConfigGetAll,

	DatabaseQuery, DatabaseSave, DatabaseGet, DatabaseDelete, DatabaseCount,

	ChatGetAllStreams, ChatGetAvatar, ChatGetGroupStreams, ChatGetPrivateStreams,
	ChatOpenSession, ChatGetStreamByGroupID, ChatGetStreamByUserID,

	MessageGetByTime, MessageGetByTimeInChat, MessageGetByID, MessageGetRecent,
	MessageCountNew, MessageBuildReadable,

	MaisakaContextAppend, MaisakaContextResolveImage, MaisakaProactiveTrigger,
	MaisakaReplyGenerate,

	PersonGetID, PersonGetValue, PersonGetIDByName,

	EmojiGetByDescription, EmojiGetRandom, EmojiGetCount, EmojiGetEmotions,
	EmojiGetAll, EmojiGetInfo, EmojiRegister, EmojiDelete,

	FrequencyGetCurrentTalkValue, FrequencySetAdjust, FrequencyGetAdjust,

	ToolGetDefinitions,

	APICall, APIGet, APIList, APIReplaceDynamic,

	ComponentGetAllPlugins, ComponentGetPluginInfo, ComponentGetPluginConfigSchema,
	ComponentListLoadedPlugins, ComponentListRegisteredPlugins,
	ComponentEnable, ComponentDisable,
	ComponentLoadPlugin, ComponentUnloadPlugin, ComponentReloadPlugin,

	KnowledgeSearch,

	MarketSearch, MarketGetDetail, MarketGetReadme,

	StatisticsLocalModels, StatisticsLocalModelTrend, StatisticsLocalTokenTrend,
	StatisticsLocalTokenDistribution, StatisticsLocalMessageTrend,
	StatisticsLocalToolTrend, StatisticsLocalOnlineTimeTrend,

	RenderHTML2PNG, RuntimeSetStatusBadges, WebSearch, WebFetch,

	InternalChatIdentity, InternalChatSend,

	PersonalityList, PersonalityGetCurrent, PersonalitySwitch,

	DesktopPetStatus, DesktopPetShow, DesktopPetHide, DesktopPetSay,
	DesktopPetSetThinking, DesktopPetRefreshButtons,
	DesktopPetGetSkin, DesktopPetListAnimations, DesktopPetPlayAnimation,
	DesktopPetPlayEvent, DesktopPetStopAnimation, DesktopPetAnimationStatus,

	FilesList, FilesReadText, FilesDownload, FilesUpload, FilesSend,

	WebUIClaimUpload,
}

// All 返回权威能力清单的副本。调用方改返回值不影响内部状态。
func All() []Name {
	return append(make([]Name, 0, len(all)), all...)
}

// Count 返回权威清单的项数。
//
// 期望值是 104：
//
//	registry.py 的 81 项字面量 _register
//	  + 3 项直接 register_capability（webui.claim_upload / internal_chat.*）
//	  + 20 项 for 循环批量注册（personality 3 / desktop_pet 12 / files 5）
//
// 参考实现升级后这个数字会变，改的时候要同步改测试里的断言。
//
// 注意：只数 `_register("...")` 字面量会得到 81（或加上 3 项直接注册得 84），
// 那是漏了循环的 20 项 —— 这个坑详见包注释里的「口径陷阱」。
func Count() int { return len(all) }

// Known 判断能力名是否在权威清单里。
func Known(name Name) bool {
	for _, n := range all {
		if n == name {
			return true
		}
	}
	return false
}

// Group 返回能力名所属的分组（点号前那段）。
//
// 空能力名返回空串。用于按分组统计与自检。
func (n Name) Group() string {
	s := string(n)
	for i := 0; i < len(s); i++ {
		if s[i] == '.' {
			return s[:i]
		}
	}
	return s
}

// String 实现 fmt.Stringer。
func (n Name) String() string { return string(n) }

// Registry 是宿主侧的能力注册表。
//
// 它的职责是让宿主声明「本构建版本实际接线了哪些能力」，
// 未接线的能力在插件调用时返回 ErrNotWired。
//
// 与 plugin.Context 的关系：Context 按能力名存端口实例，
// Registry 记录哪些能力名有实现（用于自检与对外汇报）。
// 两者不合并，是因为 Context 是每插件一份（插件可能只有部分授权），
// Registry 是宿主全局一份。
type Registry struct {
	mu    sync.RWMutex
	impls map[Name]Impl
}

// Impl 是一项能力的实现。
//
// 用 any 而不是具体接口：不同能力的参数形态差异极大，
// 用统一的 Call 会让每个调用点都要做类型断言。
// 宿主按能力名注册强类型的实现，插件侧通过 TypePort[T] 取。
type Impl any

// NewRegistry 创建空的能力注册表。
func NewRegistry() *Registry {
	return &Registry{impls: make(map[Name]Impl)}
}

// Register 注册一项能力的实现。
//
// 能力名必须来自权威清单：随便起名字的能力没人会调用，等于死配置。
// 重复注册直接报错，不静默覆盖。
func (r *Registry) Register(name Name, impl Impl) error {
	if name == "" {
		return fmt.Errorf("capability: 能力名不能为空")
	}
	if !Known(name) {
		return fmt.Errorf("capability: 能力 %q 不在权威清单里（共 %d 项）", name, len(all))
	}
	if impl == nil {
		return fmt.Errorf("capability: 能力 %q 的实现为 nil", name)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.impls[name]; exists {
		return fmt.Errorf("capability: 能力 %q 重复注册", name)
	}
	r.impls[name] = impl
	return nil
}

// MustRegister 注册并 panic，用于宿主装配期。
func (r *Registry) MustRegister(name Name, impl Impl) {
	if err := r.Register(name, impl); err != nil {
		panic(err)
	}
}

// Lookup 取一项能力的实现。
//
// 未接线时返回 ErrNotWired 包装，带能力名。
// 这是「不伪造成功」约定的落地点：宿主没接线的能力，插件一定拿到错误。
func (r *Registry) Lookup(name Name) (Impl, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	impl, ok := r.impls[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotWired, name)
	}
	return impl, nil
}

// Wired 判断某项能力是否已接线。
func (r *Registry) Wired(name Name) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.impls[name]
	return ok
}

// WiredNames 返回已接线的能力名，按字典序。
func (r *Registry) WiredNames() []Name {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Name, 0, len(r.impls))
	for name := range r.impls {
		out = append(out, name)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// SelfCheck 返回权威清单里尚未接线的能力名，按清单顺序。
//
// 宿主启动时调用它并把结果打进日志：这样「本版本有哪些能力没接」
// 是一眼可见的事实，而不是等插件调用时才炸。
//
// 注意：返回非空不是错误。我们的构建本来就只实现一部分能力 ——
// AGENTS.md 里明确不做 MCP、子代理、电脑操作、联网搜索、遥测、i18n，
// 那些能力长期会是未接线状态。它是「事实汇报」，不是「失败」。
func (r *Registry) SelfCheck() []Name {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]Name, 0)
	for _, name := range all {
		if _, ok := r.impls[name]; !ok {
			out = append(out, name)
		}
	}
	return out
}

// Coverage 返回已接线能力数与总数。
func (r *Registry) Coverage() (wired, total int) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.impls), len(all)
}

// UnwiredError 构造一个带能力名的未接线错误。
//
// 供宿主在「能力已注册但端口未注入」这种更细的情形下使用。
func UnwiredError(name Name) error {
	return fmt.Errorf("%w: %s", ErrNotWired, name)
}
