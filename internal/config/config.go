// Package config 负责加载、校验与热重载 TOML 配置。
// 对应 MaiBot 的 src/config，但只保留精简版需要的配置节。
package config

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// Config 是 bot_config.toml 的根结构。
type Config struct {
	Bot         BotConfig         `toml:"bot"`
	Personality PersonalityConfig `toml:"personality"`
	Chat        ChatConfig        `toml:"chat"`
	LLM         LLMConfig         `toml:"llm"`
	QQ          QQConfig          `toml:"qq"`
	Message     MessageConfig     `toml:"message"`
	Response    ResponseConfig    `toml:"response"`
	Log         LogConfig         `toml:"log"`
	Web         WebConfig         `toml:"web"`
	Database    DatabaseConfig    `toml:"database"`
	Memory      MemoryConfig      `toml:"memory"`
	Emoji       EmojiConfig       `toml:"emoji"`
	Learning    LearningConfig    `toml:"learning"`
	Keyword     KeywordConfig     `toml:"keyword"`
	Visual      VisualConfig      `toml:"visual"`
}

// MemoryConfig 是长期记忆配置。
type MemoryConfig struct {
	// Enabled 总开关。关闭后不摘要、不注入画像、不注册 query_memory。
	Enabled bool `toml:"enabled"`
	// SummaryEnabled 控制历史裁切时是否生成聊天回想。
	SummaryEnabled bool `toml:"summary_enabled"`
	// ProfileEnabled 控制是否自动注入人物画像。
	ProfileEnabled bool `toml:"profile_enabled"`
	// SummaryMinMessages 是触发摘要所需的最少被裁切消息数。
	// 太少不值得花一次模型调用。
	SummaryMinMessages int `toml:"summary_min_messages"`
	// SummaryMaxInputChars 是摘要请求的输入上限，超出部分截断。
	// 对应参考实现的 MAX_SUMMARY_INPUT_CHARS = 16000。
	SummaryMaxInputChars int `toml:"summary_max_input_chars"`
	// QueryDefaultLimit 是 query_memory 的默认返回条数。
	QueryDefaultLimit int `toml:"query_default_limit"`
	// QueryMaxLimit 是 query_memory 允许的上限，防止模型一键拉全库。
	QueryMaxLimit int `toml:"query_max_limit"`
	// ProfileMaxChars 是单份画像注入的最大字数。
	// 对应参考实现的 PROFILE_TEXT_MAX_CHARS = 900。
	ProfileMaxChars int `toml:"profile_max_chars"`
	// ProfileMaxPersons 是一次最多注入几个人物的画像。
	ProfileMaxPersons int `toml:"profile_max_persons"`
	// ProfileUpdateIntervalMessages 是同一人积累多少条消息后更新一次画像。
	ProfileUpdateIntervalMessages int `toml:"profile_update_interval_messages"`

	// VectorCandidateLimit 是向量检索时一次载入多少条候选记忆。
	//
	// SQLite 没有向量索引，只能全表扫后逐个算余弦。这个值决定了
	// 「最多扫多少条」，直接影响检索延迟。1000 条约 4MB 内存、几毫秒 CPU，
	// 够用很久；真的撑不住了再考虑引入 sqlite-vec 之类的扩展。
	VectorCandidateLimit int `toml:"vector_candidate_limit"`
	// VectorMinScore 是余弦相似度的最低门槛。
	//
	// 没有门槛的后果：问一句完全无关的话，也会因为「总得返回点什么」
	// 把分数 0.1 的记忆塞进上下文，反而干扰模型判断。
	// 0.35 来自实测：真正相关的记忆一般 0.45~0.65，
	// 无关的落在 0.1~0.3。
	VectorMinScore float64 `toml:"vector_min_score"`
}

// EmojiConfig 是表情包配置。
type EmojiConfig struct {
	// Enabled 总开关。
	Enabled bool `toml:"enabled"`
	// CollectEnabled 是否自动收藏别人发的表情包。
	CollectEnabled bool `toml:"collect_enabled"`
	// MaxSizeKB 是单个表情包的大小上限，超出不收藏。
	MaxSizeKB int `toml:"max_size_kb"`
	// MaxCount 是表情包库容量上限，满了不再收藏新的。
	MaxCount int `toml:"max_count"`
	// Dir 是表情包文件存放目录（相对工作目录）。
	Dir string `toml:"dir"`
	// SendProbability 是 Planner 被提示可以发表情包的概率，0 表示不提示。
	SendProbability float64 `toml:"send_probability"`
}

// LearningConfig 是表达学习与黑话学习配置。
type LearningConfig struct {
	// ExpressionEnabled 开启表达学习（从群聊里学说话方式）。
	ExpressionEnabled bool `toml:"expression_enabled"`
	// JargonEnabled 开启黑话学习。
	JargonEnabled bool `toml:"jargon_enabled"`
	// IntervalMinutes 是学习任务的触发间隔。
	// 学习要花模型调用，别设得太勤。
	IntervalMinutes int `toml:"interval_minutes"`
	// MinMessages 是触发一次学习所需的最少新消息数。
	MinMessages int `toml:"min_messages"`
	// ExpressionMaxUsed 是注入给 Replyer 的表达条数上限。
	ExpressionMaxUsed int `toml:"expression_max_used"`

	// LearningBlacklist 是**不学习其发言**的用户（按平台 + 用户 ID 精确匹配）。
	//
	// 对应参考实现 official_configs.py:4100-4105 的 LearningBlacklistUser，
	// 以及 expression_learner.py:700-716 的过滤：按**来源消息的真实用户**
	// 逐条过滤，不是把整批丢掉 —— 一批 100 条里某人说了 3 条，
	// 只跳过那 3 条，其余照常学。
	//
	// 为什么需要：群里有人明确不想被机器人学说话方式（或者被学去
	// 复读会很尴尬）。没有这个开关时，唯一办法是关掉整个学习功能。
	LearningBlacklist []LearningBlacklistUser `toml:"learning_blacklist"`
}

// LearningBlacklistUser 是一个「不学他说话」的用户。
//
// Platform 与 UserID 都必须精确匹配 —— 不同平台的用户 ID 可能撞号，
// 只按 UserID 匹配会把另一个平台的同号用户也屏蔽掉。
type LearningBlacklistUser struct {
	Platform string `toml:"platform"`
	UserID   string `toml:"user_id"`
}

// KeywordRule 是一条关键词反应规则。
// 字段与 MaiBot KeywordRuleConfig 对齐。
type KeywordRule struct {
	// Keywords 命中任意一个即触发。
	Keywords []string `toml:"keywords"`
	// Regex 命中任意一个即触发。compile 失败在 Validate 里报错。
	Regex []string `toml:"regex"`
	// Reaction 是命中后追加给 Replyer 的提示，不是直接发送的内容。
	Reaction string `toml:"reaction"`
}

// KeywordConfig 是关键词反应配置。
type KeywordConfig struct {
	// Rules 是全部规则。
	Rules []KeywordRule `toml:"rules"`
}

// BotConfig 是机器人的身份配置。
type BotConfig struct {
	// Platform 固定为 qq，保留字段以便未来扩展。
	Platform string `toml:"platform"`
	// AccountID 是机器人自己的 openid，由网关 READY 事件回填。
	AccountID string `toml:"account_id"`
	// Nickname 是机器人在群里显示和自称时使用的名字。
	// 默认值只是「开箱即用」的随手一个名字，用户改成任何名字都不应影响程序行为。
	Nickname string `toml:"nickname"`
	// AliasNames 是别人可能用来称呼机器人的名字，用于辅助识别提及。
	AliasNames []string `toml:"alias_names"`
}

// PersonalityProfile 是一套可切换的人设快照。
//
// 对应参考实现 `PersonalityProfile`（official_configs.py:147-167）：
// 人设不是单个字段，而是一整套（人格 / 行为风格 / 表达风格 /
// 群聊与私聊提示词 / 备用表达风格与概率）。
//
// 为什么必须整套存：这些字段是互相配合的。只存 personality 再切回来时
// 会留下「上一套的行为风格 + 这一套的人格」这种自相矛盾的组合，
// 而那种组合不会报错，只会让机器人性格变得莫名其妙。
type PersonalityProfile struct {
	Name string `toml:"name"`
	// Personality 是机器人的身份设定。
	Personality string `toml:"personality"`
	// BehaviorStyle 是 Planner 使用的行动准则。
	BehaviorStyle string `toml:"behavior_style"`
	// ReplyStyle 是平时说话的风格。
	ReplyStyle string `toml:"reply_style"`
	// GroupChatPrompt / PrivateChatPrompt 是群聊/私聊的额外注意事项。
	//
	// 它们在 Chat.Style 里，但属于「人设」的一部分 ——
	// 参考的 PersonalityProfile 就包含这两项（official_configs.py:160-163）。
	GroupChatPrompt   string `toml:"group_chat_prompt"`
	PrivateChatPrompt string `toml:"private_chat_prompt"`
	// MultipleReplyStyle 是备用表达风格，触发后只影响本次回复。
	MultipleReplyStyle []string `toml:"multiple_reply_style"`
	// MultipleProbability 是随机启用备用风格的概率。
	MultipleProbability float64 `toml:"multiple_probability"`
}

// PersonalityConfig 是人格配置。
type PersonalityConfig struct {
	// Personality 是机器人的身份设定。
	Personality string `toml:"personality"`
	// BehaviorStyle 是 Planner 使用的行动准则。
	BehaviorStyle string `toml:"behavior_style"`
	// ReplyStyle 是平时说话的风格。
	ReplyStyle string `toml:"reply_style"`
	// MultipleReplyStyle 是备用表达风格，触发后只影响本次回复。
	MultipleReplyStyle []string `toml:"multiple_reply_style"`
	// MultipleProbability 是随机启用备用风格的概率。
	MultipleProbability float64 `toml:"multiple_probability"`

	// Profiles 是备选人设库，由 WebUI 保存与切换。
	//
	// 对应参考实现 official_configs.py:174-175 的 `profiles`。
	// 运行期**不读**它 —— 实际生效的始终是上面那几个字段；
	// 切换人设 = 把库里的某一套写进上面几个字段。
	// 这样运行时只有一条读取路径，「切没切成功」一目了然。
	Profiles []PersonalityProfile `toml:"profiles"`
	// SelectedProfile 是当前人设名（仅用于界面显示「现在用哪一套」）。
	//
	// 空串表示「当前字段不是从人设库来的」（用户手改过或刚装上）。
	// 它是展示用的元信息，**不参与任何运行期决策**。
	SelectedProfile string `toml:"selected_profile"`
}

// ApplyPersonalityProfile 把库里某一套人设写进运行时字段。
//
// 参考实现的 WebUI 切换走「保存后热重载」；我们这里是一个纯函数，
// 由 WebUI 的保存路径调用（保存 = 切换）。
//
// 返回错误而不是静默不做事：人设名拼错时静默成功会让用户
// 以为切换生效了，而实际行为一点没变（AGENTS 第 50 条同款）。
func (c *Config) ApplyPersonalityProfile(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("人设名不能为空")
	}
	for _, p := range c.Personality.Profiles {
		if strings.TrimSpace(p.Name) != name {
			continue
		}
		c.Personality.Personality = p.Personality
		c.Personality.BehaviorStyle = p.BehaviorStyle
		c.Personality.ReplyStyle = p.ReplyStyle
		c.Personality.MultipleReplyStyle = append([]string(nil), p.MultipleReplyStyle...)
		c.Personality.MultipleProbability = p.MultipleProbability
		// 群/私聊提示词也一起切回去 —— 否则换了人设但语气约束还是旧的。
		if p.GroupChatPrompt != "" {
			c.Chat.Style.GroupChatPrompt = p.GroupChatPrompt
		}
		if p.PrivateChatPrompt != "" {
			c.Chat.Style.PrivateChatPrompt = p.PrivateChatPrompt
		}
		c.Personality.SelectedProfile = name
		return nil
	}
	return fmt.Errorf("人设 %q 不存在", name)
}

// SavePersonalityProfile 把当前人设字段存成库里的一套（按名字覆盖或新增）。
//
// 与 ApplyPersonalityProfile 互为反向操作：一个「读出来用」，一个「存进去」。
func (c *Config) SavePersonalityProfile(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("人设名不能为空")
	}
	snapshot := PersonalityProfile{
		Name:                name,
		Personality:         c.Personality.Personality,
		BehaviorStyle:       c.Personality.BehaviorStyle,
		ReplyStyle:          c.Personality.ReplyStyle,
		MultipleReplyStyle:  append([]string(nil), c.Personality.MultipleReplyStyle...),
		MultipleProbability: c.Personality.MultipleProbability,
		GroupChatPrompt:     c.Chat.Style.GroupChatPrompt,
		PrivateChatPrompt:   c.Chat.Style.PrivateChatPrompt,
	}

	for i := range c.Personality.Profiles {
		if strings.TrimSpace(c.Personality.Profiles[i].Name) == name {
			c.Personality.Profiles[i] = snapshot
			c.Personality.SelectedProfile = name
			return nil
		}
	}
	c.Personality.Profiles = append(c.Personality.Profiles, snapshot)
	c.Personality.SelectedProfile = name
	return nil
}

// DeletePersonalityProfile 从库里删掉一套人设。
//
// 正在使用的那套**允许删**，但不改当前字段 —— 删掉的是「库里的备份」，
// 当前生效的人设不受影响。这样「先删再改」不会因为顺序问题丢失内容，
// 代价是删完之后 SelectedProfile 指向一个不存在的人设，
// 所以删当前那套时顺手清掉 SelectedProfile（它只是展示用的元信息）。
func (c *Config) DeletePersonalityProfile(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("人设名不能为空")
	}
	kept := make([]PersonalityProfile, 0, len(c.Personality.Profiles))
	found := false
	for _, p := range c.Personality.Profiles {
		if strings.TrimSpace(p.Name) == name {
			found = true
			continue
		}
		kept = append(kept, p)
	}
	if !found {
		return fmt.Errorf("人设 %q 不存在", name)
	}
	c.Personality.Profiles = kept
	if strings.TrimSpace(c.Personality.SelectedProfile) == name {
		c.Personality.SelectedProfile = ""
	}
	return nil
}

// ChatConfig 是聊天行为配置。
type ChatConfig struct {
	// MaxContextSize 是群聊回复时参考的最近消息数量。
	MaxContextSize int `toml:"max_context_size"`
	// MaxPrivateContextSize 是私聊上下文数量。
	MaxPrivateContextSize int `toml:"max_private_context_size"`

	// UseTokenLimit 开启后按「模型返回的输入 token 数」触发裁切，
	// 而不是按消息条数。对齐参考实现 official_configs.py:889。
	//
	// 为什么需要它：条数是粗粒度代理指标，同样 40 条消息可能是
	// 几百 token（短句刷屏）也可能是几万 token（长文 + 图片描述）。
	// 按条数裁切会让前者裁得太早、后者爆上下文。
	UseTokenLimit bool `toml:"use_token_limit"`
	// MaxContextTokens 是群聊的 token 上限。UseTokenLimit 打开时生效。
	MaxContextTokens int `toml:"max_context_tokens"`
	// PrivateUseTokenLimit / PrivateMaxContextTokens 是私聊版本。
	PrivateUseTokenLimit    bool `toml:"private_use_token_limit"`
	PrivateMaxContextTokens int  `toml:"private_max_context_tokens"`
	// EnableReplyAt 允许回复时 @ 用户。
	EnableReplyAt bool `toml:"enable_reply_at"`
	// Timing 是回复时机配置。
	Timing ReplyTimingConfig `toml:"timing"`
	// Style 是回复方式配置。
	Style ReplyStyleConfig `toml:"style"`
}

// ReplyTimingConfig 是「什么时候回复」的配置。
// 字段与 MaiBot ChatReplyTimingConfig 对齐。
type ReplyTimingConfig struct {
	// DebounceMode 是消息防抖档位：off / fast / natural / steady。
	DebounceMode string `toml:"debounce_mode"`

	// TalkValue 是群聊发言频率，0 更安静，1 按正常频率。
	TalkValue float64 `toml:"talk_value"`
	// PrivateTalkValue 是私聊发言频率。
	//
	// **参考实现 1.4.8 已删除这个字段**（official_configs.py 里
	// `private_talk_value` 全文零命中），改用 PrivateReplyPaused +
	// PrivateReplyPauseRules 表达「私聊要不要回」。
	//
	// 我们保留它是因为删掉会改变现有部署的行为（private_talk_value=0
	// 表达「私聊完全不回」，语义上等价于 paused）。两种表达并存时
	// **paused 优先**：那才是用户在新版界面里能改到的那个开关。
	PrivateTalkValue float64 `toml:"private_talk_value"`

	// PrivateReplyPaused 开启后私聊只接收消息并维护历史，不进入思考。
	//
	// 对应参考 official_configs.py:675-682 的 `private_reply_paused`：
	// 「开启后私聊只接收消息并维护历史，不进入思考；单个私聊可通过
	// 暂停规则覆盖此设置」。
	//
	// 语义与 private_talk_value=0 的区别：那个是「按概率抽签，抽不中就闭嘴」，
	// 这个是**明确的开关**——用户想「让它安静一会儿」时不该靠调概率赌。
	PrivateReplyPaused bool `toml:"private_reply_paused"`

	// PrivateReplyPauseRules 是按具体私聊覆盖全局暂停设置。
	//
	// 对应参考 official_configs.py:684-701 的 `private_reply_pause_rules`。
	PrivateReplyPauseRules []PrivateReplyPauseRule `toml:"private_reply_pause_rules"`

	// TalkRuleGroups 是动态发言频率规则组。
	//
	// 对应参考 official_configs.py:731-745 的 `talk_rule_groups`。
	// 1.4.3 的主要功能：「支持创建、复制和切换动态发言规则组，
	// 可单独关闭组内规则」。匹配算法在 internal/config/talkrules.go。
	TalkRuleGroups TalkRuleGroups `toml:"talk_rule_groups"`

	// MentionedBotReply 开启后提到机器人名字更容易回复。
	MentionedBotReply bool `toml:"mentioned_bot_reply"`
	// InevitableAtReply 开启后被 @ 时尽量回复。
	InevitableAtReply bool `toml:"inevitable_at_reply"`

	// PlannerInterruptMaxConsecutiveCount 是思考时来新消息最多重新思考多少次。
	PlannerInterruptMaxConsecutiveCount int `toml:"planner_interrupt_max_consecutive_count"`
}

// ReplyStyleConfig 是「怎么回复」的配置。
type ReplyStyleConfig struct {
	// GroupQuoteFrequency 是群聊引用频率：never / occasionally / often。
	GroupQuoteFrequency string `toml:"group_quote_frequency"`
	// PrivateQuoteFrequency 是私聊引用频率。
	PrivateQuoteFrequency string `toml:"private_quote_frequency"`

	// GroupChatPrompt 是群聊通用提示词。
	GroupChatPrompt string `toml:"group_chat_prompt"`
	// PrivateChatPrompt 是私聊通用提示词。
	PrivateChatPrompt string `toml:"private_chat_prompt"`
}

// LLMConfig 是模型配置。
type LLMConfig struct {
	// Providers 是 API 服务商列表。
	Providers []ProviderConfig `toml:"providers"`
	// Models 是模型列表。
	Models []ModelConfig `toml:"models"`
	// Tasks 是各任务使用的模型绑定。
	Tasks TasksConfig `toml:"tasks"`
}

// ProviderConfig 是一个 OpenAI 兼容服务商。
type ProviderConfig struct {
	Name    string `toml:"name"`
	BaseURL string `toml:"base_url"`
	APIKey  string `toml:"api_key"`

	// AuthType 是鉴权方式：bearer / header / query / none。
	AuthType string `toml:"auth_type"`
	// AuthHeaderName 在 auth_type=header 时使用。
	AuthHeaderName string `toml:"auth_header_name"`
	// AuthHeaderPrefix 在 auth_type=header 时使用。
	AuthHeaderPrefix string `toml:"auth_header_prefix"`
	// AuthQueryName 在 auth_type=query 时使用。
	AuthQueryName string `toml:"auth_query_name"`

	// DefaultHeaders 是所有请求默认附带的 HTTP Header。
	DefaultHeaders map[string]string `toml:"default_headers"`
	// DefaultQuery 是所有请求默认附带的查询参数。
	DefaultQuery map[string]string `toml:"default_query"`

	// Timeout 是单次请求超时秒数。
	Timeout int `toml:"timeout"`
	// MaxRetry 是最大尝试次数（含首次）。
	MaxRetry int `toml:"max_retry"`
	// RetryInterval 是重试间隔秒数。
	RetryInterval int `toml:"retry_interval"`
}

// ModelConfig 是一个模型。
type ModelConfig struct {
	Name string `toml:"name"`
	// ModelIdentifier 是服务商提供的模型标识符。
	ModelIdentifier string `toml:"model_identifier"`
	// Provider 对应 ProviderConfig.Name。
	Provider string `toml:"provider"`
	// Visual 标记是否为多模态模型。
	Visual bool `toml:"visual"`
	// ForceStream 强制流式输出。
	ForceStream bool `toml:"force_stream"`
	// Temperature 覆盖任务级温度。
	Temperature *float64 `toml:"temperature"`
	// MaxTokens 覆盖任务级最大 token。
	MaxTokens *int `toml:"max_tokens"`
	// Dimension 是 embedding 模型的向量维度。
	// 只有 embedding 任务用得到；留空表示由服务端决定。
	// 显式指定会在请求里带上 dimensions 字段 ——
	// 部分端点不认这个字段，所以默认不发。
	Dimension *int `toml:"dimension"`
	// PriceIn / PriceOut 用于花费统计，单位元 / M token。
	PriceIn  float64 `toml:"price_in"`
	PriceOut float64 `toml:"price_out"`
	// CachePriceIn 是「命中上游 prompt 缓存」那一部分输入 token 的单价。
	//
	// 对应参考实现 model_configs.py:285-293 的 cache_price_in：
	// 它**允许为 0**，语义是「缓存命中免费」，与「未配置」是两件事。
	// 所以这里用指针：nil = 没配（按 PriceIn 计），0 = 明确免费。
	//
	// 为什么必须有这个字段：没有它的时候我们只能拿 PriceIn 的一半去估，
	// 而主流服务商的缓存命中价差异很大（DeepSeek/Anthropic 约 10%、
	// OpenAI 约 50%），估低了会让人以为缓存很省钱而一直用。
	CachePriceIn *float64 `toml:"cache_price_in"`
	// SendTemperature 控制请求体里是否带 temperature。
	//
	// 对应参考实现的 send_temperature（默认 true）。有些推理模型
	// （o1 系列、部分中转端点）收到 temperature 直接 400，
	// 而它们本来也不允许调温度 —— 这条开关就是给它们用的。
	// 指针：nil = 默认发送。
	SendTemperature *bool `toml:"send_temperature"`
	// ReasoningParseMode 决定怎么从响应里取推理内容。
	//
	// 取值对齐参考实现 model_configs.py:19-25：
	//   auto       —— 有原生 reasoning_content 用原生，否则尝试 think 标签
	//   native     —— 只认原生字段
	//   think_tag  —— 只从正文里的「思考」块抽
	//   none       —— 全部丢弃（推理模型把 max_tokens 花在思考上、正文为空时，
	//                 把它关掉反而能拿到正文）
	// 留空等于 auto。
	ReasoningParseMode string `toml:"reasoning_parse_mode"`
}

// TaskModelConfig 是单个任务的模型绑定。
type TaskModelConfig struct {
	// Models 是候选模型名列表，为空时按回退规则取。
	Models []string `toml:"models"`
	// MaxTokens 是该任务最大输出 token。
	MaxTokens int `toml:"max_tokens"`
	// Temperature 是该任务温度。
	Temperature float64 `toml:"temperature"`
	// SelectionStrategy 是模型选择策略：balance / random / sequential。
	SelectionStrategy string `toml:"selection_strategy"`
	// HardTimeout 是任务硬超时秒数。
	HardTimeout float64 `toml:"hard_timeout"`
}

// TasksConfig 是各任务配置。
type TasksConfig struct {
	Planner   TaskModelConfig `toml:"planner"`
	Replyer   TaskModelConfig `toml:"replyer"`
	Utils     TaskModelConfig `toml:"utils"`
	Learner   TaskModelConfig `toml:"learner"`
	VLM       TaskModelConfig `toml:"vlm"`
	Embedding TaskModelConfig `toml:"embedding"`
	// Fast 是「便宜、要快」的任务槽，对应参考实现的 fast_model。
	//
	// 留空时回退 utils（见 ResolveModels），所以老配置不用改也能启动。
	// 挂载点：动作判断器（judge）与后续的 LLM 断句。
	Fast TaskModelConfig `toml:"fast"`
}

// QQConfig 是 QQ 官方机器人适配配置。
type QQConfig struct {
	// AppID 是 QQ 开放平台的 AppID。
	AppID string `toml:"app_id"`
	// AppSecret 是 AppSecret。
	AppSecret string `toml:"app_secret"`
	// APIBaseURL 是 OpenAPI 地址。
	APIBaseURL string `toml:"api_base_url"`
	// ReconnectDelaySec 是断线重连间隔秒数。
	ReconnectDelaySec float64 `toml:"reconnect_delay_sec"`
	// Intents 是订阅的网关事件位图。
	Intents int `toml:"intents"`
	// UnifiedAccountID 是统一账号 ID，非空时聊天流按此归属。
	UnifiedAccountID string `toml:"unified_account_id"`

	// Admin 是群管理工具的开关与白名单。
	Admin GroupAdminConfig `toml:"admin"`
}

// GroupAdminConfig 是群管理工具（禁言/踢人/撤回）的配置。
//
// 为什么需要开关：参考实现 settings.py:101-146 有 MuteSettings / RecallSettings /
// KickSettings 三组，默认 mute=True / recall=True / **kick=False**。
// 踢人默认关闭是有理由的 —— settings.py:136 明写「需要 QQ 官方移除群成员接口权限」，
// 没申请这个权限的机器人调它必然失败。
//
// 不开开关的后果不是「工具不可用」，而是「模型看得见、调了、然后报权限错」，
// 白烧一轮思考。默认值与参考实现逐字一致。
type GroupAdminConfig struct {
	// Mute 允许模型禁言群成员。对应 settings.py MuteSettings.enable。
	Mute bool `toml:"mute"`
	// Recall 允许模型撤回消息。对应 RecallSettings.enable。
	Recall bool `toml:"recall"`
	// Kick 允许模型踢人。对应 KickSettings.enable，参考实现默认 false。
	Kick bool `toml:"kick"`

	// AllowedGroups 是允许执行群管理的群（group OpenID），空表示不限制。
	AllowedGroups []string `toml:"allowed_groups"`
	// ProtectedUsers 是不允许被禁言/踢人的用户（user OpenID），空表示不限制。
	ProtectedUsers []string `toml:"protected_users"`

	// MinMuteSeconds / MaxMuteSeconds 是禁言时长上下限（秒）。
	// 参考实现 _set_member_mute 的钳制是 [60, 2592000]（1 分钟 ~ 30 天）。
	MinMuteSeconds int `toml:"min_mute_seconds"`
	MaxMuteSeconds int `toml:"max_mute_seconds"`
}

// MessageConfig 是消息接收过滤配置。
type MessageConfig struct {
	// BanWords 是包含即过滤的词。
	BanWords []string `toml:"ban_words"`
	// BanRegexes 是用正则过滤的模式。
	BanRegexes []string `toml:"ban_regexes"`
	// GroupWhitelist 是允许响应的群，空表示不限制。
	GroupWhitelist []string `toml:"group_whitelist"`
}

// VisualConfig 是图片（多模态）配置。
//
// 对应参考实现 official_configs.py:335-420 的 VisualConfig。
// 两个字段解决两件不同的事：
//   - MaxImageNum 控制「一次请求里最多带几张图」——太多会变慢变贵；
//   - ImageQuality 控制「每张图多大」——决定最长边，太多像素同样变慢变贵。
//
// **只做全局一份，不做模型级覆盖**：参考的 max_image_num 是全局的，
// 而 image_quality 也是全局两档（official_configs.py:342-358）。
// 早先审计报告建议做「模型级图片数量/尺寸上下限」，但逐行读参考后
// 确认它是全局配置，模型级只有 `visual` 布尔开关 —— 多做一层
// 会让「为什么这个模型的图被缩了」变成要翻两份配置才能回答。
type VisualConfig struct {
	// MaxImageNum 是一次多模态请求最多带多少张图。0 表示不限制。
	//
	// 默认 64，对齐参考 official_configs.py:360 的 `max_image_num`。
	MaxImageNum int `toml:"max_image_num"`
	// ImageQuality 是画质档：normal（最长边 512）/ high（1024）。
	//
	// 对齐参考 official_configs.py:342-358。等比例缩小、小图不放大。
	// 留空或非法值按 normal 处理。
	ImageQuality string `toml:"image_quality"`
}

// 画质档取值。
const (
	ImageQualityNormal = "normal"
	ImageQualityHigh   = "high"
)

// ImageMaxSide 返回画质档对应的最长边像素。
//
// 512 / 1024 逐字对齐参考 official_configs.py:347-355 的描述
// （「普通：最长边 512 像素」「超清：最长边 1024 像素」）。
// 未知取值按 normal 处理，而不是报错：一个拼错的画质档
// 不该让整轮思考失败。
func (c *VisualConfig) ImageMaxSide() int {
	switch strings.ToLower(strings.TrimSpace(c.ImageQuality)) {
	case ImageQualityHigh:
		return 1024
	default:
		return 512
	}
}

// ResponseConfig 是回复后处理配置。
type ResponseConfig struct {
	// EnableSplit 允许把过长回复拆成多条。
	EnableSplit bool `toml:"enable_split"`
	// MaxLength 是单条最大长度。
	MaxLength int `toml:"max_length"`
	// MaxSentenceNum 是一条回复最多包含多少句（**总段数阈值**）。
	//
	// 语义与参考实现一致：`chat/utils/utils.py:488-493` 里它是
	// 「分割后段数超过它就放弃本次分割」的总量阈值，而不是「单条最多几句」。
	// 超过时的处置由 OverflowReturnAll 决定：
	//   - true  → 用原始完整回复（宁可发一条长的）
	//   - false → 用随机兜底回复（参考 `_get_random_default_reply`）
	MaxSentenceNum int `toml:"max_sentence_num"`
	// MaxSplitNum 是一次回复最多拆成几条。
	MaxSplitNum int `toml:"max_split_num"`
	// ProtectKaomoji 尽量避免把颜文字从中间拆开。
	// 对应参考实现 response_splitter.enable_kaomoji_protection（默认 false）。
	ProtectKaomoji bool `toml:"protect_kaomoji"`
	// OverflowReturnAll 是句子太多时不强行截断、直接保留完整回复。
	// 对应参考实现 response_splitter.enable_overflow_return_all（默认 false）。
	OverflowReturnAll bool `toml:"overflow_return_all"`

	// TypingSpeed 是模拟打字速度，0 最快，1 默认，2 更慢。
	TypingSpeed float64 `toml:"typing_speed"`

	// RemoveBracketContent 是「清理括号内容」。
	//
	// 对应参考实现 `response_post_process.remove_bracket_content`
	// （`official_configs.py:4490-4501`，**默认 true**）：
	// 规则后处理时把 `(...)` / `[...]` / `（...）` 里含中文的部分连同括号一起删掉，
	// 也就是去掉模型的「动作描写」。已保护的颜文字不受影响。
	//
	// 1.4.5 的 changelog「支持单独设置后处理的括号剔除」就是把它从硬编码
	// 提成可配置项。
	//
	// **注意字段名的正负**：本字段为 true 表示「删括号内容」（与参考同名同义）。
	// 下游 `chat.SplitConfig.KeepBracketContent` 是它的取反 ——
	// 之所以用反向命名，是因为 Go 的零值 false 必须对应「保留」，
	// 否则解构体字面量漏填一项就静默变成「剥掉括号」。
	RemoveBracketContent bool `toml:"remove_bracket_content"`
}

// LogConfig 是日志配置。
type LogConfig struct {
	Level      string `toml:"level"`
	FileLevel  string `toml:"file_level"`
	Dir        string `toml:"dir"`
	MaxSizeMB  int    `toml:"max_size_mb"`
	MaxBackups int    `toml:"max_backups"`
	Console    bool   `toml:"console"`
	Color      bool   `toml:"color"`
}

// WebConfig 是 WebUI 配置。
type WebConfig struct {
	Enabled bool   `toml:"enabled"`
	Host    string `toml:"host"`
	Port    int    `toml:"port"`
	// Password 是登录密码，明文存配置即可。
	Password string `toml:"password"`
	// SessionSecret 是签名 Cookie 用的密钥，留空则自动生成。
	SessionSecret string `toml:"session_secret"`
}

// DatabaseConfig 是数据库配置。
type DatabaseConfig struct {
	Path string `toml:"path"`
	// RetentionDays 是历史数据的保留天数，<=0 表示永久保留。
	//
	// 管的是两类只增不减的表：
	//   - reasoning_records（每轮 Planner 请求与响应，单条可达 64KB）
	//   - messages（聊天记录本体）
	// 这两张表不清理的话，一个活跃群跑几个月就能攒到几个 GB，
	// 而检索与恢复上下文都会因此变慢。
	RetentionDays int `toml:"retention_days"`
}

// Default 返回带默认值的配置。
// 默认值与 MaiBot 的官方配置保持一致。
func Default() *Config {
	return &Config{
		Bot: BotConfig{
			Platform: "qq",
			Nickname: "木木",
		},
		Personality: PersonalityConfig{
			Personality:   "是女大学生，现在正在上网和群友聊天。一般不包容且善良，但有时候有点一反常态，表现出锐利攻击性。善于用人类的角度思考问题，聊天比较日常。",
			BehaviorStyle: "是大二女大学生，现在正在上网和群友聊天。善于用人类的角度思考问题，聊天偏日常。不会没话题硬找话题，具有足够的自主性，会自行搜集信息理解内容。",
			ReplyStyle:    "你的风格平淡简短，可以参考贴吧的回复风格。不滥用比喻或者生硬句子。视情况省略主语或者进行倒装，风格较为随意。",
			MultipleReplyStyle: []string{
				"你的风格平淡但不失讽刺，很简短,很白话。可以参考贴吧，微博的回复风格。",
				"用1-2个字进行回复",
				"用1-2个符号进行回复",
				"带点翻译腔，但不要太长",
			},
			MultipleProbability: 0,
		},
		Chat: ChatConfig{
			MaxContextSize:        40,
			MaxPrivateContextSize: 60,
			// token 模式默认关闭：它是「按模型实际用量裁切」，
			// 需要模型返回 usage.prompt_tokens 才有意义。
			// 默认值对齐参考实现 official_configs.py:889-934 的默认 false。
			UseTokenLimit:           false,
			MaxContextTokens:        30000,
			PrivateUseTokenLimit:    false,
			PrivateMaxContextTokens: 30000,
			EnableReplyAt:           true,
			Timing: ReplyTimingConfig{
				DebounceMode:     "natural",
				TalkValue:        1,
				PrivateTalkValue: 1,
				// 默认值与参考实现 official_configs.py:703-715 对齐：
				// mentioned_bot_reply 默认 True（被叫名字就更容易回），
				// inevitable_at_reply 默认 True（被 @ 尽量回）。
				MentionedBotReply:                   true,
				InevitableAtReply:                   true,
				PlannerInterruptMaxConsecutiveCount: 0,
			},
			Style: ReplyStyleConfig{
				GroupQuoteFrequency:   "occasionally",
				PrivateQuoteFrequency: "occasionally",
				GroupChatPrompt: "下面是聊天中的的内容，聊天中包含文字，图片和表情包等消息。\n" +
					"回复尽量简短一些。最好一次对一个话题进行回复，但必须考虑不同群友发言之间的交互，免得啰嗦或者回复内容太乱。\n" +
					"根据聊天内容自由发挥，但是要日常不浮夸，不要刻意找话题。\n" +
					"不用刻意回复其他人发送的表情包。你可以适当发送表情包表达情绪。如果有人不喜欢你或者不理你，就不要强行回复，回复前读空气。不要每个人的消息都回复，适当回复其他话题。可以适当回过头回复之前用户的消息。\n",
				PrivateChatPrompt: "你正在聊天，下面是正在聊的内容，其中包含聊天记录和聊天中的图片。\n" +
					"回复尽量简短一些。请注意把握聊天内容。\n" +
					"请考虑对方的发言频率，想法，思考自己何时回复以及回复内容。\n",
			},
		},
		LLM: LLMConfig{
			Tasks: TasksConfig{
				Planner:   TaskModelConfig{MaxTokens: 4096, Temperature: 0.7, SelectionStrategy: "balance", HardTimeout: 240},
				Replyer:   TaskModelConfig{MaxTokens: 4096, Temperature: 0.7, SelectionStrategy: "balance", HardTimeout: 240},
				Utils:     TaskModelConfig{MaxTokens: 4096, Temperature: 0.7, SelectionStrategy: "balance", HardTimeout: 240},
				Learner:   TaskModelConfig{MaxTokens: 4096, Temperature: 0.7, SelectionStrategy: "balance", HardTimeout: 240},
				VLM:       TaskModelConfig{MaxTokens: 4096, Temperature: 0.7, SelectionStrategy: "balance", HardTimeout: 240},
				Embedding: TaskModelConfig{MaxTokens: 4096, Temperature: 0.7, SelectionStrategy: "balance", HardTimeout: 240},
				Fast:      TaskModelConfig{MaxTokens: 2048, Temperature: 0.0, SelectionStrategy: "balance", HardTimeout: 60},
			},
		},
		QQ: QQConfig{
			APIBaseURL:        "https://api.bot.qq.com",
			ReconnectDelaySec: 5,
			// 1 << 25 = 群与私聊消息事件。
			Intents: 1 << 25,
			// 默认值与参考实现 settings.py:101-146 逐字一致：
			// 禁言与撤回默认开，踢人默认关（需要额外申请接口权限）。
			Admin: GroupAdminConfig{
				Mute:           true,
				Recall:         true,
				Kick:           false,
				MinMuteSeconds: 60,
				MaxMuteSeconds: 2592000, // 30 天
			},
		},
		Visual: VisualConfig{
			// 64 张，对齐参考 official_configs.py:360。
			MaxImageNum: 64,
			// normal = 最长边 512（参考 official_configs.py:342-358）。
			ImageQuality: ImageQualityNormal,
		},
		Response: ResponseConfig{
			EnableSplit:    true,
			MaxLength:      512,
			MaxSentenceNum: 8,
			MaxSplitNum:    3,
			TypingSpeed:    1,
			// 参考默认 true（official_configs.py:4490）。
			RemoveBracketContent: true,
		},
		Log: LogConfig{
			Level:      "INFO",
			FileLevel:  "DEBUG",
			Dir:        "logs",
			MaxSizeMB:  16,
			MaxBackups: 5,
			Console:    true,
			Color:      true,
		},
		Web: WebConfig{
			Enabled:  true,
			Host:     "127.0.0.1",
			Port:     7800,
			Password: "password",
		},
		Database: DatabaseConfig{
			Path: "data/oh-my-qqbot.db",
			// 默认 90 天：够回看一个季度，也不至于把盘塞满。
			RetentionDays: 90,
		},
		Memory: MemoryConfig{
			Enabled:                       true,
			SummaryEnabled:                true,
			ProfileEnabled:                true,
			SummaryMinMessages:            8,
			SummaryMaxInputChars:          16000,
			QueryDefaultLimit:             5,
			QueryMaxLimit:                 20,
			ProfileMaxChars:               900,
			ProfileMaxPersons:             4,
			ProfileUpdateIntervalMessages: 20,
			VectorCandidateLimit:          1000,
			VectorMinScore:                0.35,
		},
		Emoji: EmojiConfig{
			Enabled:         true,
			CollectEnabled:  true,
			MaxSizeKB:       1024,
			MaxCount:        500,
			Dir:             "data/emoji",
			SendProbability: 0,
		},
		Learning: LearningConfig{
			// 默认关闭：学习要花模型调用，且效果需要人工观察后再打开。
			ExpressionEnabled: false,
			JargonEnabled:     false,
			IntervalMinutes:   30,
			MinMessages:       30,
			ExpressionMaxUsed: 5,
		},
	}
}

// Load 从路径读取配置，缺省字段用默认值填充。
func Load(path string) (*Config, error) {
	cfg := Default()

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置 %s 失败: %w", path, err)
	}
	if err := toml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("解析配置 %s 失败: %w", path, err)
	}
	cfg.applyEnv()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// LoadOrCreate 在配置不存在时写入一份默认配置。
func LoadOrCreate(path string) (*Config, bool, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		cfg := Default()
		if err := Save(cfg, path); err != nil {
			return nil, false, err
		}
		return cfg, true, nil
	}
	cfg, err := Load(path)
	return cfg, false, err
}

// Save 把配置写回 TOML。
//
// 统一走原子写（saveAtomic）。文件已有注释头则保留，
// 没有则补默认说明头 —— 曾经这里是裸 os.WriteFile，
// 与 Store.Update 是两条写盘路径，前者写到一半被杀会留下
// 语法不完整的 TOML。
func Save(cfg *Config, path string) error {
	return saveAtomic(cfg, path, []byte("# Oh-My-QQBot 配置文件\n# 修改后重启生效\n\n"))
}

// applyEnv 允许用环境变量覆盖敏感项。
func (c *Config) applyEnv() {
	if v := os.Getenv("OMQ_QQ_APP_ID"); v != "" {
		c.QQ.AppID = v
	}
	if v := os.Getenv("OMQ_QQ_APP_SECRET"); v != "" {
		c.QQ.AppSecret = v
	}
	if v := os.Getenv("OMQ_WEB_PASSWORD"); v != "" {
		c.Web.Password = v
	}
}

// Validate 校验配置的合法性。
//
// 注意：必须先把「写文件后重新加载」这条链路打通。
// Save 写出的默认配置里 QQ 凭据是空的，如果 Validate 在这里硬性拒绝，
// LoadOrCreate 首次启动能成（因为它不 Validate 自己刚写的那份），
// 第二次启动却会直接报「qq.app_id 不能为空」而启不了。
// 所以凭据缺失只当警告，不阻断启动 —— 没有凭据时机器人连不上 QQ，
// 但它能跑起来并告诉用户问题在哪，比直接崩掉好用。
func (c *Config) Validate() error {
	if c.Bot.Nickname == "" {
		return fmt.Errorf("bot.nickname 不能为空")
	}
	if c.QQ.APIBaseURL == "" {
		c.QQ.APIBaseURL = "https://api.bot.qq.com"
	}
	if len(c.LLM.Providers) > 0 {
		for i, p := range c.LLM.Providers {
			if p.Name == "" {
				return fmt.Errorf("llm.providers[%d].name 不能为空", i)
			}
			if p.BaseURL == "" {
				return fmt.Errorf("llm.providers[%d].base_url 不能为空", i)
			}
		}
	}

	// 模型名与标识符必须是唯一的非空值。
	//
	// 为什么在这里挡：模型名是「任务绑定」的唯一键，重名会让
	// ResolveModels 取到另一个模型（可能完全不支持工具调用），
	// 而现象只是「机器人行为突然变差」；空 identifier 则会发出
	// 一个 `"model": ""` 的请求，服务端 400，整轮思考失败。
	// 两者都不如启动时报错来得清楚。
	if err := c.validateModels(); err != nil {
		return err
	}

	// 模型配置不在这里强制校验。
	//
	// 原因：没有模型时程序仍应能启动并连上 QQ，用于验证凭据与网关是否可用；
	// 真正的「没有可用模型」错误在 llm.Generate 里返回，那时才是有意义的失败点。
	// 启动时若检测到模型缺失会打印警告，提示补齐配置。
	if c.Web.Enabled && c.Web.Password == "" {
		return fmt.Errorf("web.password 不能为空")
	}
	if c.QQ.ReconnectDelaySec <= 0 {
		c.QQ.ReconnectDelaySec = 5
	}
	if c.QQ.Intents == 0 {
		c.QQ.Intents = 1 << 25
	}
	if c.Response.MaxSplitNum < 1 {
		c.Response.MaxSplitNum = 3
	}
	// 画质档：未知取值归一成 normal（而不是报错）。
	//
	// 一个拼错的画质档不该让整轮思考失败；但也不能静默当成 high ——
	// 那会让「我明明填了 normal 为什么还是慢」无从解释。
	switch strings.ToLower(strings.TrimSpace(c.Visual.ImageQuality)) {
	case ImageQualityHigh:
		c.Visual.ImageQuality = ImageQualityHigh
	case "", ImageQualityNormal:
		c.Visual.ImageQuality = ImageQualityNormal
	default:
		c.Visual.ImageQuality = ImageQualityNormal
	}
	// 负数归一成 0（不限制）。0 是合法值，表示「不限制张数」，
	// 不能用 0 值判断「未设置」（AGENTS 第 15 条同款）。
	if c.Visual.MaxImageNum < 0 {
		c.Visual.MaxImageNum = 0
	}
	if c.Response.TypingSpeed < 0 {
		c.Response.TypingSpeed = 0
	}
	// 打字速度上限 2：对应参考实现 `official_configs.py:4517-4521`
	// 的 `typing_speed: float = Field(default=1.0, ge=0, le=2)`。
	// 超过 2 会让「100 个汉字的回复」等 60 秒以上，看起来像卡死。
	if c.Response.TypingSpeed > 2 {
		c.Response.TypingSpeed = 2
	}

	// 关键词规则的正则在启动时编译一次，配错了当场报错而不是等到命中才炸。
	for i, rule := range c.Keyword.Rules {
		if len(rule.Keywords) == 0 && len(rule.Regex) == 0 {
			return fmt.Errorf("keyword.rules[%d] 至少需要 keywords 或 regex 之一", i)
		}
		if strings.TrimSpace(rule.Reaction) == "" {
			return fmt.Errorf("keyword.rules[%d].reaction 不能为空", i)
		}
		for _, pattern := range rule.Regex {
			if _, err := regexp.Compile(pattern); err != nil {
				// 中文命名组是 MaiBot（Python）能写、我们（Go）写不了的一处。
				// Go 的 regexp 只接受 ASCII 组名，而参考文档里的示例是
				// (?P<称呼>...) 这种中文组名 —— 用户照着抄过来必然编译失败。
				// 单独给一句能照着改的提示，否则他只看到「invalid named capture」
				// 这种完全指不到出路的错误。
				if strings.Contains(err.Error(), "invalid named capture") {
					return fmt.Errorf(
						"keyword.rules[%d] 的正则 %q 含非 ASCII 命名捕获组（如 (?P<中文>)）："+
							"Go 的正则只接受英文组名。改用未命名组 (...)，"+
							"reaction 里照常写 [中文占位] 即可，会按捕获组顺序对应",
						i, pattern)
				}
				return fmt.Errorf("keyword.rules[%d] 的正则 %q 无效: %w", i, pattern, err)
			}
		}
	}

	if c.Memory.Enabled {
		if c.Memory.QueryDefaultLimit < 1 {
			c.Memory.QueryDefaultLimit = 5
		}
		if c.Memory.QueryMaxLimit < c.Memory.QueryDefaultLimit {
			c.Memory.QueryMaxLimit = c.Memory.QueryDefaultLimit
		}
		if c.Memory.SummaryMaxInputChars < 1000 {
			c.Memory.SummaryMaxInputChars = 16000
		}
		if c.Memory.ProfileMaxChars < 100 {
			c.Memory.ProfileMaxChars = 900
		}
		if c.Memory.VectorCandidateLimit < 10 {
			c.Memory.VectorCandidateLimit = 1000
		}
		if c.Memory.VectorMinScore <= 0 || c.Memory.VectorMinScore >= 1 {
			c.Memory.VectorMinScore = 0.35
		}
	}

	if c.Emoji.Enabled {
		if c.Emoji.MaxSizeKB < 16 {
			c.Emoji.MaxSizeKB = 1024
		}
		if c.Emoji.MaxCount < 1 {
			c.Emoji.MaxCount = 500
		}
		if c.Emoji.Dir == "" {
			c.Emoji.Dir = "data/emoji"
		}
	}

	if c.Learning.IntervalMinutes < 1 {
		c.Learning.IntervalMinutes = 30
	}
	if c.Learning.MinMessages < 1 {
		c.Learning.MinMessages = 30
	}
	if c.Learning.ExpressionMaxUsed < 1 {
		c.Learning.ExpressionMaxUsed = 5
	}

	// 上下文窗口下限。
	//
	// 参考实现给的是 50 / 75（`official_configs.py:855-887`）。我们不强制同值
	// （默认 40 / 60 是刻意的省 token 选择），但要让一个明显不合理的值
	// 回到可用区间：0 或负数会让 trimHistory 每次都把历史删光，
	// 表现是「机器人完全记不住上一句话」，而且没有任何报错。
	//
	// 下限取 1 而不是 5：`MIN_RETAINED_CHAT_MESSAGES = 5` 是**裁切保护**
	// （不许裁到少于 5 条），不是配置下限。用户真想把窗口设成 2 条
	// 是合法意图（省 token 的极端配置），不该被我们改成 40。
	if c.Chat.MaxContextSize < 1 {
		c.Chat.MaxContextSize = 40
	}
	if c.Chat.MaxPrivateContextSize < 1 {
		c.Chat.MaxPrivateContextSize = 60
	}

	return nil
}

// validateModels 校验模型名与标识符。
//
// 拆成独立函数是为了让 Validate 保持可读：这一段有 4 条独立约束。
// 注意它**不**校验「任务绑定的模型真的存在」—— 那件事由
// `ResolveModels` 在调用时返回空列表、由 llm 层报「没有可用模型」，
// 因为用户可能先填任务再补模型定义，中途保存不该被拦住。
func (c *Config) validateModels() error {
	seen := make(map[string]int, len(c.LLM.Models))
	for i, m := range c.LLM.Models {
		name := strings.TrimSpace(m.Name)
		if name == "" {
			return fmt.Errorf("llm.models[%d].name 不能为空", i)
		}
		if prev, ok := seen[name]; ok {
			return fmt.Errorf("llm.models[%d].name %q 与 llm.models[%d] 重名：模型名是任务绑定的唯一键",
				i, name, prev)
		}
		seen[name] = i
		if strings.TrimSpace(m.ModelIdentifier) == "" {
			return fmt.Errorf("llm.models[%d]（%s）的 model_identifier 不能为空", i, name)
		}
	}
	return nil
}

// MissingCredentials 返回缺失的 QQ 凭据名，用于启动时打印警告。
//
// 单独提供而不是在 Validate 里报错：凭据缺失不影响程序启动与 WebUI 使用，
// 只是连不上 QQ。让调用方自己决定要多大声音。
func (c *Config) MissingCredentials() []string {
	var missing []string
	if c.QQ.AppID == "" {
		missing = append(missing, "qq.app_id")
	}
	if c.QQ.AppSecret == "" {
		missing = append(missing, "qq.app_secret")
	}
	return missing
}

// SessionContextSize 返回指定聊天类型的上下文条数。
func (c *Config) SessionContextSize(isGroup bool) int {
	if isGroup {
		return c.Chat.MaxContextSize
	}
	return c.Chat.MaxPrivateContextSize
}

// MaxContextTokens 返回指定聊天类型的 token 上限。
//
// 返回 0 表示不按 token 裁切（该聊天类型没开 use_token_limit）。
// 对齐参考实现 runtime.py:224-228 的 `_max_context_tokens`：
// 开关关着就是 None，上层据此走条数逻辑。
func (c *Config) MaxContextTokens(isGroup bool) int {
	if isGroup && c.Chat.UseTokenLimit {
		return c.Chat.MaxContextTokens
	}
	if !isGroup && c.Chat.PrivateUseTokenLimit {
		return c.Chat.PrivateMaxContextTokens
	}
	return 0
}

// TalkValue 返回指定聊天类型的发言频率。
// TalkValue 返回不带会话上下文的查看频率（概览页、探针工具用）。
//
// **聊天链路不该用这个** —— 它拿不到 platform/targetID，
// 匹配不了动态发言规则组。见 TalkValueFor。
//
// 私聊仍返回 private_talk_value（旧语义），不是 TalkValueFor 的
// 「暂停 ? 0 : 1」：这个函数被测试与概览页用来展示「配置里填了多少」，
// 它不该掺入运行时判定。
func (c *Config) TalkValue(isGroup bool) float64 {
	if isGroup {
		return c.Chat.Timing.TalkValue
	}
	return c.Chat.Timing.PrivateTalkValue
}

// TalkValueFor 按动态发言规则组计算某个会话的查看频率。
//
// 对应参考 `ChatConfigUtils.get_talk_value`（common/utils/utils_config.py:466-500）：
//
//	私聊：paused ? 0 : 1（私聊不看概率；参考的私聊路径就是这两行）
//	群聊：命中规则用规则值，否则用全局 chat.timing.talk_value
//
// 与 TalkValue 的分工：那个是无会话上下文的简化版（探针工具、概览页用），
// 这个才是聊天链路该调的 —— 它有 platform 与 targetID，能匹配规则。
//
// 时间取 time.Now() 的本地时区：规则里的「23:00-02:00」指的是
// 用户所在时区的晚上，不是 UTC。用 UTC 会让「晚上少说话」在
// 半夜生效 —— 而那种错不会报错，只表现为「规则好像没起作用」。
func (c *Config) TalkValueFor(platform, targetID string, isGroup bool, now time.Time) float64 {
	if !isGroup {
		// 私聊路径对齐参考：暂停 → 0，否则恒为 1。
		//
		// 这里**不查规则组**：参考的私聊分支在 talk_rule 匹配之前就 return 了
		// （`if is_group_chat is False: return 0.0 if paused else 1.0`）。
		// 私聊的意思就是「对方在跟我说话」，不存在「看不看」的概率问题。
		if c.ShouldPausePrivate(platform, targetID) {
			return 0
		}
		return 1
	}

	if v, ok := c.Chat.Timing.TalkRuleGroups.MatchTalkValue(platform, targetID, true, now); ok {
		return v
	}
	return c.Chat.Timing.TalkValue
}

// TimeoutDuration 返回服务商的请求超时。
//
// 返回 0 表示不设超时。以前 <=0 时兜底成 120 秒，
// 于是「不写 timeout」和「写 120」变成同一件事，
// 用户没法表达「这个服务商就是很慢，别掐我」。
// 真正的兜底放在调用方（llm 层取任务硬超时与服务商超时里较小的一个），
// 两边都表达 0 时才真的不限时。
func (p *ProviderConfig) TimeoutDuration() time.Duration {
	if p.Timeout <= 0 {
		return 0
	}
	return time.Duration(p.Timeout) * time.Second
}

// Retry 返回最大尝试次数。
func (p *ProviderConfig) Retry() int {
	if p.MaxRetry <= 0 {
		return 1
	}
	return p.MaxRetry
}

// RetryIntervalDuration 返回重试间隔。
func (p *ProviderConfig) RetryIntervalDuration() time.Duration {
	if p.RetryInterval <= 0 {
		return 4 * time.Second
	}
	return time.Duration(p.RetryInterval) * time.Second
}

// BuildAuthHeaderValue 构造鉴权请求头的值。
//
// 语义逐字对齐参考实现 refs/MaiBot/src/llm_models/openai_compat.py:63-76
// 的 _build_auth_header_value：prefix 去掉首尾空白后为空 → 只返回 key
// （留空表示直接发送原始密钥）；否则「prefix + 单个空格 + key」。
//
// 必须两层共用这一个函数：以前 llm 层无条件补一个空格、
// embedding 层不补空格，同一个 provider 配置 auth_header_prefix = "Bearer "
// （带尾空格）时，两条链路发出的头必有一条 401。
func BuildAuthHeaderValue(prefix, key string) string {
	normalized := strings.TrimSpace(prefix)
	if normalized == "" {
		return key
	}
	return normalized + " " + key
}

// ModelIsVisual 判断某个任务**所有候选模型**是否都支持图片输入。
//
// 用途：决定要不要在请求里挂 image_url。给纯文本模型发图片会被服务端 400，
// 所以这里宁可保守 —— 没配置、查不到、或者只要有一个候选不支持，都当作不支持。
//
// 为什么要求「全部候选」而不是「首选候选」：
// 多模型配置下每次请求会按策略（balance/random/sequential）挑一个真正发送，
// 只检查 names[0] 的话，轮到纯文本模型时就会把 image_url 发出去，
// 服务端直接 400，整轮思考失败 —— 表现是「机器人有时候收到图就不回话」，
// 而且随机复现，极难排查。宁可整体不挂图（退化成语义理解），
// 也不要随机整轮失败。
//
// 参考实现按单个模型的 `visual` 与 `image_quality` 逐模型判定
// （`chat_loop_service.py:1078`、`official_configs.py:335-420` 的 `VisualConfig`），
// 我们的形状等价：任一路径可能被选中，就必须都能吃图。
func (c *Config) ModelIsVisual(task TaskName) bool {
	names := c.ResolveModels(task)
	if len(names) == 0 {
		return false
	}
	for _, name := range names {
		m, err := c.Model(name)
		if err != nil || !m.Visual {
			return false
		}
	}
	return true
}