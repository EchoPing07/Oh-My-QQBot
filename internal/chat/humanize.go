package chat

import (
	"strings"
	"time"
	"unicode/utf8"
)

// 拟人化后处理。
//
// 对应 MaiBot 的：
//   - chat/utils/utils.py:557-607 的 calculate_typing_time
//   - chat/utils/utils.py:610-612 的 truncate_message（见 TruncateMessageWith）
//
// 不做错别字生成（配置里已明确不要）。

// TypingConfig 是打字延迟配置。
type TypingConfig struct {
	// Speed 是打字速度，0 最快，1 默认，2 更慢。
	// 对应参考实现 response_post_process.typing_speed（ge=0, le=2）。
	Speed float64
	// Enabled 是否启用打字延迟。
	Enabled bool
	// IsEmoji 表示这一条是纯表情包分段。
	// 对应参考实现 calculate_typing_time(is_emoji=...)。
	IsEmoji bool
	// IsImage 表示这一条是「有图片且没有文字」的纯图分段。
	// 对应参考实现 send_service.py:699-701 的
	// `is_image = 有 ImageComponent and 没有任何非空 TextComponent`。
	IsImage bool
}

// 打字延迟的四个常数，逐字取自参考实现 chat/utils/utils.py:560-561,585,592。
const (
	// typingChineseSeconds 是每个中文字符的耗时（参考 `chinese_time: float = 0.3`）。
	typingChineseSeconds = 0.3
	// typingEnglishSeconds 是每个非中文字符的耗时（参考 `english_time: float = 0.15`）。
	// 注意参考里「非中文」= 一切不是 \u4e00-\u9fff 的字符，不只是英文字母。
	typingEnglishSeconds = 0.15
	// typingSingleCharExtra 是单汉字特例额外加的回车时间（参考 `+ 0.3  # 加上回车时间`）。
	typingSingleCharExtra = 0.3
	// typingMediaSeconds 是 emoji / 纯图片的固定耗时（参考 `total_time = 1`）。
	typingMediaSeconds = 1.0
)

// CalculateTypingTime 模拟打字耗时，返回「额外等待时间」（不含模型生成耗时）。
//
// **逐行照抄参考实现 refs/MaiBot/src/chat/utils/utils.py:557-607**。
// 旧实现是自创公式（中英一律 50ms/字 + 基础反应 300ms + 线性缩放
// `0.25+speed*1.125` + 200ms 下限 + 6s 上限），与参考的系数、单位、特例、
// 乘法方式**全部不同**，本文件原来的注释「思路与 MaiBot 一致」不成立，
// 已重写。
//
// 参考实现的完整公式（数值逐项标注在哪一行）：
//
//	chinese_chars = sum("\u4e00" <= c <= "\u9fff" for c in input_string)     # :581
//	if not (is_emoji or is_image) and chinese_chars == 1 \
//	        and len(input_string.strip()) == 1:                             # :584
//	    return chinese_time * 3 + 0.3        # 0.3*3+0.3 = 1.2 秒           # :585
//	total_time = 0.0                                                        # :588
//	for c in input_string:                                                  # :589
//	    total_time += chinese_time if "\u4e00" <= c <= "\u9fff" else english_time  # :590
//	if is_emoji or is_image:                                                # :591
//	    total_time = 1                                                      # :592
//	typing_speed = global_config.response_post_process.typing_speed         # :594
//	if typing_speed <= 0:                                                   # :595
//	    return 0                                                            # :596
//	total_time *= typing_speed                                              # :597
//	return total_time                                                       # :607
//
// 三处容易抄错、需要单独说明：
//
//  1. **单汉字特例在乘 typing_speed 之前 return**（:585 早于 :594）。
//     所以 `"好"` 恒为 1.2 秒，与 typing_speed 无关 ——
//     这不是笔误：参考里那段 return 确实跳过了速度系数。
//  2. **回车时间 0.3 秒只出现在单汉字特例里**。函数末尾那行
//     `return total_time  # 加上回车时间` 是历史注释残留，正文并没有再加 0.3
//     （`:599-606` 全是注释掉的内容）。所以「100 个汉字」= 30 秒，不是 30.3 秒。
//  3. **没有上下限**。参考既没有下限也没有上限：`typing_speed=2` 时
//     100 个汉字就是等 60 秒，那是用户的显式选择。
//     下限与上限都会让「调慢一点」这个显式配置静默失效。
//
// 我们**保留** `speed` 钳到 [0,2]：参考的 `ge=0, le=2` 是配置层约束
// （official_configs.py:4503-4506），函数本身不 clamp。我们的配置是 toml，
// 手改可以写进 5 —— 不 clamp 会让一条回复等上百秒，
// 而「配置越界」并不是模型或用户的意图。钳位只影响越界值，0..2 内与参考完全一致。
func CalculateTypingTime(text string, cfg TypingConfig) time.Duration {
	if !cfg.Enabled {
		return 0
	}

	// 单汉字特例（参考 :584-585，`len(input_string.strip()) == 1`
	// 在 Python 里是按字符数算，Go 里对应 rune 数）。
	chineseChars := 0
	for _, r := range text {
		if isChineseChar(r) {
			chineseChars++
		}
	}
	isMedia := cfg.IsEmoji || cfg.IsImage
	if !isMedia && chineseChars == 1 && utf8.RuneCountInString(strings.TrimSpace(text)) == 1 {
		seconds := typingChineseSeconds*3 + typingSingleCharExtra // 1.2
		return time.Duration(seconds * float64(time.Second))
	}

	// 逐字符累加（参考 :588-590）。
	total := 0.0
	for _, r := range text {
		if isChineseChar(r) {
			total += typingChineseSeconds
		} else {
			total += typingEnglishSeconds
		}
	}
	if isMedia {
		// 参考 :591-592 是**覆盖**而非累加：纯表情/纯图固定 1 秒。
		total = typingMediaSeconds
	}

	// 速度系数（参考 :594-597）。顺序照抄：先判 <=0，再乘。
	speed := cfg.Speed
	if speed < 0 {
		speed = 0
	}
	if speed > 2 {
		speed = 2
	}
	if speed <= 0 {
		return 0
	}
	total *= speed

	return time.Duration(total * float64(time.Second))
}

// isChineseChar 判断是否为汉字，判据与参考 :581/:590 完全一致：
// `"\u4e00" <= char <= "\u9fff"`。
//
// 刻意不用 unicode.Is(unicode.Han, r)：那会连扩展区（U+3400 起）
// 与兼容区一起认成汉字，与参考的边界不同。
func isChineseChar(r rune) bool { return r >= '\u4e00' && r <= '\u9fff' }

// TruncateMessageWith 截断文本并追加自定义替换文案。
//
// 参考实现的 cut 是按 Python 的字符下标切，
// 这里换算成 rune 而非 byte —— 按 byte 切会把一个汉字劈成两半，
// 生成非法 UTF-8，最终整条 JSON 都发不出去。
func TruncateMessageWith(text string, maxLen int, replacement string) string {
	if maxLen <= 0 {
		return text
	}
	runes := []rune(text)
	if len(runes) <= maxLen {
		return text
	}
	return string(runes[:maxLen]) + replacement
}

// CleanReplyText 清理模型输出里常见的前后缀噪声。
//
// 模型经常自作主张加「回复：」、引号、括号动作描写等。
// 这里做保守清理，只处理最明显的情况。
func CleanReplyText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}

	s = stripInstructionEcho(s)
	if s == "" {
		return s
	}

	// 去掉整体包裹的引号。
	pairs := [][2]string{
		{`"`, `"`},
		{"“", "”"},
		{"「", "」"},
		{"『", "』"},
	}
	for _, p := range pairs {
		if strings.HasPrefix(s, p[0]) && strings.HasSuffix(s, p[1]) &&
			utf8.RuneCountInString(s) > 2 {
			s = strings.TrimSpace(s[len(p[0]) : len(s)-len(p[1])])
		}
	}

	// 下去掉 "回复：" / "回答：" 这类前缀。
	//
	// 刻意不处理「昵称：」形式：昵称是配置项（bot.nickname），
	// 在 chat 包里拿不到它，而且模型本来也不该在正文前自报名字。
	for _, prefix := range []string{"回复：", "回复:", "回答：", "回答:"} {
		if strings.HasPrefix(s, prefix) {
			s = strings.TrimSpace(strings.TrimPrefix(s, prefix))
		}
	}

	return s
}

// instructionEchoPrefixes 是模型会当成「待回应指令」而照抄下来的开头。
//
// 来源：Replyer 请求的末尾块曾经误用 Planner 的提醒，里面有
// 「不调用工具」「使用reply回复」，模型于是先吐一句「不调用工具，直接回。」
// 再接正文。代码侧已经改用正确尾注（见 prompt.ReplyerReplyInstruction），
// 这里是最后一道兜底：已有脏数据、或者其他模型偶然模仿，也不让它发到群里。
//
// 刻意严格：只认这几种完整开头，不做模糊匹配 ——
// 群里真的有人会聊「不调用工具」这件事，那属于正文，不能删。
var instructionEchoPrefixes = []string{
	"不调用工具",
	"不用调用工具",
	"不需要调用工具",
	"不需要工具",
	"不用工具",
	"用reply回复",
	"用 reply 回复",
	"无需检索",
	"不用搜",
}

// stripInstructionEcho 丢弃开头那行指令回声，只留下正文。
//
// 只在两个条件同时成立时才动手：
//  1. 第一行以已知回声开头（instructionEchoPrefixes）
//  2. 后面确实还有非空正文（否则删了就什么都不剩，那也不是回声，
//     而是模型只说了这一句 —— 这种情况保留原文，让上层报「空内容」或者照发）
func stripInstructionEcho(s string) string {
	first, rest, found := strings.Cut(s, "\n")
	if !found || strings.TrimSpace(rest) == "" {
		return s
	}

	head := strings.TrimSpace(first)
	matched := false
	for _, p := range instructionEchoPrefixes {
		if strings.HasPrefix(head, p) {
			matched = true
			break
		}
	}
	if !matched {
		return s
	}

	// 第一行可能还带着「，直接回就行。」这类尾巴，整行丢掉即可。
	return strings.TrimSpace(rest)
}
