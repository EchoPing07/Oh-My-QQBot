package llm

// 任务槽（TaskName）的 llm 侧解析。
//
// 任务槽的权威定义在 internal/config/lookup.go 的 TaskName 常量里。
// 本文件不新增配置项：只补两个参考实现有、而我们这边尚未接线的槽位，
// 并用「留空回退」的规则把它们指到现有槽上，等 config 侧加字段后
// 只需改这里的读取点。

import "github.com/ohmyqqbot/oh-my-qqbot/internal/config"

// TaskFast 是「快速任务槽」。
//
// 参考实现 model_configs.py:515-522 的 fast_model，留空时回退 utils
// （utils_model.py:83-88 的 EMPTY_TASK_FALLBACKS: {"fast_model": "utils"}）。
// 消费方是动作判断器、LLM 断句、表情选择、工具结果压缩四处。
//
// 我们暂时只有动作判断器会用到它（agent/judge.go 目前硬用 TaskUtils）。
// 收益很具体：判断器每轮可能调一次，和记忆摘要共用同一个模型时，
// 想给判断器换个便宜快模型就得连摘要质量一起降。
//
// TODO(config): 待接线 TasksConfig.Fast（toml 键 [llm.tasks.fast]），
// 默认值与参考 default_model_config.py:52 一致：
// max_tokens 8192 / temperature 0.3 / hard_timeout 120。
// config 加完后把 TaskModels/TaskConfigFor 里的回退分支留着即可
// （留空仍要回退 utils，这是参考的语义，不是临时补丁）。
const TaskFast config.TaskName = "fast"

// TaskModels 返回任务实际可用的模型列表。
//
// 与 config.ResolveModels 的区别只有一处：TaskFast 显式回退到 utils。
// config.ResolveModels 不认识 fast（它没有 case），会返回 nil，
// 直接用它调 Generate 就是「没有可用模型」。
func TaskModels(cfg *config.Config, name config.TaskName) []string {
	if cfg == nil {
		return nil
	}
	if name == TaskFast {
		// TODO(config): 配置项接上后改成「先读 fast，为空再回退 utils」。
		// 现在就等价于「fast 恒为空」，与参考的留空回退完全一致。
		return cfg.ResolveModels(config.TaskUtils)
	}
	return cfg.ResolveModels(name)
}

// TaskConfigFor 返回任务参数配置，同样负责 fast → utils 的回退。
func TaskConfigFor(cfg *config.Config, name config.TaskName) config.TaskModelConfig {
	if cfg == nil {
		return config.TaskModelConfig{}
	}
	if name == TaskFast {
		return cfg.Task(config.TaskUtils)
	}
	return cfg.Task(name)
}
