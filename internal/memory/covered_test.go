package memory

import (
	"strings"
	"testing"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// TestFilterUncoveredDropsCoveredMessages 守 covered_until 增量过滤。
//
// 这是 §3.3 的核心：covered_until 以前只写不读，于是每轮都把
// 同一批已被裁切的消息从头总结一遍 —— 白花模型调用，而且新回想会
// 与旧回想内容重复（检索时同一条记忆出现两遍）。
func TestFilterUncoveredDropsCoveredMessages(t *testing.T) {
	msgs := []*domain.Message{
		msgWith(1000, "a", []domain.Segment{domain.Text("已总结1")}),
		msgWith(1001, "b", []domain.Segment{domain.Text("已总结2")}),
		msgWith(1002, "c", []domain.Segment{domain.Text("边界")}),
		msgWith(1003, "d", []domain.Segment{domain.Text("未总结1")}),
	}

	// 游标 1002：1000/1001 严格小于它 ⇒ 被剔掉；1002 与 1003 保留。
	got := filterUncovered(msgs, 1002)

	if len(got) != 2 {
		t.Fatalf("保留 %d 条，期望 2；实际 %v", len(got), userNames(got))
	}
	if !contains(userText(got[0]), "边界") || !contains(userText(got[1]), "未总结1") {
		t.Errorf("保留的消息不对: %v", userTexts(got))
	}
}

// TestFilterUncoveredKeepsBoundarySecond 明确守「同一秒的边界消息不丢」。
//
// 为什么用「严格小于」而不是「小于等于」：游标是 describeMessages 取批次
// 最大 ReceivedAt.Unix() 得到的，同一秒里可能还有更晚的消息没进那一批。
// 用「<=」会把它们永久排除 —— 那些消息永远进不了任何回想。
// 重复总结的代价是一次模型调用；漏掉消息的代价是永久丢失。
func TestFilterUncoveredKeepsBoundarySecond(t *testing.T) {
	msgs := []*domain.Message{
		msgWith(2000, "a", []domain.Segment{domain.Text("同一秒")}),
	}
	// 游标正好等于该消息的秒数 ⇒ 必须保留。
	if got := filterUncovered(msgs, 2000); len(got) != 1 {
		t.Errorf("游标等于消息时间戳时应保留该消息（避免永久漏掉），实际剔掉了")
	}
}

// TestFilterUncoveredNoCursor 守「游标为 0（从未摘要过）时全保留」。
func TestFilterUncoveredNoCursor(t *testing.T) {
	msgs := []*domain.Message{
		msgWith(1000, "a", []domain.Segment{domain.Text("x")}),
		msgWith(2000, "b", []domain.Segment{domain.Text("y")}),
	}
	for _, cursor := range []int64{0, -1} {
		if got := filterUncovered(msgs, cursor); len(got) != 2 {
			t.Errorf("游标 %d 时应全保留，实际 %d 条", cursor, len(got))
		}
	}
}

// TestFilterUncoveredHandlesNil 守 nil 元素被跳过、空输入不 panic。
func TestFilterUncoveredHandlesNil(t *testing.T) {
	if got := filterUncovered(nil, 100); got != nil {
		t.Errorf("nil 输入应返回 nil，实际 %v", got)
	}
	msgs := []*domain.Message{nil, msgWith(1000, "a", nil)}
	got := filterUncovered(msgs, 0)
	if len(got) != 2 {
		t.Errorf("游标 0 时不该过滤，实际 %d 条", len(got))
	}
	// 有游标时 nil 元素必须被丢掉（否则调用方遍历会崩）。
	got = filterUncovered(msgs, 1)
	for _, m := range got {
		if m == nil {
			t.Error("nil 元素没有被丢掉")
		}
	}
}

// TestSummarizeSkipsAlreadyCovered 是端到端版：
// 库里已有游标时，已经被覆盖的消息不会再触发一次摘要。
//
// 用假 LLM 计数：第二次 Summarize 传同一批消息，模型调用次数不该再涨。
func TestSummarizeSkipsAlreadyCovered(t *testing.T) {
	h := newSummaryHarness(t)
	msgs := makeMessages(t, 1000, h.minMessages)

	// 第一次：会生成回想。
	first, err := h.summarizer.Summarize(t.Context(), "sess-1", "group-1", msgs)
	if err != nil {
		t.Fatalf("首次摘要失败: %v", err)
	}
	if first == nil {
		t.Fatal("首次摘要应生成回想")
	}
	callsAfterFirst := h.calls()

	// 游标应该被写进去了。
	covered, err := h.summarizer.CoveredUntil(t.Context(), "sess-1")
	if err != nil {
		t.Fatalf("读游标失败: %v", err)
	}
	if covered <= 0 {
		t.Fatalf("游标没有推进: %d", covered)
	}

	// 第二次传同一批（同一时间戳）的消息：全部落在游标之前或等于，
	// 过滤后条数不足门槛 ⇒ 不该再调模型。
	second, err := h.summarizer.Summarize(t.Context(), "sess-1", "group-1", msgs)
	if err != nil {
		t.Fatalf("二次摘要失败: %v", err)
	}
	if second != nil {
		t.Errorf("已覆盖的消息不该再生成回想，实际生成了一条: %+v", second)
	}
	if got := h.calls(); got != callsAfterFirst {
		t.Errorf("二次摘要又调用了 %d 次模型（总 %d，首次后 %d）",
			got-callsAfterFirst, got, callsAfterFirst)
	}
}

// TestSummarizeIncludesNewMessagesAfterCursor 守「游标之后的**新**消息照常摘要」。
//
// 这是增量过滤不能过头的另一面：只挡老的，新消息必须能进去。
// 如果这条红了，说明过滤条件写成了「全丢」。
func TestSummarizeIncludesNewMessagesAfterCursor(t *testing.T) {
	h := newSummaryHarness(t)

	// 第一批：全部生成一次回想，推进游标。
	first := makeMessages(t, 1000, h.minMessages)
	if _, err := h.summarizer.Summarize(t.Context(), "sess-1", "g", first); err != nil {
		t.Fatalf("首次摘要失败: %v", err)
	}
	covered, _ := h.summarizer.CoveredUntil(t.Context(), "sess-1")

	// 第二批：时间戳全部晚于游标 + 1 秒。
	later := makeMessages(t, covered+1, h.minMessages)
	got, err := h.summarizer.Summarize(t.Context(), "sess-1", "g", later)
	if err != nil {
		t.Fatalf("二次摘要失败: %v", err)
	}
	if got == nil {
		t.Fatal("游标之后的新消息应该照常生成回想")
	}
	if got.SourceCount != h.minMessages {
		t.Errorf("SourceCount = %d，期望 %d（新消息全进）", got.SourceCount, h.minMessages)
	}
}

// TestCoveredUntilOnNilSummarizer 守「没传 store 时不 panic，返回 0」。
func TestCoveredUntilOnNilSummarizer(t *testing.T) {
	var s *Summarizer
	got, err := s.CoveredUntil(t.Context(), "sess")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got != 0 {
		t.Errorf("期望 0，实际 %d", got)
	}

	// 非 nil 但 store 为空（构造失败/测试桩）也不能崩。
	empty := &Summarizer{}
	got, err = empty.CoveredUntil(t.Context(), "sess")
	if err != nil || got != 0 {
		t.Errorf("store 为空时应返回 (0, nil)，实际 (%d, %v)", got, err)
	}
}

// TestCoveredUntilReturnsZeroForNewSession 守新会话游标为 0。
func TestCoveredUntilReturnsZeroForNewSession(t *testing.T) {
	h := newSummaryHarness(t)
	got, err := h.summarizer.CoveredUntil(t.Context(), "从未摘要过的会话")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got != 0 {
		t.Errorf("新会话游标 = %d，期望 0", got)
	}
}

// ============ 测试辅助 ============

// summaryHarness 是摘要测试的装配：真 SQLite + 假 LLM。
type summaryHarness struct {
	summarizer  *Summarizer
	minMessages int
	callsFn     func() int
}

func (h *summaryHarness) calls() int { return h.callsFn() }

// newSummaryHarness 装配一个「真库 + 假模型」的 Summarizer。
//
// 假模型固定返回一份合法摘要 JSON：摘要内容不重要，
// 重要的是「调用了几次」—— 增量过滤的断言全靠这个计数。
func newSummaryHarness(t *testing.T) *summaryHarness {
	t.Helper()

	db, cfg := openProfileTestDB(t)
	cfg.Memory.Enabled = true
	cfg.Memory.SummaryEnabled = true
	cfg.Memory.SummaryMinMessages = 3
	cfg.Memory.SummaryMaxInputChars = 16000

	srv, calls := newProfileServer(t, func() string {
		return `{"summary":"大家在聊具体内容","recall_cues":["聊了点具体内容"]}`
	})

	storeCfg := config.Wrap(cfg)
	summarizer := NewSummarizer(storeCfg, buildLLMClient(cfg, srv.URL), db, nil)
	return &summaryHarness{
		summarizer:  summarizer,
		minMessages: cfg.Memory.SummaryMinMessages,
		callsFn:     calls,
	}
}

// userNames / userText / userTexts 是断言辅助。
func userNames(msgs []*domain.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.UserName)
	}
	return out
}

func userText(m *domain.Message) string {
	if m == nil {
		return ""
	}
	var b strings.Builder
	for _, seg := range m.Segments {
		b.WriteString(seg.Text)
	}
	if b.Len() == 0 {
		return m.PlainText
	}
	return b.String()
}

func userTexts(msgs []*domain.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, userText(m))
	}
	return out
}

// makeMessages 造一批时间连续、内容有信息量的消息。
func makeMessages(t *testing.T, startUnix int64, n int) []*domain.Message {
	t.Helper()
	out := make([]*domain.Message, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, &domain.Message{
			ID:         "m-" + itoa(startUnix) + "-" + itoa(int64(i)),
			UserID:     "u-" + itoa(int64(i%3)),
			UserName:   "用户" + itoa(int64(i%3)),
			Segments:   []domain.Segment{domain.Text("第" + itoa(int64(i)) + "条消息，聊了点具体内容")},
			ReceivedAt: time.Unix(startUnix+int64(i), 0),
		})
	}
	return out
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
