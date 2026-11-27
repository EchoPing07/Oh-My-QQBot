package app

import (
	"context"
	"fmt"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/agent"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/llm"
)

// 本文件是「插件能力端口」的实现。
//
// # 为什么端口实现在 app 层
//
// 端口需要同时看到 Sender、LLM、Store 这些东西，而它们只在 app 层
// 被装配到一起。放在别的层会导致要么抽一个巨大的依赖结构体，
// 要么让下层反向依赖上层。
//
// # 约定
//
// 每个端口都只做「翻译」：把插件给的宽松参数翻译成内部类型，
// 然后调用真实的业务方法。不得在这里塞业务逻辑 ——
// 业务逻辑在 internal/agent 与 internal/qq，塞进来就分叉了。
//
// 参数缺失或类型不对时返回错误，绝不「用默认值猜一猜」：
// 猜错的后果是插件以为自己在做 A，实际做了 B。

// sendTextPort 实现 capability.send.text。
type sendTextPort struct {
	sender agent.Sender
}

// SendText 发送一条纯文本。
func (p sendTextPort) SendText(ctx context.Context, scene, target, text string) (domain.SendResult, error) {
	if p.sender == nil {
		return domain.SendResult{}, fmt.Errorf("send.text: 宿主没有可用的发送器")
	}
	if target == "" {
		return domain.SendResult{}, fmt.Errorf("send.text: target 不能为空")
	}
	if text == "" {
		return domain.SendResult{}, fmt.Errorf("send.text: text 不能为空")
	}
	return p.sender.SendText(ctx, scene, target, text, "", domain.Reference{})
}

// sendImagePort 实现 capability.send.image。
//
// 与 send.text 分开是因为 QQ 侧一条消息只能承载一种内容（AGENTS.md 第 6 条）：
// 文本 + 图片必须拆成两条发。把它们合成一个能力会让插件无法表达「先图后文」。
type sendImagePort struct {
	sender agent.Sender
}

// SendImage 发送一张图片。
func (p sendImagePort) SendImage(ctx context.Context, scene, target string, binary []byte, mimeType string) (domain.SendResult, error) {
	if p.sender == nil {
		return domain.SendResult{}, fmt.Errorf("send.image: 宿主没有可用的发送器")
	}
	if target == "" {
		return domain.SendResult{}, fmt.Errorf("send.image: target 不能为空")
	}
	if len(binary) == 0 {
		return domain.SendResult{}, fmt.Errorf("send.image: 图片数据为空")
	}
	return p.sender.SendSegments(ctx, scene, target, []domain.Segment{{
		Type:     domain.SegmentImage,
		Binary:   binary,
		MimeType: mimeType,
	}}, "", domain.Reference{})
}

// llmGeneratePort 实现 capability.llm.generate。
type llmGeneratePort struct {
	client *llm.Client
}

// GenerateRequest 是一次插件发起的模型调用。
//
// 参数刻意保持最少：插件不需要知道任务分配、重试策略、超时。
// 那些是宿主的配置，插件只关心「给我一段文本」。
type GenerateRequest struct {
	// Prompt 是提示词，不能为空。
	Prompt string
	// SystemPrompt 是可选的系统提示。
	SystemPrompt string
	// ModelName 为空时用宿主配置的默认任务模型。
	ModelName string
	// MaxTokens <= 0 时用宿主默认值。
	MaxTokens int
}

// Generate 调用模型生成文本。
//
// 走的是与 Planner/Replyer 相同的 Generate 路径，所以模型配置、重试、
// 超时、用量统计的行为完全一致 —— 如果插件自己拼 HTTP 请求，
// 用量就不会进 usage 表，WebUI 上的统计会缺口。
//
// 用哪个任务槽：默认 TaskReplyer（最快、最会说人话的那一档）。
// 不新开任务槽是因为那会要求用户多配一份模型，而插件生成
// 通常就是「帮我说句话」，语义上贴近 Replyer。
func (p llmGeneratePort) Generate(ctx context.Context, req GenerateRequest) (string, error) {
	if p.client == nil {
		return "", fmt.Errorf("llm.generate: 宿主没有可用的模型客户端")
	}
	if req.Prompt == "" {
		return "", fmt.Errorf("llm.generate: prompt 不能为空")
	}

	messages := make([]llm.Message, 0, 2)
	if req.SystemPrompt != "" {
		messages = append(messages, llm.Message{Role: "system", Content: req.SystemPrompt})
	}
	messages = append(messages, llm.Message{Role: "user", Content: req.Prompt})

	lreq := &llm.Request{
		Model:    req.ModelName,
		Messages: messages,
	}
	// 零值表示「不发送这个字段」，与参考实现的语义一致，所以只在正数时设置。
	if req.MaxTokens > 0 {
		maxTokens := req.MaxTokens
		lreq.MaxTokens = &maxTokens
	}

	resp, err := p.client.Generate(ctx, config.TaskReplyer, lreq)
	if err != nil {
		return "", err
	}
	return resp.Content, nil
}
