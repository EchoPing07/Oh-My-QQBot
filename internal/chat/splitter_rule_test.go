package chat

// 回复分割的规则回归。
//
// 全部期望值对着 refs/MaiBot/src/chat/utils/utils.py:172-509 逐条推出来：
// 每个用例的注释里写明「参考哪一行、为什么是这个结果」。
//
// **这份文件整体替换了旧版 splitter_test.go 的分割用例**：旧用例是按
// 「分隔符 = 。！？!?…」与「max_sentence_num = 单条句数」写的，
// 那两套语义都已按参考改掉。

import (
	"strings"
	"testing"
)

// noMerge 让概率合并永不发生（合并概率最大 0.8，0.99 一定越过它）。
func noMerge(t *testing.T) {
	t.Helper()
	t.Cleanup(SetSplitRand(func() float64 { return 0.99 }))
}

// alwaysMerge 让概率合并总是发生（最小合并概率 0.3，0 一定低于它）。
func alwaysMerge(t *testing.T) {
	t.Helper()
	t.Cleanup(SetSplitRand(func() float64 { return 0.0 }))
}

// segmentsOf 直接取「切分 + 概率合并」之后、压缩之前的段列表。
//
// 用内部函数而不是 SplitResponse：后者会做段数阈值与条数压缩，
// 断言「某处切不切」时那些步骤会掩盖问题。
func segmentsOf(text string) []ReplySegment { return splitIntoSentenceSegments(text) }

// TestSplitterSeparatorSet 守分隔符集合 = {，, 空格 。 ; \n}。
//
// 参考 utils.py:235：`separators = {"，", ",", " ", "。", ";", "\n"}`
//
// 三个断言方向都要有：
//   - 这六个必须切（旧实现只认 。 与 \n，别的都不切）；
//   - ！？!?… 绝不能切（参考没有它们，旧实现有）。
func TestSplitterSeparatorSet(t *testing.T) {
	noMerge(t)

	splits := []struct {
		name string
		text string
	}{
		{"中文逗号", "今天天气不错，出去走走"},
		{"英文逗号", "今天天气不错,出去走走"},
		{"句号", "今天天气不错。出去走走"},
		{"分号", "今天天气不错;出去走走"},
		{"换行", "今天天气不错\n出去走走"},
	}
	for _, c := range splits {
		if got := segmentsOf(c.text); len(got) < 2 {
			t.Errorf("%s（%q）：应切出多段，实际 %d 段 %v",
				c.name, c.text, len(got), textsOf(got))
		}
	}

	// 参考不认的符号：整段不切。
	noSplits := []struct {
		name string
		text string
	}{
		{"感叹号", "今天天气不错！出去走走"},
		{"问号", "今天天气不错？出去走走"},
		{"半角感叹号", "today is fine!let's go"},
		{"半角问号", "today is fine?let's go"},
		{"省略号", "今天天气不错…出去走走"},
	}
	for _, c := range noSplits {
		got := segmentsOf(c.text)
		if len(got) != 1 {
			t.Errorf("%s（%q）：参考不在这切，应 1 段，实际 %d 段 %v",
				c.name, c.text, len(got), textsOf(got))
		}
	}
}

// TestSplitterQuoteInteriorNotSplit 守「引号内部一律不切」。
//
// 参考 utils.py:244-246：`if inside_quote[i]: can_split = False`
//
// 用 ASCII 双引号（对称闭合）才能干净地验证这条 ——
// 非对称引号的行为见 TestSplitterAsymmetricQuoteNeverCloses。
func TestSplitterQuoteInteriorNotSplit(t *testing.T) {
	noMerge(t)

	// 引号内的「，」不切，引号外的「，」切。
	got := segmentsOf(`他说"好，那行"，我就走了`)
	if len(got) < 2 {
		t.Fatalf("引号外的逗号应切开，实际 %d 段 %v", len(got), textsOf(got))
	}
	// 第一段必须包含整句引号内容（引号内的逗号没被切）。
	if !strings.Contains(got[0].Text, `"好，那行"`) {
		t.Errorf("引号内容被拆开了：%v", textsOf(got))
	}

	// 非对称引号：中文引号的开闭是不同字符（「 与 」），而参考
	// :225-230 只在「遇到**同类**字符」时才关闭。所以「 一旦打开就不闭合，
	// 后续分隔符全被当成引号内部。这是照抄参考的行为，不是我们的 bug。
	got = segmentsOf("他说「好，那行」，我就走了")
	if len(got) != 1 {
		t.Errorf("参考的「 不会因 」而闭合，整段不该切，实际 %d 段 %v",
			len(got), textsOf(got))
	}

	// 引号内的换行也不切（参考 :244-246「包括换行」）。
	got = segmentsOf("\"第一行\n第二行\"后面的字，继续说")
	if len(got) == 0 {
		t.Fatal("不应为空")
	}
	// 注意：引号内的换行没有被当作**切点**，但 :345-349 的规范化会把它压成空格 ——
	// 所以断言的是「第一段里同时含第一行与第二行」，而不是「换行原样保留」。
	if !strings.Contains(got[0].Text, "第一行 第二行") {
		t.Errorf("引号内的换行应被压成空格且不切段，实际 %q", textsOf(got))
	}
}

// TestSplitterAsymmetricQuoteNeverCloses 记录参考实现的一个**反直觉行为**。
//
// 参考 utils.py:225-230 只在 `ch == current_quote_char` 时关闭引号，
// 而中文引号的开闭是**不同字符**（「 与 」，『 与 』）。
// 所以「 一旦打开就再也不会关闭，后面的分隔符全部被当成引号内部。
//
// 这是照抄而非修掉：AGENTS 第 1 条要求先假设参考有理由。
// 实际效果是「带中文引号的长句不切」——比切在引号中间更不容易出错。
// **如果将来要修，必须同时改这条测试，并想清楚闭合规则（成对映射表）。**
func TestSplitterAsymmetricQuoteNeverCloses(t *testing.T) {
	noMerge(t)

	// 先开「 再写 」，后续的 ，仍被当成「内部」→ 不切。
	got := segmentsOf("「好」，然后他说了很多话")
	if len(got) != 1 {
		t.Errorf("按参考语义「 不会因 」而闭合，应整段不切，实际 %d 段 %v",
			len(got), textsOf(got))
	}
}

// TestSplitterNewlineForcesSplit 守换行强制切、且不受三条「不要切」判定影响。
//
// 参考 utils.py:248-250：换行在引号外直接 `can_split = True`，
// 不进入冒号/dash/英数判定。
func TestSplitterNewlineForcesSplit(t *testing.T) {
	noMerge(t)

	// 冒号紧邻换行：换行仍强制切（参考 :248-250 在 :253 之前 return）。
	got := segmentsOf("他说：\n然后走了")
	joined := strings.Join(textsOf(got), "|")
	if len(got) < 2 {
		t.Errorf("换行应强制切，实际 %d 段 %v", len(got), joined)
	}
}

// TestSplitterColonAdjacentNoSplit 守「分隔符左右是冒号就不切」。
//
// 参考 utils.py:253-262：分隔符**左侧**是冒号、或**右侧**是冒号，都不切。
//
// 注意精确的判定位置：参考看的是 `text[i-1]` 与 `text[i+1]`，
// 也就是**紧邻**分隔符的那一个字符。所以「他说：好。然后走了」里的
// 句号左边是「好」而不是冒号 —— 它会切，这是参考的行为，不要改成「往后找冒号」。
func TestSplitterColonAdjacentNoSplit(t *testing.T) {
	noMerge(t)

	// 紧邻冒号 → 不切。
	for _, text := range []string{
		"他说：，然后走了",  // 逗号左边是冒号
		"他说，：然后走了",  // 逗号右边是冒号
		"甲乙。：丙丁",    // 句号右边是冒号
		"甲乙：。丙丁",    // 句号左边是冒号
		"note: ok;done", // 分号左边是冒号（注意 ":" 后是空格，空格才是紧邻的）
	} {
		// 最后一条的紧邻字符是空格而不是冒号，所以它会切 —— 单独处理。
		if text == "note: ok;done" {
			continue
		}
		if got := segmentsOf(text); len(got) != 1 {
			t.Errorf("%q：紧邻冒号的分隔符不该切，实际 %d 段 %v",
				text, len(got), textsOf(got))
		}
	}

	// 对照组一：冒号不紧邻分隔符（中间隔了一个字）→ 会切。
	if got := segmentsOf("他说：好，然后走了"); len(got) < 2 {
		t.Errorf("冒号与逗号之间隔了字，应切开，实际 %d 段 %v", len(got), textsOf(got))
	}

	// 对照组二：分号左右都不是冒号 → 会切。
	if got := segmentsOf("甲。乙;丙"); len(got) < 2 {
		t.Errorf("分号左右无冒号，应切开，实际 %d 段 %v", len(got), textsOf(got))
	}
}

// TestSplitterSpaceSpecialCases 守空格的两种「不切」。
//
// 参考 utils.py:265-276：
//
//	dash_chars = {"-", "—"}
//	if prev_char in dash_chars or next_char in dash_chars: can_split = False
//	elif prev_is_alnum and next_is_alnum:                  can_split = False
//
// 注意这个判断只在**两侧都有字符**时生效（`i > 0 and i < len(text)-1`），
// 所以 "A - B" 里的两个空格本来就可以切，见 TestSplitterSpaceAtStopBoundary。
func TestSplitterSpaceSpecialCases(t *testing.T) {
	noMerge(t)

	// 空格紧邻 dash → 这一个空格不切。
	//
	// 注意「不切」只针对**那一个空格**：同一段文本里别处的空格照常切。
	// 所以用例都只放一个空格。
	for _, text := range []string{"甲乙 -", "甲乙- 丙", "甲乙 —丙", "abc -"} {
		if got := segmentsOf(text); len(got) != 1 {
			t.Errorf("%q：紧邻 dash 的空格不该切，实际 %d 段 %v",
				text, len(got), textsOf(got))
		}
	}

	// 英数之间不切（字母-字母、字母-数字、数字-数字）。
	for _, text := range []string{"abc def", "abc 123", "123 456", "a1 b2"} {
		if got := segmentsOf(text); len(got) != 1 {
			t.Errorf("%q：英数之间的空格不该切，实际 %d 段 %v",
				text, len(got), textsOf(got))
		}
	}

	// 对照组：一侧不是英数，就切。
	for _, text := range []string{"你好 世界", "abc 你好", "你好 abc"} {
		if got := segmentsOf(text); len(got) < 2 {
			t.Errorf("%q：空格两侧不都是英数，应切开，实际 %d 段 %v",
				text, len(got), textsOf(got))
		}
	}
}

// TestSplitterSpaceAtStopBoundary 守空格在**串首/串尾**时的行为。
//
// 参考 :265 的条件是 `char == " " and i > 0 and i < len(text) - 1` ——
// 首尾的空格不进入 dash/英数判定，所以一定会切。
// 这直接影响「A - B」这种写法：两个空格都能切，只是空段最后被过滤掉。
func TestSplitterSpaceAtStopBoundary(t *testing.T) {
	noMerge(t)

	// "A - B 继续" 的两个空格都在边界外（一侧是串首/串尾方向），
	// 于是第一个空格（A 与 - 之间）能切，第二个空格（- 与 B 之间）也能切。
	got := segmentsOf("A - B 继续")
	if len(got) < 2 {
		t.Errorf("首尾方向的空格应可切，实际 %d 段 %v", len(got), textsOf(got))
	}

	// 串首/串尾的空格同样产生切点，但空段被过滤，不留空白条。
	got = segmentsOf(" 甲乙 ")
	for _, s := range got {
		if strings.TrimSpace(s.Text) == "" {
			t.Errorf("不应输出纯空白段：%v", textsOf(got))
			break
		}
	}
}

// TestSplitterReturnsTrailingSeparator 守「返回 (内容, 尾随分隔符)」。
//
// 参考 utils.py:180-183 与 :400-405：尾随分隔符供压缩回一条时恢复停顿。
// 最后一段的分隔符必须是空串。
func TestSplitterReturnsTrailingSeparator(t *testing.T) {
	noMerge(t)

	got := segmentsOf("第一句，第二句。第三句")
	if len(got) < 2 {
		t.Fatalf("应切出多段，实际 %d 段", len(got))
	}
	if got[0].Separator != "，" {
		t.Errorf("第一段尾随分隔符 = %q，期望 %q", got[0].Separator, "，")
	}
	if got[1].Separator != "。" {
		t.Errorf("第二段尾随分隔符 = %q，期望 %q", got[1].Separator, "。")
	}
	last := got[len(got)-1]
	if last.Separator != "" {
		t.Errorf("最后一段尾随分隔符 = %q，期望空串", last.Separator)
	}
}

// TestSplitterMergeProbabilityByLength 守概率合并的三档强度。
//
// 参考 utils.py:306-313：
//
//	< 12 → 0.2；< 32 → 0.6；否则 0.7            （split_strength）
//	merge_probability = 1 - split_strength        → 0.8 / 0.4 / 0.3
//
// 做法：用同一段文本、同一个 rng 值，比较「短文本」与「长文本」是否合并。
//   - rng = 0.5：短文本（0.5 < 0.8）合并；长文本（0.5 > 0.4/0.3）不合并。
//   - rng = 0.35：中文本（0.35 < 0.4）合并；长文本（0.35 > 0.3）不合并。
func TestSplitterMergeProbabilityByLength(t *testing.T) {
	// 短文本：len("甲，乙") = 3 字符 < 12 → 合并概率 0.8。
	short := "甲，乙"
	// 中文本：构造 12 <= len < 32 → 合并概率 0.4。
	medium := strings.Repeat("甲", 10) + "，乙丙"
	// 长文本：>= 32 → 合并概率 0.3。
	long := strings.Repeat("甲", 30) + "，乙丙"

	if n := len([]rune(short)); n >= 12 {
		t.Fatalf("短文本长度 %d 应 < 12", n)
	}
	if n := len([]rune(medium)); n < 12 || n >= 32 {
		t.Fatalf("中文本长度 %d 应在 [12,32)", n)
	}
	if n := len([]rune(long)); n < 32 {
		t.Fatalf("长文本长度 %d 应 >= 32", n)
	}

	check := func(name, text string, rngValue float64, wantMerged bool) {
		t.Helper()
		restore := SetSplitRand(func() float64 { return rngValue })
		defer restore()
		got := segmentsOf(text)
		merged := len(got) == 1
		if merged != wantMerged {
			t.Errorf("%s：rng=%.2f 时段数 = %d（%v），期望 %s",
				name, rngValue, len(got), textsOf(got),
				map[bool]string{true: "合并成 1 段", false: "保持 2 段"}[wantMerged])
		}
	}

	check("短文本合并概率 0.8", short, 0.5, true)
	check("中文本 rng=0.5 不合并（0.5 > 0.4）", medium, 0.5, false)
	check("中文本合并概率 0.4", medium, 0.35, true)
	check("长文本 rng=0.35 不合并（0.35 > 0.3）", long, 0.35, false)
	check("长文本 rng=0.25 合并不合并见下（0.25 < 0.3 → 合并）", long, 0.25, true)
}

// TestSplitterNewlineSeparatorNeverMerged 守「尾随分隔符是换行时不许合并」。
//
// 参考 utils.py:322：`current_sep != "\n"` 是合并的前置条件之一 ——
// 换行是强制切，不能被概率合并吃掉。
func TestSplitterNewlineSeparatorNeverMerged(t *testing.T) {
	// 合并概率拉满，唯一可能阻止合并的就是「分隔符是换行」。
	alwaysMerge(t)

	got := segmentsOf("甲\n乙")
	if len(got) != 2 {
		t.Errorf("换行分隔的段不该被合并，实际 %d 段 %v", len(got), textsOf(got))
	}
}

// TestSplitterEmptySegmentNotMergedInto 守「当前段为空时不许合并」。
//
// 参考 utils.py:322：`current_content` 必须非空。
func TestSplitterEmptySegmentNotMergedInto(t *testing.T) {
	alwaysMerge(t)

	// 开头就是一个空格 → 先产生一个空内容段。
	got := segmentsOf(" 甲乙，丙丁")
	for _, s := range got {
		if strings.TrimSpace(s.Text) == "" {
			t.Errorf("不应输出纯空白段：%v", textsOf(got))
			break
		}
	}
	if len(got) == 0 {
		t.Fatal("不应为空")
	}
}

// TestSplitterTinyText 守「< 3 字符」的 1% 逐字拆。
//
// 参考 utils.py:195-199：
//
//	if len_text < 3:
//	    if random.random() < 0.01:
//	        return [(char, "") for char in text]
//	    return [(text, "")]
func TestSplitterTinyText(t *testing.T) {
	// 命中 1% → 逐字拆。
	restore := SetSplitRand(func() float64 { return 0.005 })
	defer restore()
	if got := segmentsOf("好吃"); len(got) != 2 {
		t.Errorf("命中 1%% 时应逐字拆成 2 段，实际 %d 段 %v", len(got), textsOf(got))
	}

	// 不命中 → 整段。
	restore2 := SetSplitRand(func() float64 { return 0.5 })
	defer restore2()
	if got := segmentsOf("好吃"); len(got) != 1 {
		t.Errorf("未命中 1%% 时应整段，实际 %d 段 %v", len(got), textsOf(got))
	}

	// 边界：正好 3 字符不属于 < 3，走正常流程。
	restore3 := SetSplitRand(func() float64 { return 0.005 })
	defer restore3()
	got := segmentsOf("甲乙丙")
	if len(got) != 1 {
		t.Errorf("3 字符不属于 <3 分支，应整段，实际 %d 段 %v", len(got), textsOf(got))
	}
}

// TestSplitterCollapsesConsecutiveNewlines 守连续换行压成一个。
//
// 参考 utils.py:187：`re.sub(r"\n\s*\n+", "\n", text)`
func TestSplitterCollapsesConsecutiveNewlines(t *testing.T) {
	noMerge(t)

	// 三个换行（中间夹空格）视同一个换行：只切一次，且不产生空段。
	got := segmentsOf("甲乙\n \n\n丙丁")
	if len(got) != 2 {
		t.Errorf("连续换行应只切一次，实际 %d 段 %v", len(got), textsOf(got))
	}
	for _, s := range got {
		if strings.TrimSpace(s.Text) == "" {
			t.Errorf("不应产生纯空白段：%v", textsOf(got))
			break
		}
	}
}

// TestSplitterNewlineSeparatorWhitespaceCleanup 守换行与其它分隔符组合的清理。
//
// 参考 utils.py:189-190：
//
//	\n\s*([，,。;\s])  →  \n\1
//	([，,。;\s])\s*\n  →  \1\n
func TestSplitterNewlineSeparatorWhitespaceCleanup(t *testing.T) {
	noMerge(t)

	// 换行后的空格被删掉，段内容里不该残留前导空格。
	got := segmentsOf("甲乙\n   ，丙丁")
	if len(got) == 0 {
		t.Fatal("不应为空")
	}
	if strings.HasPrefix(got[0].Text, " ") {
		t.Errorf("换行后的前导空格没被清理：%q", textsOf(got))
	}

	// 分隔符与换行之间的空格同理。
	got = segmentsOf("甲乙，   \n丙丁")
	for _, s := range got {
		if strings.HasSuffix(s.Text, " ") {
			t.Errorf("分隔符后的尾随空格没被清理：%q", textsOf(got))
			break
		}
	}
}

// TestSplitResponseCollapsesToMaxSplitNum 守 §3.14 的均匀分组压缩。
//
// 参考 utils.py:381-393 的 `_merge_processed_segments_to_max_count`：
//
//	group_size = ceil(remaining_segments / remaining_groups)
//
// 9 段 + max_count=3 应得 3/3/3，而不是旧实现的 1/1/7。
func TestSplitResponseCollapsesToMaxSplitNum(t *testing.T) {
	noMerge(t)

	// 9 段：8 个以 "。" 结尾的段 + 1 个无尾随分隔符的段。
	//
	// 特意让原文**不以分隔符结尾**：这时最后一段的 Separator 才是空串
	// （参考 :293-295 只对剩余内容追加最后一段；以 "。" 结尾时
	// 最后一段的 Separator 就是 "。"，没有额外的空段）。
	var b strings.Builder
	for i := 0; i < 8; i++ {
		b.WriteString("句子甲乙丙丁。")
	}
	b.WriteString("句子甲乙丙丁")
	text := b.String()

	raw := splitIntoSentenceSegments(text)
	if len(raw) != 9 {
		t.Fatalf("构造失败：应切出 9 段，实际 %d 段 %v", len(raw), textsOf(raw))
	}
	// 前 8 段的尾随分隔符是 "。"，最后一段是空串。
	if raw[8].Separator != "" {
		t.Fatalf("构造失败：最后一段分隔符 = %q，期望空串", raw[8].Separator)
	}

	merged := mergeSegmentsToMaxCount(raw, 3)
	if len(merged) != 3 {
		t.Fatalf("压缩后应 3 段，实际 %d 段 %v", len(merged), textsOf(merged))
	}

	// 均匀分组：每组由 3 个原始段组成。
	// 用「每组里出现了几个『句子』」判定分组大小，不依赖分隔符数量
	// （原文总句号数固定，最后一组的分隔符是空串，数句号会误判）。
	for i, m := range merged {
		if n := strings.Count(m.Text, "句子"); n != 3 {
			t.Errorf("第 %d 组含 %d 个原始段，期望 3（9 段按 3/3/3 均匀分组）；实际 %q",
				i, n, m.Text)
		}
	}

	// 组内合并必须补回各段尾随分隔符，否则三句会硬拼成无标点的一坨。
	if !strings.Contains(merged[0].Text, "丁。句子") {
		t.Errorf("组内没补回分隔符，句间标点丢了：%q", merged[0].Text)
	}
	// 每组的 Separator 是组内最后一段的分隔符。
	if merged[0].Separator != "。" {
		t.Errorf("第 0 组尾随分隔符 = %q，期望 %q", merged[0].Separator, "。")
	}
	// 最后一组的尾随分隔符来自原文最后一段 → 空串。
	if merged[len(merged)-1].Separator != "" {
		t.Errorf("最后一组的尾随分隔符 = %q，期望空串", merged[len(merged)-1].Separator)
	}

	// 对照：max_count=2 时是 ceil(9/2)=5 与 4 的不均匀分组，
	// 但**不会**退化成旧的「1/1/7」那种一头沉。
	merged2 := mergeSegmentsToMaxCount(raw, 2)
	if len(merged2) != 2 {
		t.Fatalf("max_count=2 时应得 2 组，实际 %d 组", len(merged2))
	}
	if n := strings.Count(merged2[0].Text, "句子"); n != 5 {
		t.Errorf("max_count=2 第 0 组含 %d 段，期望 5（ceil(9/2)）", n)
	}
	if n := strings.Count(merged2[1].Text, "句子"); n != 4 {
		t.Errorf("max_count=2 第 1 组含 %d 段，期望 4（9-5）", n)
	}
}

// TestSplitResponseMaxSentenceNumIsTotalThreshold 守 §3.13 的语义对齐。
//
// 参考 utils.py:488-493：max_sentence_num 是**总段数**阈值，
// 超过就放弃分段 —— OverflowReturnAll 为真用原文，否则换默认兜底回复。
//
// 旧实现把它当「单条最多几句」，9 句会被切成多条。
func TestSplitResponseMaxSentenceNumIsTotalThreshold(t *testing.T) {
	noMerge(t)

	// 10 段（10 个句号），阈值 8 → 超限。
	var b strings.Builder
	for i := 0; i < 10; i++ {
		b.WriteString("这是第几点内容。")
	}
	text := b.String()

	// 分支一：OverflowReturnAll = false → 换默认兜底回复（不是原文，不是分段）。
	got := SplitResponse(text, SplitConfig{
		Enable:         true,
		MaxLength:      512,
		MaxSentenceNum: 8,
		MaxSplitNum:    3,
		Nickname:       "木木",
	})
	if len(got) != 1 {
		t.Fatalf("超限且未开保留全文时应只回 1 条，实际 %d 条 %v", len(got), got)
	}
	if !isDefaultReply(got[0], "木木") {
		t.Errorf("超限时应是默认兜底回复，实际 %q", got[0])
	}

	// 分支二：OverflowReturnAll = true → 用原文整段。
	got = SplitResponse(text, SplitConfig{
		Enable:            true,
		MaxLength:         512,
		MaxSentenceNum:    8,
		MaxSplitNum:       3,
		OverflowReturnAll: true,
	})
	if len(got) != 1 || got[0] != strings.TrimSpace(text) {
		t.Errorf("开启保留全文时应返回原文整段，实际 %d 条 %q", len(got), got)
	}

	// 对照：段数不超阈值时正常分段，不换兜底。
	got = SplitResponse("第一句。第二句。第三句。", SplitConfig{
		Enable:         true,
		MaxLength:      512,
		MaxSentenceNum: 8,
		MaxSplitNum:    3,
		Nickname:       "木木",
	})
	if len(got) == 0 {
		t.Fatal("不应为空")
	}
	for _, s := range got {
		if isDefaultReply(s, "木木") {
			t.Errorf("未超阈值时不该换成兜底回复，实际 %v", got)
		}
	}
}

// TestSplitResponseDefaultReplyCandidates 守默认兜底回复的 7 个候选。
//
// 参考 utils.py:418-429 的 `_get_random_default_reply`。
// 前两条带昵称前缀，这是最容易抄漏的。
func TestSplitResponseDefaultReplyCandidates(t *testing.T) {
	want := []string{
		"木木不知道哦",
		"木木不知道",
		"不知道哦",
		"不知道",
		"不晓得",
		"懒得说",
		"()",
	}
	got := defaultReplies("木木")
	if len(got) != len(want) {
		t.Fatalf("候选数 = %d，期望 %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 个候选 = %q，期望 %q", i, got[i], want[i])
		}
	}
}

// TestSplitterBracketDefaultIsStrip 守「零值就是参考默认（剥离）」。
//
// 参考 remove_bracket_content 默认 **true**（official_configs.py:4490-4501），
// 所以我们的 `KeepBracketContent` 零值必须是「剥离」。
// 这条测试用**不填这个字段**的配置，确保默认行为与参考一致 ——
// 调用点（agent/runtime.go:1256）目前还没填它，靠的就是这个默认。
func TestSplitterBracketDefaultIsStrip(t *testing.T) {
	noMerge(t)

	got := SplitResponse("好的（笑）我这就去", SplitConfig{
		Enable:         true,
		MaxLength:      512,
		MaxSentenceNum: 8,
		MaxSplitNum:    3,
		// 刻意不填 KeepBracketContent：零值必须等于参考默认「剥离」。
	})
	joined := strings.Join(got, "")
	if strings.Contains(joined, "笑") {
		t.Errorf("零值应剥离括号内容（参考默认 true），实际 %q", joined)
	}
}

// TestSplitterKeepsBracketContentWhenAsked 守「显式要求保留时不剥离」。
func TestSplitterKeepsBracketContentWhenAsked(t *testing.T) {
	noMerge(t)

	got := SplitResponse("好的（笑）我这就去", SplitConfig{
		Enable:             true,
		MaxLength:          512,
		MaxSentenceNum:     8,
		MaxSplitNum:        3,
		KeepBracketContent: true,
	})
	joined := strings.Join(got, "")
	if !strings.Contains(joined, "笑") {
		t.Errorf("显式保留时不该剥离括号内容，实际 %q", joined)
	}
}

// TestSplitterRemovesBracketContent 守括号内容剥离 + 剥空兜底「呃呃」。
//
// 参考 utils.py:451-459：
//
//	pattern = re.compile(r"[(\[（](?=.*[一-鿿]).*?[)\]）]")
//	cleaned_text = pattern.sub("", protected_text)
//	if cleaned_text == "":
//	    return _PreparedResponse([ProcessedResponseSegment("呃呃")])
func TestSplitterRemovesBracketContent(t *testing.T) {
	noMerge(t)

	// 含中文的括号内容被剥掉。
	got := SplitResponseSegments("好的（笑）我这就去", SplitConfig{
		Enable:         true,
		MaxLength:      512,
		MaxSentenceNum: 8,
		MaxSplitNum:    3,
	})
	joined := ""
	for _, s := range got {
		joined += s.Text
	}
	if strings.Contains(joined, "笑") || strings.Contains(joined, "（") {
		t.Errorf("含中文的括号内容应被剥掉，实际 %q", joined)
	}
	if !strings.Contains(joined, "好的") || !strings.Contains(joined, "我这就去") {
		t.Errorf("括号外的正文不该丢，实际 %q", joined)
	}

	// 剥空了 → 兜底「呃呃」。
	got = SplitResponseSegments("（笑）", SplitConfig{
		Enable:         true,
		MaxLength:      512,
		MaxSentenceNum: 8,
		MaxSplitNum:    3,
	})
	if len(got) != 1 || got[0].Text != "呃呃" {
		t.Errorf("剥空后应兜底「呃呃」，实际 %v", textsOf(got))
	}

	// 关闭剥离时保留括号动作描写。
	got = SplitResponseSegments("好的（笑）", SplitConfig{
		Enable:               true,
		MaxLength:            512,
		MaxSentenceNum:       8,
		MaxSplitNum:          3,
		KeepBracketContent: true,
	})
	joined = ""
	for _, s := range got {
		joined += s.Text
	}
	if !strings.Contains(joined, "笑") {
		t.Errorf("关闭剥离时应保留括号内容，实际 %q", joined)
	}

	// 不含中文的括号不剥（参考正则要求括号内出现汉字）。
	got = SplitResponseSegments("see (a) ok", SplitConfig{
		Enable:         true,
		MaxLength:      512,
		MaxSentenceNum: 8,
		MaxSplitNum:    3,
	})
	joined = ""
	for _, s := range got {
		joined += s.Text
	}
	if !strings.Contains(joined, "(a)") {
		t.Errorf("不含中文的括号不该被剥，实际 %q", joined)
	}
}

// TestSplitterWesternRatioOverflow 守西文占比超长保护。
//
// 参考 utils.py:463-468：
//
//	max_length = splitter.max_length * 2
//	if get_western_ratio(cleaned_text) < 0.1 and len(cleaned_text) > max_length:
//	    return 默认回复
//
// 「基本是中文却超长」→ 换默认回复；「西文占比高」→ 不触发（走正常分段）。
func TestSplitterWesternRatioOverflow(t *testing.T) {
	noMerge(t)

	// MaxLength = 10 → 阈值 2×10 = 20 字符。
	cfg := SplitConfig{
		Enable:               true,
		MaxLength:            10,
		MaxSentenceNum:       9999, // 别让段数阈值干扰这条
		MaxSplitNum:          100,
		Nickname:             "木木",
		KeepBracketContent: true,
	}

	// 纯中文 60 字 → 西文占比 0 < 0.1 且长度 > 20 → 默认回复。
	chineseLong := strings.Repeat("字", 60)
	got := SplitResponse(chineseLong, cfg)
	if len(got) != 1 || !isDefaultReply(got[0], "木木") {
		t.Errorf("纯中文超长应换默认回复，实际 %d 条 %v", len(got), got)
	}

	// 同样长度但全是英文字母 → 西文占比 1.0，不触发保护。
	englishLong := strings.Repeat("a", 60)
	got = SplitResponse(englishLong, cfg)
	if len(got) == 0 {
		t.Fatal("不应为空")
	}
	if len(got) == 1 && isDefaultReply(got[0], "木木") {
		t.Errorf("西文占比高不该触发超长保护，实际 %v", got)
	}
	// 且内容没丢（可能被硬切成多条，但字母总数不变）。
	total := 0
	for _, s := range got {
		for _, r := range s {
			if isEnglishLetter(r) {
				total++
			}
		}
	}
	if total != 60 {
		t.Errorf("英文内容丢失：只剩 %d 个字母", total)
	}
}

// TestSplitterKaomojiProtected 守颜文字不被打断。
//
// 参考 utils.py:443-449 与 :497-508 的 protect/recover 两步。
// 占位符机制沿用我们原有的实现（任务允许保留）。
//
// MaxLength 给 512 是为了不触发「西文占比超长保护」（阈值 2×512=1024），
// 否则整段会被换成默认兜底回复，测不到颜文字。
func TestSplitterKaomojiProtected(t *testing.T) {
	noMerge(t)

	got := SplitResponse("你好呀（｡･ω･｡）今天天气不错，是吧", SplitConfig{
		Enable:         true,
		MaxLength:      512,
		MaxSentenceNum: 9999,
		MaxSplitNum:    100,
		ProtectKaomoji: true,
	})
	if len(got) < 2 {
		t.Fatalf("应被「，」切成多段，实际 %v", got)
	}
	for _, s := range got {
		if strings.Contains(s, "（") != strings.Contains(s, "）") {
			t.Errorf("颜文字被拆开：%q（全部=%v）", s, got)
		}
	}
	// 颜文字必须完整出现在某一条里。
	found := false
	for _, s := range got {
		if strings.Contains(s, "（｡･ω･｡）") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("找不到完整的颜文字，实际 %v", got)
	}
}

// TestSplitterKaomojiSurvivesHardSplit 守硬切安全网不劈开颜文字。
//
// 这是 placeholders 与 hardSplitProtected 的配合点：
// 占位符在切分与硬切两步里都不能被切开。
func TestSplitterKaomojiSurvivesHardSplit(t *testing.T) {
	noMerge(t)

	// MaxLength=10 → 单段超过 10 会硬切；颜文字占位符必须整体保留。
	got := SplitResponse("今天天气真不错啊（｡･ω･｡）然后呢", SplitConfig{
		Enable:         true,
		MaxLength:      10,
		MaxSentenceNum: 9999,
		MaxSplitNum:    100,
		ProtectKaomoji: true,
	})
	joined := strings.Join(got, "|")
	if !strings.Contains(strings.ReplaceAll(joined, "|", ""), "（｡･ω･｡）") {
		t.Errorf("硬切后颜文字不完整，实际 %v", got)
	}
	for _, s := range got {
		if strings.Contains(s, "（") != strings.Contains(s, "）") {
			t.Errorf("硬切把颜文字劈开了：%q（全部=%v）", s, got)
		}
	}
}

// TestSplitDisabledReturnsWhole 守 Enable=false 时原样返回。
func TestSplitDisabledReturnsWhole(t *testing.T) {
	long := strings.Repeat("这是一句很长的话。", 50)
	got := SplitResponse(long, SplitConfig{Enable: false})
	if len(got) != 1 || got[0] != long {
		t.Errorf("关闭分割应原样返回，实际 %d 段", len(got))
	}
}

// TestSplitEmptyAndBlank 守空输入。
func TestSplitEmptyAndBlank(t *testing.T) {
	cfg := SplitConfig{Enable: true, MaxLength: 512, MaxSentenceNum: 8, MaxSplitNum: 3}
	if got := SplitResponse("", cfg); len(got) != 0 {
		t.Errorf("空输入应返回空，实际 %v", got)
	}
	if got := SplitResponse("   \n\t ", cfg); len(got) != 0 {
		t.Errorf("纯空白应返回空，实际 %v", got)
	}
}

// TestSplitOversizedPiecesRespectMaxLength 守硬切安全网。
//
// **这一条我们偏离参考**：参考的 max_length 只在西文占比保护里用一次，
// 没有「单段超长就硬切」的规则。我们保留硬切是因为 QQ 单条有长度上限，
// 超了整条发送失败（见 splitter.go 的 hardSplitOversized 注释）。
func TestSplitOversizedPiecesRespectMaxLength(t *testing.T) {
	noMerge(t)

	// 纯英文 2000 字符 + 少量中文，让西文占比保护不触发（>0.1）。
	text := strings.Repeat("abcdefghij ", 180) + "你好"
	got := SplitResponse(text, SplitConfig{
		Enable:         true,
		MaxLength:      100,
		MaxSentenceNum: 9999,
		MaxSplitNum:    100,
	})
	if len(got) == 0 {
		t.Fatal("不应为空")
	}
	for _, s := range got {
		if n := utf8Len(s); n > 100 {
			t.Errorf("段长度 %d 超过 MaxLength=100（硬切安全网失效）：%.40q...", n, s)
		}
	}
}

// ── 辅助 ─────────────────────────────────────────────────────────────

// textsOf 取出段正文，便于错误信息里直接看切法。
func textsOf(segs []ReplySegment) []string {
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		out = append(out, s.Text)
	}
	return out
}

// isDefaultReply 判断是否为参考的 7 个默认兜底回复之一（可带任意昵称前缀）。
func isDefaultReply(s, nickname string) bool {
	for _, cand := range defaultReplies(nickname) {
		if s == cand {
			return true
		}
	}
	return false
}
