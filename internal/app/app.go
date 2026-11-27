// Package app 负责组装所有组件并管理生命周期。
package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/adapter"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/adapter/qqdriver"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/chat"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/embedding"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/emoji"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/learning"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/llm"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/memory"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/plugin"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/plugin/builtin"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/plugin/capability"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/prompt"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/qq"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/router"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/store"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/tool"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/web"
)

// App 是整个程序。
type App struct {
	cfg *config.Store

	db      *store.DB
	llm     *llm.Client
	prompts *prompt.Manager

	// drivers 是适配器注册表。
	//
	// 多适配器支持落在这里：目前只注册 QQ 官方适配器一个驱动，
	// 加平台时只需在 init 里多注册一行，Run/shutdown 都不用改。
	drivers *adapter.Registry
	// qqDriver 是 QQ 官方适配器的驱动包装。
	//
	// 保留具体类型而不是只留接口，是因为 app 层还需要它的
	// Adapter()（拿 Sender）与 AccountID()（机器人身份过滤）——
	// 这两项是 QQ 平台特有的，硬塞进 adapter.Driver 会让契约失真。
	qqDriver *qqdriver.Driver

	// plugins 是插件注册表。
	plugins *plugin.Registry
	// capabilities 是能力表，记录本构建实际接线了哪些能力。
	capabilities *capability.Registry

	hub       *router.Hub
	web       *web.Server
	usage     *usageRecorder
	emoji     *emoji.Manager
	learner   *learning.Learner
	embedding *embedding.Client

	ctx    context.Context
	cancel context.CancelFunc
	log    *logx.Logger

	// wg 跟踪退出时需要等待的后台协程（保留期清理等）。
	wg sync.WaitGroup
}

// New 创建应用。
func New(cfg *config.Store) (*App, error) {
	ctx, cancel := context.WithCancel(context.Background())

	a := &App{
		cfg:    cfg,
		ctx:    ctx,
		cancel: cancel,
		log:    logx.Get("app"),
	}
	return a, nil
}

// Run 启动并阻塞直到收到退出信号。
func (a *App) Run() error {
	defer a.cancel()

	if err := a.init(); err != nil {
		a.shutdown()
		return err
	}

	// 启动 WebUI。
	if a.cfg.Get().Web.Enabled {
		if err := a.web.Start(); err != nil {
			a.log.Error("WebUI 启动失败", "err", err)
			// WebUI 失败不阻塞主程序运行。
		}
	}

	// 启动全部适配器驱动。
	//
	// 用注册表的 StartAll 而不是直接调 qq 驱动：加平台时这里不用改。
	// 每个驱动在自己的 goroutine 里跑，任一个异常退出都上报到这个 channel。
	driverExits := a.drivers.StartAll(a.ctx)

	// 等待退出信号或驱动异常。
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case <-sigCh:
		a.log.Info("收到退出信号，开始关闭")
	case exit := <-driverExits:
		if exit.Err != nil && !errors.Is(exit.Err, context.Canceled) {
			a.log.Error("适配器异常退出", "driver", exit.DriverID, "err", exit.Err)
			a.cancel()
			a.shutdown()
			return exit.Err
		}
		// 驱动正常退出（ctx 取消）也走关闭流程。
	case <-a.ctx.Done():
	}

	a.cancel()
	a.shutdown()
	return nil
}

// init 初始化所有组件。
//
// 顺序很重要：日志 → 配置 → 数据库 → 提示词 → LLM → 工具 → 适配器 → 路由。
func (a *App) init() error {
	// 日志已在外层初始化，这里只确认可用。
	logx.Info("启动中", "nickname", a.cfg.Get().Bot.Nickname)

	// 数据库。
	db, err := store.Open(a.ctx, a.cfg.Get().Database.Path)
	if err != nil {
		return fmt.Errorf("初始化数据库失败: %w", err)
	}
	a.db = db
	a.log.Info("数据库已就绪", "path", a.cfg.Get().Database.Path)

	// 提示词。
	prompts, err := prompt.New("prompts", "zh-CN")
	if err != nil {
		return fmt.Errorf("加载提示词失败: %w", err)
	}
	a.prompts = prompts
	a.log.Info("提示词已加载", "count", len(prompts.Names()))

	// 把同一个 Manager 交给各业务包。
	//
	// 摘要、画像、表达学习、黑话推断、表情包打标签这几处的提示词
	// 以前硬编码在各自包里，用户能改的只有 planner / replyer 两份。
	// 现在全部走同一个 Manager，WebUI 上改一份就真的生效 ——
	// 这里漏接一个包，对应功能就会静默地继续用内嵌默认文案。
	memory.SetPromptManager(prompts)
	learning.SetPromptManager(prompts)
	emoji.SetPromptManager(prompts)

	// LLM。
	a.llm = llm.New(a.cfg)

	// 模型可以后补：先启动验证 QQ 连通性，收到消息时才会真的需要模型。
	// 但这里要明确告诉用户「现在还不能回复」，避免以为已经配好了。
	if models := a.cfg.Get().ResolveModels(config.TaskPlanner); len(models) == 0 {
		a.log.Warn("尚未配置 planner 模型，机器人可以连上 QQ 但无法回复",
			"提示", "在 config.toml 的 [llm] 里填 providers/models，并在 [llm.tasks.planner] 的 models 里引用")
	}

	// 凭据缺失不阻断启动，但必须大声告知 —— 否则现象是「程序在跑但完全不回消息」，
	// 极难排查。这一点是踩过的：Validate 里硬性拒绝会让 LoadOrCreate
	// 写出的默认配置第二次启动就崩，而静默放过又让人找不到原因。
	if missing := a.cfg.Get().MissingCredentials(); len(missing) > 0 {
		a.log.Warn("QQ 凭据不完整，机器人将无法连接 QQ",
			"missing", missing,
			"提示", "在 config.toml 的 [qq] 里填 app_id 与 app_secret，或用 OMQ_QQ_APP_ID / OMQ_QQ_APP_SECRET 环境变量",
		)
	}

	// 用量统计。
	a.usage = newUsageRecorder(a.db, a.cfg)
	a.llm.OnComplete(a.usage.handle)

	// 向量检索客户端。
	//
	// 未配置 [llm.tasks.embedding] 时为「禁用」状态，
	// 记忆检索会自动降级为关键词检索 —— 不会因为没配向量而整个功能不可用。
	a.embedding = embedding.New(a.cfg)
	if a.embedding.Enabled() {
		models := a.cfg.Get().ResolveModels(config.TaskEmbedding)
		a.log.Info("向量检索已启用", "model", models[0])
	} else {
		a.log.Info("未配置 embedding 模型，记忆检索将使用关键词模式",
			"提示", "在 [llm.tasks.embedding] 里填 models 可启用语义检索")
	}

	// 表情包管理器。
	// 数据库或模型不可用时它内部会自行降级（收藏照做、打标签跳过）。
	if a.cfg.Get().Emoji.Enabled {
		a.emoji = emoji.New(a.cfg, a.db, a.llm, a.embedding)
	}

	// 工具注册。
	//
	// 关键约束：提示词里描述的每个工具都必须真的注册过。
	// 曾经照抄了 query_memory 的说明却没实现，模型调用后失败、白烧一轮。
	// 反过来也要注意：功能关闭时不要注册，否则模型会尝试用不存在的库。
	//
	// 走插件系统：按配置挑好工具列表后交给 builtin.ToolsPlugin，
	// 由它统一声明组件并注册。挑哪些工具是部署策略，留在这一层；
	// 「怎么注册、怎么声明」是插件的事，不再堆在 app.go 里。
	registry := tool.NewRegistry()
	// 工具结果的会话级暂存。
	//
	// 超长结果（记忆检索）写进 Planner 历史时只写预览，原文存这里，
	// 模型需要细节时用 read_tool_result 按编号取回 ——
	// 没有它的话，预览里那句「完整原文已保存为 r3」是一句做不到的承诺。
	// 只存内存、按会话隔离、每会话 20 条（对齐参考 tool_result_store.py）。
	toolResults := tool.NewToolResultStore()
	tools := []tool.Tool{
		tool.NewReplyToolFunc(func() bool { return a.cfg.Get().Chat.EnableReplyAt }),
		tool.NewWaitTool(),
		tool.NewReadToolResultTool(toolResults),
	}
	if a.cfg.Get().Memory.Enabled {
		tools = append(tools, tool.NewQueryMemoryToolWithStore(toolResults))
		// 画像查询工具与画像注入是两个能力：
		//   - 注入（profile_enabled）是「本轮说话的人自动带上画像」，省轮次；
		//   - 这个工具是「主动查某个人的画像」，能查到不在本批消息里的人。
		// 两个开关分别控制，对应参考的 enable_memory_query_tool 与
		// enable_person_profile_query_tool（builtin_tool/__init__.py:75-91）。
		//
		// 不注册时模型完全看不到这个工具，所以这里必须判开关 ——
		// 注册了再拒绝会白烧一轮（AGENTS 第 14 条的教训）。
		if a.cfg.Get().Memory.ProfileEnabled {
			tools = append(tools, tool.NewQueryPersonProfileTool())
		}
	}

	// 日程工具。
	//
	// 它需要一个「能找到当前会话消息」的运行时（tool.ScheduleRuntime），
	// 而那是 agent.Runtime 的能力 —— 注册时还没有会话实例。
	// 所以走工厂：每次工具真正执行时才拿到当前会话的 runtime。
	//
	// 参考实现里这个工具是内置的一等公民（builtin_tool/schedule.py），
	// 我们不做桌宠所以只有非 owner 的五个动作，见 tool/schedule.go 的文件头。
	tools = append(tools, tool.NewScheduleTool(a.db.Schedules()))

	// 表情包工具（send_emoji / show_emoji_list）已删除。
	//
	// 依据：`git cat-file -e v1.4.8:src/maisaka/builtin_tool/send_emoji.py`
	// 报 `path does not exist`，而 v1.3.12 能打开 —— 它是 1.4.x 期间被删的。
	// 1.4.8 的 `BUILTIN_TOOL_ENTRIES`（builtin_tool/__init__.py:99-137）
	// 共 12 项，没有任何表情包工具；`git grep show_emoji_list` 在
	// src+prompts 下零命中。
	//
	// 能力去了哪：表情包发送并入 `reply` 的 `attach_emoji` 参数
	// （reply.py:236-260），三种形态（emotion/content、字符串、引用上下文）。
	// 我们在 `tool/reply.go` 的 `parseAttachEmoji` 里对齐了。
	//
	// 顺带解决了一个隐藏问题：send_emoji 工具拿不到「本轮触发了哪条入站消息」，
	// 所以它的发送必然走主动消息配额（见 AGENTS 第 210 条）。
	// 并入 reply 之后锚点自然就有了，这条路径不再需要特例。

	// 群管理工具的策略参数。
	//
	// 白名单/保护名单留空 = 不限制（对齐 settings.py:109/114 的缺省语义）。
	// 开关与时长钳制来自 [qq.admin]，默认值与 settings.py:101-146 逐字一致。
	admin := a.cfg.Get().QQ.Admin
	adminOpts := tool.AdminOptions{
		Lookup:         a.db.Messages(),
		Sessions:       a.db.Sessions(),
		AllowedGroups:  admin.AllowedGroups,
		ProtectedUsers: admin.ProtectedUsers,
		MinDuration:    admin.MinMuteSeconds,
		MaxDuration:    admin.MaxMuteSeconds,
		// 机器人 openid 由网关 READY 回填，装配时还没有 —— 用取值函数。
		BotIDs: func() []string {
			ids := make([]string, 0, 3)
			if id := a.qqDriver.Adapter().AccountID(); id != "" {
				ids = append(ids, id)
			}
			if id := a.cfg.Get().Bot.AccountID; id != "" {
				ids = append(ids, id)
			}
			if id := a.cfg.Get().QQ.UnifiedAccountID; id != "" {
				ids = append(ids, id)
			}
			return ids
		},
	}

	// 过滤器。
	filter := chat.NewFilter(a.cfg.Get().Message.BanWords, a.cfg.Get().Message.BanRegexes, a.cfg.Get().Message.GroupWhitelist)

	// 适配器注册表。
	//
	// 先建注册表再建驱动：驱动注册即绑定路由，路由键来自配置里的账号。
	// 传到 Init 的 AccountID 只是「声明的账号」，网关 READY 后会由
	// Descriptor() 现读真实账号覆盖它 —— 多账号部署时必须按真实账号路由。
	a.qqDriver = qqdriver.New(qqdriver.Options{
		Client:         qq.NewClient(a.cfg.Get().QQ.APIBaseURL, a.cfg.Get().QQ.AppID, a.cfg.Get().QQ.AppSecret),
		Intents:        a.cfg.Get().QQ.Intents,
		AccountID:      a.cfg.Get().Bot.AccountID,
		ReconnectDelay: time.Duration(a.cfg.Get().QQ.ReconnectDelaySec) * time.Second,
		// 别名要接到驱动层，否则 bot.alias_names 是死配置：
		// 别人用「小木」叫它，它完全没反应。见 AGENTS.md 第 8 条同款问题。
		AliasNames: a.cfg.Get().Bot.AliasNames,
	})
	a.drivers = adapter.NewRegistry()
	// 优先级 0：目前只有一个驱动，不涉及同路由多驱动竞争。
	a.drivers.MustRegister(a.qqDriver, 0)
	a.log.Info("适配器已注册", "drivers", a.drivers.IDs())

	// 群管理工具（禁言 / 踢人 / 撤回）。
	//
	// 必须在驱动创建之后追加：它们要用 a.qqDriver.Adapter().Client()
	// 与运行期的机器人 openid。放在上面的 tools 初始列表里会拿到 nil ——
	// 正是 assemble_test.go 那条「能力端口在驱动之前接线」panic 的同款顺序错误。
	//
	// 参考实现这三个工具各有开关（settings.py:105/124/136），
	// 默认 mute/recall = true、kick = false。**默认关掉踢人是有理由的**：
	// 它需要单独申请「移除群成员」接口权限，没申请的机器人调它必然失败，
	// 而模型会先看到工具、调一次、再吃一个权限错 —— 白烧一轮。
	//
	// 开关关掉时**不注册**工具，而不是注册了在 Execute 里拒绝：
	// 后者会让模型在 schema 里看见它，同样白烧一轮。
	adminOpts.API = a.qqDriver.Adapter().Client()
	if admin.Mute {
		tools = append(tools, tool.NewSetMuteTool(adminOpts))
	}
	if admin.Kick {
		tools = append(tools, tool.NewKickMemberTool(adminOpts))
	}
	if admin.Recall {
		tools = append(tools, tool.NewRecallMessageTool(adminOpts))
	}

	// 能力表。
	//
	// 顺序有硬要求：必须在驱动创建之后。端口里持有 Sender（来自 qqDriver），
	// 在驱动之前接线会拿到 nil，启动时 panic —— 这个顺序错误单元测试
	// 抓不到（测试不走 app.init），只有真实启动才会暴露。
	//
	// capabilities 记录「本构建版本实际接线了哪些能力」，未接线的能力
	// 在插件调用时返回明确的 ErrNotWired（见 internal/plugin/capability）。
	// 现阶段的接线范围刻意很小：插件要发送消息就走 send.text / send.image，
	// 要调模型就走 llm.generate。其余能力等真的有插件需要时再接 ——
	// 提前接一堆没人用的能力端口，就是「写了却没人调」的死代码。
	a.capabilities = capability.NewRegistry()
	a.capabilities.MustRegister(capability.SendText, sendTextPort{sender: a.qqDriver.Adapter()})
	a.capabilities.MustRegister(capability.SendImage, sendImagePort{sender: a.qqDriver.Adapter()})
	a.capabilities.MustRegister(capability.LLMGenerate, llmGeneratePort{client: a.llm})

	// 插件注册表。
	a.plugins = plugin.NewRegistry()
	a.plugins.MustRegister(builtin.NewToolset(builtin.ToolsetOptions{
		Registry: registry,
		Tools:    tools,
	}))

	// 真正加载插件。
	//
	// 这一步不能省：只 Register 不 Load 的话，插件永远不会执行，
	// 工具也就永远不会被注册到 registry —— 表现是「机器人完全不回话」，
	// 而且日志里只有「插件已注册」这条正常信息，看不出问题。
	// AGENTS.md 第 49 条记的就是这个坑：功能「完成了」但根本没有触发方。
	//
	// 能力端口按插件逐份注入：每个插件拿到自己的 Context，
	// 只注入它需要的那几项 —— 这与参考实现的 capability 授权模型一致。
	loadReport, err := a.plugins.LoadAll(a.ctx, a.newPluginContext)
	if err != nil {
		return fmt.Errorf("加载插件失败: %w", err)
	}
	if !loadReport.OK() {
		// 插件加载失败不阻断启动，但必须大声报出来。
		// 静默放过会让「插件加载成功」与「插件加载失败」在日志上长得一样。
		a.log.Error("部分插件加载失败", "failed", loadReport.Failed)
	}
	a.log.Info("插件已加载", "loaded", loadReport.Loaded,
		"tools", len(a.plugins.ComponentsOfType(plugin.ComponentTool)))

	// 能力接线自检：把「本版本有哪些能力没接」变成启动日志里的一个数字。
	//
	// 未接线不是错误 —— 我们的构建本来只实现一部分能力
	// （AGENTS.md 明确不做 MCP、子代理、电脑操作、联网搜索、遥测、i18n）。
	// 它的价值是让「插件调了一个没接的能力」这件事可以提前看见，
	// 而不是等运行时炸出来。
	wired, total := a.capabilities.Coverage()
	a.log.Info("能力接线情况", "wired", wired, "total", total,
		"提示", "未接线的能力在插件调用时返回明确的未接线错误")

	a.log.Info("工具已注册", "tools", registry.Names())

	// 机器人自身 ID 过滤。
	filter.SetBotIDs([]string{a.cfg.Get().Bot.AccountID, a.cfg.Get().QQ.UnifiedAccountID})

	// 配置热更新：过滤器自己缓存了编译好的正则与白名单集合，
	// 换快照不会自动让它重建，必须在这里推一把。
	// 不接的话表现是「WebUI 上改了屏蔽词，机器人照样回」——
	// 这种「改完没反应」比没有这个配置更糟（AGENTS.md 第 50 条）。
	a.cfg.OnSave(func(_, next *config.Config) {
		filter.Update(next.Message.BanWords, next.Message.BanRegexes, next.Message.GroupWhitelist)
		filter.SetBotIDs([]string{next.Bot.AccountID, next.QQ.UnifiedAccountID})
	})

	// 路由器。
	a.hub = router.NewHub(a.ctx, router.HubOptions{
		Config:    a.cfg,
		Store:     a.db,
		LLM:       a.llm,
		Prompts:   a.prompts,
		Registry:  registry,
		Sender:    a.qqDriver.Adapter(),
		Filter:    filter,
		Emoji:     emojiCollectorOrNil(a.emoji),
		Embedding: a.embedding,
	})

	// 学习器：表达与黑话。
	// 两个开关都关时它不会发起任何模型调用（Start 内部会立刻返回）。
	if a.cfg.Get().Learning.ExpressionEnabled || a.cfg.Get().Learning.JargonEnabled {
		a.learner = learning.New(learning.Options{
			Config: a.cfg,
			LLM:    a.llm,
			Store:  a.db,
		})
		a.learner.Start(a.ctx)
		a.log.Info("学习器已启动",
			"expression", a.cfg.Get().Learning.ExpressionEnabled,
			"jargon", a.cfg.Get().Learning.JargonEnabled,
			"interval_min", a.cfg.Get().Learning.IntervalMinutes,
		)
	}

	// 入站接线。
	//
	// 走适配器注册表的统一入站回调，不走 qq 包自己的 OnMessage ——
	// 这样加第二个平台时，这里一行都不用改：注册表会给每个驱动
	// 注入同一个回调，回调里按路由键分派。
	//
	// 注意 qqdriver 在内部已经处理了「管理命令优先于聊天消息」，
	// 所以这里只需要处理聊天消息本身。
	a.drivers.SetInboundHandler(func(ctx context.Context, in adapter.InboundMessage) error {
		msg, ok := in.Message.(*domain.Message)
		if !ok || msg == nil {
			return fmt.Errorf("入站消息载荷类型异常: %T", in.Message)
		}
		a.hub.Dispatch(msg, in.Scene, in.TargetID, in.RouteKey.AccountID)
		return nil
	})

	// 日程到期扫描。
	//
	// 与保留期清理同款：一个 goroutine + ticker，靠 a.ctx 收尾。
	// 必须在 hub 之后启动 —— 投递要用 hub。
	a.startScheduleSweeper()

	// 历史记忆向量回填。
	//
	// 两个触发场景：首次启用向量检索、换了 embedding 模型。
	// 放后台跑：回填可能要处理几百条，不能拖慢启动。
	if a.embedding.Enabled() && a.cfg.Get().Memory.Enabled {
		go a.backfillEmbeddings()
	}

	// 管理命令接线已删除。
	//
	// 原来这里挂的是 /assign_id 与 /assign_group_id，作用是把 OpenID 绑到
	// 真实 QQ 号。整套东西已按参考实现判为「不该存在」：
	//
	//   - 参考实现 mapping_migration.py 做的是「迁移完成后把 enable_mapping
	//     写回 false」，也就是说**映射是过渡态，终态是关掉**。
	//   - 映射的唯一作用是统一 ID ↔ OpenID 互转，而我们从 codec 起就
	//     直接用原始 OpenID（qq/codec.go 取 member_openid / user_openid），
	//     架构上没有「统一 ID」这一层，映射无处可用。
	//   - 实测也确认了：openid_map 这个 kv 键除写入方外零读取方，
	//     命令连回执都只写日志、不发出去 —— 完整的安慰剂。
	//
	// 按 AGENTS 第 56 条（只有赋值没有读取就删）整文件删除。
	// `qq.assign_admin_ids` 配置项随之删除（它只护着这个死命令）。
	// 将来真要支持「跨机器人数据对齐」，正确形态是在 codec 层引入
	// 统一 ID 概念并以它为主键，而不是事后靠命令补一张映射表。

	// 保留期清理。老数据不清会拖慢恢复上下文与检索，
	// 而且 reasoning_records 涨得比消息快得多（每轮一条，单条可达 64KB）。
	a.startRetentionSweeper()

	// 机器人身份就绪后，把它加进过滤名单，避免自问自答。
	go a.watchBotIdentity(filter)

	// WebUI。
	if a.cfg.Get().Web.Enabled {
		a.web = web.NewServer(web.Options{
			Config:  a.cfg,
			Store:   a.db,
			Hub:     a.hub,
			Prompts: a.prompts,
			LLM:     a.llm,
			Restart: a.restarter(),
			// 三套注册表交给「集成」页展示。
			// 翻译逻辑在 integration.go：web 包不认识 adapter / plugin 的类型。
			Adapters:     integrationAdapterLister{reg: a.drivers},
			Plugins:      integrationPluginLister{reg: a.plugins},
			Capabilities: integrationCapabilityLister{reg: a.capabilities},
		})
		logx.SetBroadcaster(a.web)
		// 消息落库后推事件给 WebUI（前端实时刷新）。
		// hub 先建、web 后建，所以建好后再注入，注入方式与上面一行同款。
		a.hub.SetNotifier(a.web)
	}

	a.log.Info("初始化完成")
	return nil
}

// restarter 构造「重启自己」的实现。
//
// 三个回调的分工必须说清楚，否则重启会以各种方式失败：
//   - Release：只放掉 WebUI 端口。必须在起新进程之前，否则新进程
//     bind 失败，而 app.go 对 WebUI 启动失败只记警告 —— 结果是
//     机器人活着但网页永远打不开。
//   - Exit：走正常的 shutdown + os.Exit，让网关断开、库关闭。
//   - Args/Dir：完整保留启动方式。丢了 -config，新进程会去读
//     默认的 config.toml（可能在另一个目录），表现是「重启后配置全变默认」。
func (a *App) restarter() web.Restarter {
	dir, err := os.Getwd()
	if err != nil {
		a.log.Warn("取工作目录失败，重启功能将不可用", "err", err)
		return nil
	}
	return &web.ExecRestarter{
		Args: os.Args[1:],
		Dir:  dir,
		Release: func() {
			if a.web != nil {
				a.web.ReleaseListener()
			}
		},
		Exit: func() {
			a.cancel()
			a.shutdown()
			os.Exit(0)
		},
		Log: func(msg string, fields ...any) {
			a.log.Info(msg, fields...)
		},
	}
}

// shutdown 优雅关闭。
//
// 顺序与 MaiBot 一致：先断消息入口，再停会话，再关资源。
func (a *App) shutdown() {
	a.log.Info("开始关闭")

	// 1. 停适配器，不再收新消息。
	if a.drivers != nil {
		if report := a.drivers.StopAll(); !report.OK() {
			// 单个驱动停不下来不阻断整体关闭，但要留痕：
			// 静默吞掉会让「关闭慢」变成无从查起的问题。
			a.log.Warn("部分适配器停止失败", "failed", report.Failed)
		}
	}

	// 2. 停所有会话。
	if a.hub != nil {
		a.hub.Close()
	}

	// 3. 停 WebUI。
	if a.web != nil {
		a.web.Stop()
	}

	// 3.5 卸载插件。
	//
	// 放在停 WebUI 之后：插件可能还在往 WebUI 的日志通道写东西。
	// 放在关数据库之前：插件的 Unload 可能还要读自己的配置。
	if a.plugins != nil {
		if report := a.plugins.UnloadAll(); !report.OK() {
			a.log.Warn("部分插件卸载失败", "failed", report.Failed)
		}
	}

	// 4. 等后台任务收尾（表情包打标签、学习任务）。
	if a.emoji != nil {
		a.emoji.Close()
	}

	// 4.5 等后台清理协程收尾，再关库
	// （否则它会拿着已关闭的 *sql.DB 报错刷屏）。
	a.wg.Wait()

	// 5. 关数据库。
	if a.db != nil {
		if err := a.db.Close(); err != nil {
			a.log.Warn("关闭数据库失败", "err", err)
		}
	}

	// 先说完「已关闭」再关日志：logx.Close 之后文件出口是关闭态，
	// 反过来的话这条 Info 不会落盘，旧实现还会把文件重新建出来。
	a.log.Info("已关闭")
	logx.Close()
}

// emojiCollectorOrNil 把具体类型转成接口，nil 时返回真正的 nil 接口值。
//
// 直接写 Emoji: a.emoji 会得到一个「有具体类型的 nil 接口」，
// 在 Hub 里 `if h.emoji == nil` 判断不出来 —— 这是 Go 接口最经典的坑。
func emojiCollectorOrNil(m *emoji.Manager) router.EmojiCollector {
	if m == nil {
		return nil
	}
	return m
}

// backfillEmbeddings 给历史记忆补向量。
//
// 分批推进直到没有待处理的：首次启用时库里可能有几百条旧记忆，
// 一次性全塞进一个请求会被服务端拒绝，也容易超时。
func (a *App) backfillEmbeddings() {
	summarizer := memory.NewSummarizer(a.cfg, a.llm, a.db, a.embedding)

	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Minute)
	defer cancel()

	total := 0
	for {
		n, err := summarizer.Backfill(ctx, 50)
		if err != nil {
			a.log.Warn("记忆向量回填中断", "done", total, "err", err)
			return
		}
		total += n
		if n == 0 {
			break
		}
		// 防止异常情况下无限循环。
		if total > 10000 {
			a.log.Warn("记忆向量回填已达上限，剩余部分下次启动继续", "done", total)
			break
		}
	}

	if total > 0 {
		a.log.Info("记忆向量回填全部完成", "count", total)
	}
}
