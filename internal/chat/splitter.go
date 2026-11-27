package chat

import (
	"math/rand"
	"regexp"
	"strings"
	"unicode/utf8"
)

// 回复分割。
//
// 对应 MaiBot 的 chat/utils/utils.py:172-509 的规则断句链：
//
//	_prepare_rule_response        (:439-479)
//	  → _split_into_sentence_segments (:172-352)
//	  → _finish_response          (:482-509)
//	    → _merge_processed_segments_to_max_count (:360-415)
//
// 目的：模型经常一次吐出很长一段，直接发出去不像人。
// 真人聊天是一句一句发的，所以要把长回复按句子切开、分多条发出去。
//
// **旧实现的偏离（本次全部改掉）：**
//   - 分隔符集是自创的 {'。','！','？','!','?','…','\n'}，参考是 {，, 空格 。 ; \n}；
//   - 没有任何保护规则（引号内、冒号旁、dash 旁、英数之间）；
//   - 没有概率合并（切法完全确定，不会「像人一样偶尔连发」）；
//   - 没有括号内容剥离、没有西文占比超长保护；
//   - max_sentence_num 被当成「单条句数上限」，参考是「总段数阈值」；
//   - max_split_num 压缩是「尾部全并进最后一条」，参考是「均匀分组」。

// SplitConfig 是分割配置。
type SplitConfig struct {
	// Enable 允许把过长回复拆成多条。
	// 对应参考 response_splitter.enable（official_configs.py:4541-4552）。
	Enable bool
	// MaxLength 是单条最大长度（字符数）。
	// 对应参考 response_splitter.max_length（默认 512，official_configs.py:4554）。
	//
	// 参考只在「西文占比超长保护」里用它（:464-466 的 max_length * 2），
	// **没有**「单条超过它就硬切」的规则 —— 切条由分隔符与概率合并决定。
	MaxLength int
	// MaxSentenceNum 是**总段数**阈值（不是单条句数）。
	//
	// 对齐参考 utils.py:488-493：分割后段数超过它就放弃分段，
	// OverflowReturnAll 为真时用原文整段，否则换一句默认兜底回复。
	// 旧实现把它当「单条最多几句」，语义完全不同。
	MaxSentenceNum int
	// MaxSplitNum 是一次回复最多拆成几条。
	// 对应参考 response_splitter.max_split_num（默认 3，official_configs.py:4580）。
	MaxSplitNum int
	// ProtectKaomoji 尽量避免把颜文字从中间拆开。
	// 对应参考 response_splitter.enable_kaomoji_protection（默认 false）。
	ProtectKaomoji bool
	// OverflowReturnAll 段数超过 MaxSentenceNum 时用原文整段，而不是换成默认兜底回复。
	OverflowReturnAll bool
	// KeepBracketContent 保留括号里的动作描写，不剥离。
	//
	// **零值 = 参考默认值**。参考的 `remove_bracket_content` 默认 **true**
	// （official_configs.py:4490-4501），也就是「默认剥离」。
	// 如果这里写成 `RemoveBracketContent bool`，零值 false 就变成「默认不剥离」，
	// 与参考相反 —— 而调用点（agent/runtime.go:1256）目前不填这个字段，
	// 那条规则会在生产里静默失效。所以故意反向命名，让零值等于参考默认。
	//
	// 参考行为（utils.py:451-459）：剥掉 () [] （） 里**含中文**的内容，
	// 剥空了兜底「呃呃」。关闭后保留 `（笑）` 这类动作描写。
	//
	// TODO(config): 待接线 response.remove_bracket_content（默认 true，
	// 对应本字段的 false）。
	KeepBracketContent bool
	// Nickname 只在默认兜底回复里用（`{昵称}不知道哦` 两条候选）。
	// 参考取 global_config.bot.nickname（utils.py:418-429）。
	//
	// TODO(config): 待接线 bot.nickname —— chat 包的 SplitConfig 由
	// agent 侧构造，调用点应传 cfg.Bot.Nickname。
	Nickname string
}

// ReplySegment 是一条回复段：正文 + 在原文中紧跟其后的分隔符。
//
// 对齐参考 utils.py:27-36 的 ProcessedResponseSegment（只取我们需要的两个字段）：
//
//	separator 供「多条被压缩回一条时恢复句间停顿」用（:400-405），
//	否则多句会被硬拼成无标点的一整坨。
type ReplySegment struct {
	// Text 是本段正文（已 trim）。
	Text string
	// Separator 是原文中紧跟本段的那个分隔符（最后一段为空串）。
	Separator string
}

// 分隔符集合，逐字取自参考 utils.py:235：
//
//	separators = {"，", ",", " ", "。", ";", "\n"}
//
// 注意：**包含半角空格与换行**，且**不含** ！？!?… —— 参考不在这几个符号上切。
const (
	sepChineseComma = "，"
	sepComma        = ","
	sepSpace        = " "
	sepPeriod       = "。"
	sepSemicolon    = ";"
	sepNewline      = "\n"
)

// isSeparator 判断字符是否属于分隔符集（参考 :235）。
func isSeparator(r rune) bool {
	switch r {
	case '，', ',', ' ', '。', ';', '\n':
		return true
	}
	return false
}

// isQuoteChar 判断是否为引号字符，集合取自参考 :203-214（10 个）。
//
// 参考的处理：遇到引号切换 in_quote 状态；关闭条件是「遇到同一类引号」，
// 且英文单/双引号互相视为同类（:227 的 `ch == current or ch in {'"',"'"} and current in {'"',"'"}`）。
func isQuoteChar(r rune) bool {
	switch r {
	case '"', '\'', '“', '”', '‘', '’', '「', '」', '『', '』':
		return true
	}
	return false
}

// isAsciiQuote 判断是否英文单/双引号（参考里这一对互相闭合）。
func isAsciiQuote(r rune) bool { return r == '"' || r == '\'' }

// isDashChar 是「空格两侧是 dash 就不切」的 dash 集合（参考 :268）。
func isDashChar(r rune) bool { return r == '-' || r == '—' }

// isColonChar 是「分隔符左右是冒号就不切」的冒号集合（参考 :257,261）。
func isColonChar(r rune) bool { return r == ':' || r == '：' }

// isEnglishLetter 对应参考 utils.py:39-42 的 is_english_letter（忽略大小写 a..z）。
func isEnglishLetter(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

// isAlnumForSpace 对应参考 :273-274 的 `prev_char.isdigit() or is_english_letter(prev_char)`。
//
// Python 的 str.isdigit() 比 '0'..'9' 宽（含全角数字等），但参考这里
// 只用于「英数之间不切空格」，全角数字场景极罕见，按 ASCII 判即可。
func isAlnumForSpace(r rune) bool { return (r >= '0' && r <= '9') || isEnglishLetter(r) }

// 颜文字候选模式，用于保护不被切开。
//
// 参考 utils.py:624-635 是**双分支**正则：
//
//	分支 A：括号包裹且内部含至少一个「非中文非英文非数字非空格」字符
//	分支 B：无括号但由颜文字符号集重复 2-15 次
//
// 我们沿用现有的单正则（括号 + 内部 ≤20 字符）作为占位符机制 ——
// 这是本项允许保留的部分（任务要求「保留现在的占位符机制」）。
// 分支 B（`qwq` 这类无括号颜文字）我们**没有**实现，
// 与参考的差异见 splitter 的局限说明（docs/align/04-gate-chat.md §1 第 44 行的 PARTIAL）。
var kaomojiPattern = regexp.MustCompile(`[（(][^（()）\x01\x02]{0,20}[)）]`)

// bracketContentPattern 是「括号内含中文」的剥离正则，逐字对应参考 :453：
//
//	pattern = re.compile(r"[(\[（](?=.*[一-鿿]).*?[)\]）]")
//
// Go 的 RE2 不支持 lookahead，所以改写成「括号内是任意不含括号的字符、
// 且捕获组里必须出现汉字」。语义等价：惰性匹配到最近的右括号，
// 且要求这段里至少有一个汉字。用 FindAllStringIndex 逐段删除以复现
// `pattern.sub("", ...)` 的效果。
var bracketContentPattern = regexp.MustCompile(`[(\[（][^()\[\]（）【】]*?[一-鿿][^()\[\]（）【】]*?[)\]）]`)

// 受保护片段的占位符边界。
// 用不可见控制字符，正常文本里不会出现。
const (
	protectOpen  = '\x01'
	protectClose = '\x02'
)

// 概率合并的强度分档，逐字取自参考 utils.py:306-311：
//
//	if len_text < 12:   split_strength = 0.2
//	elif len_text < 32: split_strength = 0.6
//	else:               split_strength = 0.7
//
// merge_probability = 1.0 - split_strength（:313）。
const (
	mergeStrengthShort  = 0.2 // 原文 < 12 字符
	mergeStrengthMedium = 0.6 // 12 <= 原文 < 32
	mergeStrengthLong   = 0.7 // 原文 >= 32
	shortTextLen        = 12
	mediumTextLen       = 32
)

// 默认兜底回复的候选，逐字取自参考 utils.py:418-429 `_get_random_default_reply`：
//
//	[f"{nickname}不知道哦", f"{nickname}不知道", "不知道哦", "不知道", "不晓得", "懒得说", "()"]
//
// 前两条带昵称；昵称由 SplitConfig.Nickname 提供。
func defaultReplies(nickname string) []string {
	return []string{
		nickname + "不知道哦",
		nickname + "不知道",
		"不知道哦",
		"不知道",
		"不晓得",
		"懒得说",
		"()",
	}
}

// SplitResponse 把一段回复切成多条消息。
//
// 这是对外的稳定 API（调用点 internal/agent/runtime.go:1256）。
// 内部流程逐段照抄参考 _prepare_rule_response + _finish_response：
//
//	 1. 颜文字保护（可选）                        :443-449
//	 2. 括号内容剥离 + 剥空兜底「呃呃」            :451-459
//	 3. 西文占比 < 0.1 且超过 2×MaxLength → 默认回复 :463-468
//	 4. 规则断句 _splitIntoStatementSegments       :470-473
//	 5. 段数 > MaxSentenceNum → 原文 或 默认回复   :488-493
//	 6. 压缩到 MaxSplitNum 条（均匀分组）          :495
//	 7. 恢复颜文字                                 :497-508
//	 8. trim 后过滤空段                            context.py:175-181
//
// **随机性**：第 4 步的概率合并用到随机源。这里用包级可替换函数
// `splitRandFloat`，默认走 math/rand 全局源 ——
// 测试通过 `SetSplitRand` 注入固定序列（与 gate.SampleView 的可注入思路一致）。
// 不注入就无法写「按 0.8/0.4/0.3 的概率合并」这类断言。
func SplitResponse(text string, cfg SplitConfig) []string {
	segments := SplitResponseSegments(text, cfg)
	out := make([]string, 0, len(segments))
	for _, s := range segments {
		if t := strings.TrimSpace(s.Text); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// SplitResponseSegments 与 SplitResponse 同流程，但保留每段的尾随分隔符。
//
// 压缩回一条时要用 Separator 恢复句间停顿（参考 :400-405），
// 只给外部要正文的调用方（agent 发送层）用 SplitResponse 就够。
func SplitResponseSegments(text string, cfg SplitConfig) []ReplySegment {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	if !cfg.Enable {
		return []ReplySegment{{Text: trimmed}}
	}
	if cfg.MaxLength <= 0 {
		cfg.MaxLength = 512
	}
	if cfg.MaxSplitNum <= 0 {
		cfg.MaxSplitNum = 3
	}
	if cfg.MaxSentenceNum <= 0 {
		cfg.MaxSentenceNum = 8
	}

	prepared := prepareRuleResponse(trimmed, cfg)
	segments := finishResponse(prepared, cfg)

	out := make([]ReplySegment, 0, len(segments))
	for _, s := range segments {
		if t := strings.TrimSpace(s.Text); t != "" {
			out = append(out, ReplySegment{Text: t, Separator: s.Separator})
		}
	}
	return out
}

// preparedResponse 对应参考 utils.py:432-436 的 _PreparedResponse。
type preparedResponse struct {
	segments []ReplySegment
	// overflowText 是「段数超限时可以退回的原文」；nil 表示不适用。
	//
	// 参考里它只在「走了规则断句」的分支被赋值（:477），
	// `_finish_response` 靠它是否为 None 决定要不要做段数检查（:485-486）。
	overflowText *string
	kaomoji      []string
}

// prepareRuleResponse 对应参考 utils.py:439-479 的 _prepare_rule_response。
func prepareRuleResponse(text string, cfg SplitConfig) preparedResponse {
	// 1. 先保护颜文字（参考 :443-449）。
	protected, originals := protectKaomoji(text, cfg.ProtectKaomoji)

	// 2. 括号内容剥离（参考 :451-459）。
	cleaned := protected
	if !cfg.KeepBracketContent {
		cleaned = stripBracketContent(protected)
	}
	if cleaned == "" {
		// 参考 :458-459：剥空了兜底「呃呃」。
		return preparedResponse{segments: []ReplySegment{{Text: "呃呃"}}}
	}

	// 3. 西文占比超长保护（参考 :463-468）：
	//    基本是中文（西文占比 < 0.1）却超过 2×max_length → 换默认回复。
	//
	//    为什么不硬切：模型吐 2000 字时硬切成多条 512 字，
	//    QQ 单条有上限、发出去也读不下去；换一句「不知道哦」更安全。
	maxDoubled := cfg.MaxLength * 2
	if westernRatio(cleaned) < 0.1 && utf8.RuneCountInString(cleaned) > maxDoubled {
		return preparedResponse{
			segments: []ReplySegment{{Text: randomDefaultReply(cfg.Nickname)}},
		}
	}

	// 4. 规则断句（参考 :470-473）。
	var segments []ReplySegment
	if cfg.Enable {
		segments = splitIntoSentenceSegments(cleaned)
	} else {
		segments = []ReplySegment{{Text: cleaned}}
	}

	overflow := cleaned
	return preparedResponse{
		segments:     segments,
		overflowText: &overflow,
		kaomoji:      originals,
	}
}

// finishResponse 对应参考 utils.py:482-509 的 _finish_response。
func finishResponse(prepared preparedResponse, cfg SplitConfig) []ReplySegment {
	segments := prepared.segments
	if prepared.overflowText == nil {
		return segments
	}

	// 段数超过 max_sentence_num（参考 :488-493）。
	//
	// **这是参考的语义**：max_sentence_num 是「总段数阈值」，
	// 不是「单条最多几句」。旧实现把它当后者，于是 9 句会被切成多条，
	// 而参考是直接放弃分段、换一句兜底。
	if len(segments) > cfg.MaxSentenceNum {
		if !cfg.OverflowReturnAll {
			return []ReplySegment{{Text: randomDefaultReply(cfg.Nickname)}}
		}
		segments = []ReplySegment{{Text: *prepared.overflowText}}
	}

	// 压缩到 max_split_num 条（参考 :495）。
	segments = mergeSegmentsToMaxCount(segments, cfg.MaxSplitNum)

	// 硬切安全网必须在**恢复颜文字之前**做。
	//
	// 顺序错了会把颜文字劈开：占位符是 6 个 rune，硬切点避开它是安全的；
	// 一旦先还原成真实颜文字（同样 6 个 rune 但内容不同），
	// 硬切点就会落在颜文字中间。
	segments = hardSplitOversized(segments, cfg.MaxLength)

	// 恢复颜文字（参考 :497-508）。
	if len(prepared.kaomoji) > 0 {
		recovered := make([]ReplySegment, 0, len(segments))
		for _, s := range segments {
			recovered = append(recovered, ReplySegment{
				Text:      restoreKaomoji(s.Text, prepared.kaomoji),
				Separator: s.Separator,
			})
		}
		segments = recovered
	}

	return segments
}

// hardSplitOversized 是**我们保留的安全网**（参考没有这一步）。
//
// 参考实现的 max_length 只在「西文占比超长保护」里用一次（:464-466），
// 真正挡住超长内容的机制是「纯中文超过 2×max_length → 换默认回复」（:466-468）。
// 那个机制对**西文占比 ≥ 0.1** 的长文本不生效：一段 5000 字符的英文说明
// 会被按句切开、合并成 max_split_num 条，每条仍可能上千字符。
//
// QQ 单条消息有长度上限，超了整条发送失败。所以这里补一道：
// 单段超过 MaxLength 就硬切（切割点避开颜文字占位符）。
//
// 为什么放在管线最后：前面的规则决定「像人一样怎么分」，
// 这一步只管「不超平台上限」，两者职责不同。
// 代价是可能切出多于 MaxSplitNum 条 —— 这个取舍是有意的：
// **多发几条，比整条发不出去好。**
func hardSplitOversized(segments []ReplySegment, maxLength int) []ReplySegment {
	if maxLength <= 0 {
		return segments
	}
	out := make([]ReplySegment, 0, len(segments))
	for _, s := range segments {
		if utf8.RuneCountInString(s.Text) <= maxLength {
			out = append(out, s)
			continue
		}
		pieces := hardSplitProtected(s.Text, maxLength)
		for i, p := range pieces {
			sep := ""
			if i == len(pieces)-1 {
				sep = s.Separator
			}
			out = append(out, ReplySegment{Text: p, Separator: sep})
		}
	}
	return out
}

// hardSplitProtected 把超长句子硬切，但不切断占位符。
//
// 如果单个占位符本身比 maxLen 还长（颜文字很长而限制很严的极端情况），
// 把它整体作为一个片段输出 —— 宁可超长，也不破坏颜文字的完整性。
func hardSplitProtected(s string, maxLen int) []string {
	runes := []rune(s)
	spans := tokenSpans(runes)

	var out []string
	for len(runes) > 0 {
		take := maxLen
		if take > len(runes) {
			take = len(runes)
		}

		// 如果切点落在占位符内部，往前退到占位符起点。
		adjusted := take
		for adjusted > 0 {
			if !insideToken(spans, adjusted) {
				break
			}
			adjusted--
		}

		if adjusted == 0 {
			// 说明从 0 开始就是个占位符，且它比 maxLen 长。
			// 整体取出这个占位符。
			end := tokenEndAt(spans, 0)
			if end <= 0 || end > len(runes) {
				end = take
			}
			out = append(out, string(runes[:end]))
			runes = runes[end:]
			spans = tokenSpans(runes)
			continue
		}

		out = append(out, string(runes[:adjusted]))
		runes = runes[adjusted:]
		spans = tokenSpans(runes)
	}
	return out
}

// span 是一个占位符在 rune 数组里的 [start, end) 区间。
type span struct {
	start int
	end   int
}

// tokenSpans 扫描出所有占位符区间。
func tokenSpans(runes []rune) []span {
	var out []span
	for i := 0; i < len(runes); i++ {
		if runes[i] != protectOpen {
			continue
		}
		for j := i + 1; j < len(runes); j++ {
			if runes[j] == protectClose {
				out = append(out, span{start: i, end: j + 1})
				i = j
				break
			}
		}
	}
	return out
}

// insideToken 判断切点 pos 是否落在某个占位符内部（不含边界）。
func insideToken(spans []span, pos int) bool {
	for _, sp := range spans {
		if pos > sp.start && pos < sp.end {
			return true
		}
	}
	return false
}

// tokenEndAt 返回从 pos 开始的占位符结束位置。
func tokenEndAt(spans []span, pos int) int {
	for _, sp := range spans {
		if sp.start == pos {
			return sp.end
		}
	}
	return -1
}

// mergeSegmentsToMaxCount 把段数压到 maxCount，逐行照抄参考 utils.py:360-415
// 的 `_merge_processed_segments_to_max_count`（去掉我们没有的纠正段边界）。
//
// **与旧实现的差别**：旧实现是「头 n-1 条各占一段，其余全并进最后一条」，
// 9 段 + maxCount=3 得到 1/1/7，末条远超 max_length。
// 参考是**均匀分组**：先把剩余段均匀分到剩余组里，9 段得到 3/3/3。
//
// 组内多段合并时补回各段的尾随分隔符（参考 :400-405），
// 否则多句会被硬拼成「第一句第二句第三句」这种没有停顿的一坨。
func mergeSegmentsToMaxCount(segments []ReplySegment, maxCount int) []ReplySegment {
	if len(segments) <= maxCount {
		return segments
	}
	if maxCount <= 0 {
		return nil
	}

	// groupStarts 是要保留的组起点下标（参考 :372 的 {0}）。
	segmentCount := len(segments)
	groupStarts := map[int]struct{}{0: {}}

	// 我们还没有「纠正段 / quote_previous 段」（那是错别字功能的一部分，
	// AGENTS 已拍板不做），所以参考 :373-378 的边界收集在这里没有对应物。
	// 只保留均匀分组部分 —— 这正是任务要求的那一半。

	// 均匀分组（参考 :381-393）：
	//   group_size = ceil(remaining_segments / remaining_groups)
	//   start_index 依次前进，最多补到 maxCount 个组。
	evenlySpacedStarts := make([]int, 0, maxCount)
	startIndex := 0
	for groupIndex := 0; groupIndex < maxCount; groupIndex++ {
		remainingSegments := segmentCount - startIndex
		remainingGroups := maxCount - groupIndex
		groupSize := (remainingSegments + remainingGroups - 1) / remainingGroups // 向上取整
		evenlySpacedStarts = append(evenlySpacedStarts, startIndex)
		startIndex += groupSize
	}
	for _, candidateStart := range evenlySpacedStarts {
		if len(groupStarts) >= maxCount {
			break
		}
		groupStarts[candidateStart] = struct{}{}
	}

	sortedStarts := make([]int, 0, len(groupStarts))
	for start := range groupStarts {
		sortedStarts = append(sortedStarts, start)
	}
	sortInts(sortedStarts)

	merged := make([]ReplySegment, 0, len(sortedStarts))
	for groupIndex, groupStart := range sortedStarts {
		groupEnd := segmentCount
		if groupIndex+1 < len(sortedStarts) {
			groupEnd = sortedStarts[groupIndex+1]
		}
		group := segments[groupStart:groupEnd]

		var parts strings.Builder
		for position, segment := range group {
			parts.WriteString(segment.Text)
			if position < len(group)-1 {
				parts.WriteString(segment.Separator)
			}
		}
		merged = append(merged, ReplySegment{
			Text:      parts.String(),
			Separator: group[len(group)-1].Separator,
		})
	}
	return merged
}

// sortInts 是「升序插入排序」—— 组数上限就是 maxCount（默认 3），
// 规模极小，不值得为它引入 sort 包。
func sortInts(a []int) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}

// splitIntoSentenceSegments 对应参考 utils.py:172-352 的
// `_split_into_sentence_segments`，返回 (内容, 尾随分隔符)。
//
// 完整规则（参考行号对应在各段注释里）：
//  1. 预处理换行（:185-190）
//  2. < 3 字符按 1% 概率逐字切（:195-199）
//  3. 标记引号内部（:201-232）
//  4. 扫字符：分隔符 + 三条「不要切」判定（:234-291）
//  5. 按原文长度决定合并概率，概率性合并相邻段（:305-336）
//  6. 规范化段落里的换行、过滤空白段（:338-349）
func splitIntoSentenceSegments(text string) []ReplySegment {
	// ── 1. 预处理换行（参考 :185-190）───────────────────────────────
	// 1a. 连续换行压成一个（`\n\s*\n+` → `\n`）。
	text = collapseNewlines(text)
	// 1b. 换行与其它分隔符组合时限定顺序（`:189-190`）：
	//     `\n\s*([，,。;\s])` → `\n\1`，`([，,。;\s])\s*\n` → `\1\n`
	text = normalizeNewlineSeparatorMix(text)

	runes := []rune(text)
	lenText := len(runes)

	// ── 2. < 3 字符（参考 :195-199）─────────────────────────────────
	// 注意参考用的是 `len(text)`（字符数）。1% 概率逐字拆成多段。
	if lenText < 3 {
		if splitRandFloat() < 0.01 {
			out := make([]ReplySegment, 0, lenText)
			for _, r := range runes {
				out = append(out, ReplySegment{Text: string(r)})
			}
			return out
		}
		if lenText == 0 {
			return nil
		}
		return []ReplySegment{{Text: text}}
	}

	// ── 3. 标记引号内部（参考 :201-232）─────────────────────────────
	insideQuote := markInsideQuote(runes)

	// ── 4. 扫描切分（参考 :234-291）─────────────────────────────────
	type rawSegment struct {
		content   string
		separator string
	}
	var segments []rawSegment

	var current strings.Builder
	for i, r := range runes {
		if !isSeparator(r) {
			current.WriteRune(r)
			continue
		}

		canSplit := true
		if insideQuote[i] {
			// 引号内部一律不作为分割点（包括换行）—— 参考 :244-246。
			canSplit = false
		}
		if canSplit && r != '\n' {
			// 换行符在引号外强制分割（参考 :248-250），不进这些判定。
			// 其余分隔符检查三条「不要切」：
			//   a) 左右是冒号（:253-262）
			if i > 0 && isColonChar(runes[i-1]) {
				canSplit = false
			}
			if i < lenText-1 && isColonChar(runes[i+1]) {
				canSplit = false
			}
			//   b) 空格两侧是 dash（:265-270）
			//   c) 空格左右都是字母或数字（:272-276）
			if canSplit && r == ' ' && i > 0 && i < lenText-1 {
				prev, next := runes[i-1], runes[i+1]
				if isDashChar(prev) || isDashChar(next) {
					canSplit = false
				} else if isAlnumForSpace(prev) && isAlnumForSpace(next) {
					canSplit = false
				}
			}
		}

		if canSplit {
			if current.Len() > 0 {
				segments = append(segments, rawSegment{content: current.String(), separator: string(r)})
			} else if r == ' ' || r == '\n' {
				// 当前段为空但分隔符是空格/换行：也记一个空段保留分隔符（参考 :282-284）。
				segments = append(segments, rawSegment{content: "", separator: string(r)})
			}
			current.Reset()
		} else {
			// 不分割：分隔符并入当前段（参考 :286-288）。
			current.WriteRune(r)
		}
	}
	if current.Len() > 0 {
		segments = append(segments, rawSegment{content: current.String(), separator: ""})
	}

	// 过滤掉「内容和分隔符都为空」的段（参考 :297-298）。
	filtered := segments[:0]
	for _, s := range segments {
		if s.content != "" || s.separator != "" {
			filtered = append(filtered, s)
		}
	}
	segments = filtered
	if len(segments) == 0 {
		// 参考 :300-303：全被吃掉时退回原文。
		if text == "" {
			return nil
		}
		return []ReplySegment{{Text: text}}
	}

	// ── 5. 概率合并（参考 :305-336）──────────────────────────────────
	mergeProbability := 1.0 - splitStrength(lenText)

	type mergedSegment struct {
		content   string
		separator string
	}
	merged := make([]mergedSegment, 0, len(segments))
	for idx := 0; idx < len(segments); {
		currentContent := segments[idx].content
		currentSep := segments[idx].separator

		// 条件（参考 :322）：不是最后一段、当前段有内容、
		// 尾随分隔符不是换行（换行是强制切，不允许合并）、随机命中。
		if idx+1 < len(segments) &&
			currentContent != "" &&
			currentSep != sepNewline &&
			splitRandFloat() < mergeProbability {
			nextContent := segments[idx+1].content
			nextSep := segments[idx+1].separator
			if nextContent != "" {
				// 合并：(内容1 + 分隔符1 + 内容2, 分隔符2)
				merged = append(merged, mergedSegment{
					content:   currentContent + currentSep + nextContent,
					separator: nextSep,
				})
			} else {
				// 下一段内容为空，只保留当前内容与下一段的分隔符。
				merged = append(merged, mergedSegment{
					content:   currentContent,
					separator: nextSep,
				})
			}
			idx += 2 // 跳过已被合并的下一段
			continue
		}
		merged = append(merged, mergedSegment{content: currentContent, separator: currentSep})
		idx++
	}

	// ── 6. 规范化与过滤（参考 :338-349）─────────────────────────────
	out := make([]ReplySegment, 0, len(merged))
	for _, s := range merged {
		if s.content == "" {
			continue // 只保留有内容的段（:339）
		}
		if strings.TrimSpace(s.content) == "" {
			continue // 过滤纯空白（:342-344）
		}
		// `re.sub(r"[^\S\r\n]*[\r\n]+[^\S\r\n]*", " ", sentence).strip()`
		// 即：换行连同它两侧的空白压成一个空格，再 strip（:345-349）。
		normalized := normalizeNewlinesToSpace(s.content)
		if normalized == "" {
			continue
		}
		out = append(out, ReplySegment{Text: normalized, Separator: s.separator})
	}
	return out
}

// splitStrength 返回分割强度，逐字取自参考 utils.py:306-311。
func splitStrength(lenText int) float64 {
	if lenText < shortTextLen {
		return mergeStrengthShort
	}
	if lenText < mediumTextLen {
		return mergeStrengthMedium
	}
	return mergeStrengthLong
}

// markInsideQuote 标记每个字符下标是否位于**成对引号内部**。
//
// 逐行照抄参考 utils.py:215-232：
//   - 遇到引号字符开始/结束；
//   - 结束时要求「同类引号」，且英文单/双引号互相视为同类（:227）；
//   - 引号字符**自身**永远记为「不在内部」（`inside_quote[idx] = False`），
//     所以引号本身不是切点（它也不是分隔符），但紧随其后的分隔符在内部。
func markInsideQuote(runes []rune) []bool {
	inside := make([]bool, len(runes))
	inQuote := false
	var currentQuote rune
	for idx, r := range runes {
		if !isQuoteChar(r) {
			inside[idx] = inQuote
			continue
		}
		if !inQuote {
			inQuote = true
			currentQuote = r
			inside[idx] = false
			continue
		}
		// 只有遇到同一类引号才视为关闭；英文单双引号互相闭合。
		if r == currentQuote || (isAsciiQuote(r) && isAsciiQuote(currentQuote)) {
			inQuote = false
			currentQuote = 0
		}
		inside[idx] = false
	}
	return inside
}

// collapseNewlines 复现参考 :187 的 `re.sub(r"\n\s*\n+", "\n", text)`：
// 连续换行（中间可有空白）压成一个换行。
func collapseNewlines(text string) string {
	runes := []rune(text)
	var b strings.Builder
	for i := 0; i < len(runes); i++ {
		if runes[i] != '\n' {
			b.WriteRune(runes[i])
			continue
		}
		// 往后看：跳过空白，若下一个换行存在则把这一整串压成一个换行。
		j := i + 1
		for j < len(runes) && runes[j] != '\n' && isSpaceRune(runes[j]) {
			j++
		}
		if j < len(runes) && runes[j] == '\n' {
			b.WriteRune('\n')
			// 跳过中间的空白与后续换行。
			for j < len(runes) && (runes[j] == '\n' || isSpaceRune(runes[j])) {
				j++
			}
			// 回退一格，让 for 的 i++ 落到正确位置。
			i = j - 1
			continue
		}
		b.WriteRune('\n')
	}
	return b.String()
}

// normalizeNewlineSeparatorMix 复现参考 :189-190 的两条清理：
//
//	re.sub(r"\n\s*([，,。;\s])", r"\n\1", text)    # 换行后的空白删掉
//	re.sub(r"([，,。;\s])\s*\n", r"\1\n", text)    # 换行前的空白删掉
//
// 注意 `\s` 包含换行本身，所以 `\n\n` 之类也在覆盖范围内 ——
// 与前面的 collapseNewlines 叠加正是参考的写法。
func normalizeNewlineSeparatorMix(text string) string {
	runes := []rune(text)
	var b strings.Builder
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case r == '\n':
			// `\n\s*([，,。;\s])` → `\n\1`：换行后紧跟空白再接分隔符，删掉空白。
			j := i + 1
			for j < len(runes) && isSpaceRune(runes[j]) && runes[j] != '\n' {
				j++
			}
			if j > i+1 && j < len(runes) && isNewlineMixSeparator(runes[j]) {
				b.WriteRune('\n')
				i = j - 1
				continue
			}
			b.WriteRune('\n')
		case r == '，' || r == ',' || r == '。' || r == ';':
			// `([，,。;\s])\s*\n` → `\1\n`：分隔符后跟空白再接换行，删掉空白。
			b.WriteRune(r)
			j := i + 1
			for j < len(runes) && isSpaceRune(runes[j]) && runes[j] != '\n' {
				j++
			}
			if j > i+1 && j < len(runes) && runes[j] == '\n' {
				i = j - 1
			}
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// isNewlineMixSeparator 对应参考 :189 里的 `[，,。;\s]`（含空白）。
func isNewlineMixSeparator(r rune) bool {
	switch r {
	case '，', ',', '。', ';', ' ', '\t', '\r', '\n':
		return true
	}
	return false
}

// isSpaceRune 对应 Go 的 unicode.IsSpace 精简版（只认常见空白）。
func isSpaceRune(r rune) bool {
	switch r {
	case ' ', '\t', '\r', '\n', '\v', '\f':
		return true
	}
	return false
}

// normalizeNewlinesToSpace 复现参考 :348 的
// `re.sub(r"[^\S\r\n]*[\r\n]+[^\S\r\n]*", " ", sentence).strip()`：
// 连续的换行（连同两侧空白）压成一个空格，然后 strip。
func normalizeNewlinesToSpace(s string) string {
	runes := []rune(s)
	var b strings.Builder
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r != '\n' && r != '\r' {
			b.WriteRune(r)
			continue
		}
		// 走到换行：把前面已写入的尾部空白退掉（手写 Builder 不好回退，
		// 所以在这里用「先 trim 尾部」的方式处理）。
		head := strings.TrimRight(b.String(), " \t")
		b.Reset()
		b.WriteString(head)
		// 跳过这一串换行与它们后面的空白。
		j := i
		for j < len(runes) && (runes[j] == '\n' || runes[j] == '\r' || runes[j] == ' ' || runes[j] == '\t') {
			j++
		}
		// 只有在后面还有内容时才需要补一个空格（末尾换行直接丢掉）。
		if j < len(runes) {
			b.WriteRune(' ')
		}
		i = j - 1
	}
	return strings.TrimSpace(b.String())
}

// stripBracketContent 剥离「括号内含中文」的内容。
//
// 参考 utils.py:451-457 用 lookahead 正则 `[(\[（](?=.*[一-鿿]).*?[)\]）]`。
// RE2 无 lookahead，这里用「括号内必须含汉字」的等价正则逐段删除。
func stripBracketContent(text string) string {
	// 反复删到稳定：删掉外层之后内层括号才可能配对。
	// 参考的 `.*?` 是跨括号惰性匹配，一次 sub 在该场景下已足够；
	// 循环只是为了让「删除后新形成的括号」也能被处理，最多几次。
	for i := 0; i < 8; i++ {
		cleaned := bracketContentPattern.ReplaceAllString(text, "")
		if cleaned == text {
			return cleaned
		}
		text = cleaned
	}
	return text
}

// westernRatio 对应参考 utils.py:669-686 的 get_western_ratio：
// 只统计 isalnum 的字符，算其中英文字母的占比；没有字母数字时返回 0.0。
func westernRatio(paragraph string) float64 {
	alnum := 0
	western := 0
	for _, r := range paragraph {
		if !isAlnumRune(r) {
			continue
		}
		alnum++
		if isEnglishLetter(r) {
			western++
		}
	}
	if alnum == 0 {
		return 0.0
	}
	return float64(western) / float64(alnum)
}

// isAlnumRune 近似 Python 的 str.isalnum()：
// 字母与数字（含非 ASCII 字母数字，如汉字、全角数字）。
func isAlnumRune(r rune) bool {
	if r >= '0' && r <= '9' {
		return true
	}
	if isEnglishLetter(r) {
		return true
	}
	// 非 ASCII：汉字、假名、全角数字等都算 alnum。
	if r < 0x80 {
		return false
	}
	return !isSpaceRune(r) && !isPunctOnly(r)
}

// isPunctOnly 判断是否为纯标点（用于 isAlnumRune 排除）。
func isPunctOnly(r rune) bool {
	switch r {
	case '，', '。', ',', '.', ';', ':', '：', '；', '！', '!', '？', '?',
		'、', '…', '—', '-', '“', '”', '\'', '"', '‘', '’', '「', '」',
		'『', '』', '（', '）', '(', ')', '【', '】', '[', ']', '《', '》',
		'~', '～', '·':
		return true
	}
	return false
}

// randomDefaultReply 对应参考 utils.py:418-429 的 _get_random_default_reply。
func randomDefaultReply(nickname string) string {
	replies := defaultReplies(nickname)
	return replies[int(splitRandFloat()*float64(len(replies)))%len(replies)]
}

// splitRandFloat 是分割用的随机源，可替换以便测试复现。
//
// 默认走 math/rand 的全局源。**不用 rand.New(rand.NewSource(...)) 每调一次建新源**：
// 那样同一纳秒内的多次调用会给出同一序列，概率合并就退化成固定切法。
var splitRandFloat = rand.Float64

// SetSplitRand 替换分割随机源，返回恢复函数。
//
// 测试用法（固定「永远不合并」或「永远合并」）：
//
//	defer SetSplitRand(func() float64 { return 0.99 })()
//
// 传 nil 恢复默认。**不要在并发路径上调用**：这是包级变量。
func SetSplitRand(f func() float64) func() {
	old := splitRandFloat
	if f == nil {
		splitRandFloat = rand.Float64
	} else {
		splitRandFloat = f
	}
	return func() { splitRandFloat = old }
}

// protectKaomoji 把颜文字替换成等长占位符，返回替换后的文本与还原表。
func protectKaomoji(s string, enabled bool) (string, []string) {
	if !enabled {
		return s, nil
	}

	var originals []string
	out := kaomojiPattern.ReplaceAllStringFunc(s, func(m string) string {
		idx := len(originals)
		originals = append(originals, m)
		return tokenFor(idx)
	})
	return out, originals
}

// tokenFor 生成第 idx 个占位符。
//
// 长度固定为 6 个 rune（\x01 四位数字 \x02），足够覆盖到 9999 个颜文字。
// 用固定长度是为了让长度计算保持稳定。
func tokenFor(idx int) string {
	digits := "0123456789"
	d0 := digits[idx%10]
	d1 := digits[(idx/10)%10]
	d2 := digits[(idx/100)%10]
	d3 := digits[(idx/1000)%10]
	return string([]rune{protectOpen, rune(d0), rune(d1), rune(d2), rune(d3), protectClose})
}

// restoreKaomoji 把占位符换回原颜文字。
func restoreKaomoji(s string, originals []string) string {
	if len(originals) == 0 {
		return s
	}
	runes := []rune(s)
	var b strings.Builder

	for i := 0; i < len(runes); {
		if runes[i] == protectOpen && i+5 < len(runes) && runes[i+5] == protectClose {
			digits := string(runes[i+1 : i+5])
			idx := 0
			for _, d := range digits {
				idx = idx*10 + int(d-'0')
			}
			if idx < len(originals) {
				b.WriteString(originals[idx])
				i += 6
				continue
			}
		}
		b.WriteRune(runes[i])
		i++
	}
	return b.String()
}