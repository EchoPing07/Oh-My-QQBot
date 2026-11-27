package emoji

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestNormalizeEmojiTagsKeepsChineseIntact 是本文件最重要的一条回归测试。
//
// 修的是 AGENTS 第 21 条那个老坑的翻版：原实现按**字节** `text[:120]` 截断，
// 中文一个字三字节，切在中间就产出非法 UTF-8。坏字节会：
//  1. 写进 emojis.description；
//  2. 被 tokenize 切进 emoji_fts 的索引；
//  3. 之后被 attach_emoji 检索出来拼进提示词。
//
// 全链路没有任何一处会报错，界面上只看到一堆替换字符（）。
func TestNormalizeEmojiTagsKeepsChineseIntact(t *testing.T) {
	// 20 个三字中文标签，逗号分隔，总长远超原来的 120 字节上限。
	tags := []string{
		"非常开心", "有点难过", "爆笑不止", "无语凝噎", "满脸问号",
		"震惊到呆", "委屈巴巴", "得意洋洋", "撒娇卖萌", "理直气壮",
		"生无可恋", "尴尬不已", "跃跃欲试", "昏昏欲睡", "精神百倍",
		"怒火中烧", "偷着乐呵", "假装淡定", "强行捧场", "只想躺平",
	}
	raw := strings.Join(tags, "，") // 中文逗号，与参考的正则字符类一致

	got := NormalizeEmojiTags(raw)
	if len(got) != len(tags) {
		t.Fatalf("标签数 = %d，期望 %d（参考不截断数量）", len(got), len(tags))
	}

	for i, tag := range got {
		if !utf8.ValidString(tag) {
			t.Errorf("第 %d 个标签不是合法 UTF-8：%q", i+1, tag)
		}
		if tag != tags[i] {
			t.Errorf("第 %d 个标签 = %q，期望 %q", i+1, tag, tags[i])
		}
	}

	// join 之后整体也必须是合法 UTF-8（入库的就是这一串）。
	joined := JoinEmojiTags(got)
	if !utf8.ValidString(joined) {
		t.Errorf("join 结果不是合法 UTF-8：%q", joined)
	}
	if strings.Count(joined, ",") != len(tags)-1 {
		t.Errorf("join 分隔符数不对：%q", joined)
	}
}

// TestNormalizeEmojiTagsMatchesReferenceSeparators 逐个覆盖参考的字符类
// `[,，、;；\r\n\t]+`（emoji_manager.py:148）。
func TestNormalizeEmojiTagsMatchesReferenceSeparators(t *testing.T) {
	// 模型可能用任意一种分隔符，也可能混用 + 多连。
	raw := "开心,大笑，嘲讽;无语；震惊、委屈\r\n硬撑\t躺平"
	want := []string{"开心", "大笑", "嘲讽", "无语", "震惊", "委屈", "硬撑", "躺平"}

	got := NormalizeEmojiTags(raw)
	if len(got) != len(want) {
		t.Fatalf("标签数 = %d，期望 %d；实际 %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 个标签 = %q，期望 %q", i+1, got[i], want[i])
		}
	}
}

// TestNormalizeEmojiTagsDedupesCaseInsensitively 覆盖参考的「按小写去重、保留首次原始大小写」。
func TestNormalizeEmojiTagsDedupesCaseInsensitively(t *testing.T) {
	got := NormalizeEmojiTags("LOL,lol,LoL,开心")
	want := []string{"LOL", "开心"}

	if len(got) != len(want) {
		t.Fatalf("标签数 = %d，期望 %d；实际 %v", len(got), len(want), got)
	}
	if got[0] != "LOL" {
		t.Errorf("首条 = %q，期望保留首次出现的原始大小写 LOL", got[0])
	}
}

// TestNormalizeEmojiTagsDropsEmpty 覆盖「全是分隔符/空白时返回空」。
//
// 参考在标签为空时**拒绝注册**（build_emoji_description 的
// "视觉模型返回空标签，跳过注册"），所以这个返回值必须能被调用方可靠识别。
func TestNormalizeEmojiTagsDropsEmpty(t *testing.T) {
	cases := []string{"", "   ", ",,,，；;", "\r\n\t", " ， 、 "}
	for _, in := range cases {
		if got := NormalizeEmojiTags(in); len(got) != 0 {
			t.Errorf("NormalizeEmojiTags(%q) = %v，期望空", in, got)
		}
	}
}

// TestNormalizeEmojiTagsNoLengthTruncation 明确守「参考没有长度截断」这条。
//
// 一个单条超长标签（模型偶尔会长篇大论）必须**完整保留** ——
// 参考只靠提示词「最多 5 个标签」约束，代码里没有任何数值上限。
// 如果将来有人想加截断，请先读 tags.go 文件头的说明。
func TestNormalizeEmojiTagsNoLengthTruncation(t *testing.T) {
	long := strings.Repeat("表", 200) // 600 字节
	got := NormalizeEmojiTags(long)

	if len(got) != 1 {
		t.Fatalf("标签数 = %d，期望 1", len(got))
	}
	if got[0] != long {
		t.Errorf("长标签被改动了：长度 %d，期望 %d", len([]rune(got[0])), len([]rune(long)))
	}
	if !utf8.ValidString(got[0]) {
		t.Error("长标签不是合法 UTF-8")
	}
}

// TestJoinEmojiTagsUsesASCIIComma 守入库格式与参考一致（英文逗号）。
//
// splitTags（select.go）按中文和英文逗号都能切，但入库格式必须和参考一样，
// 否则 WebUI 上看到的描述与参考实例对不上。
func TestJoinEmojiTagsUsesASCIIComma(t *testing.T) {
	if got := JoinEmojiTags([]string{"开心", "大笑"}); got != "开心,大笑" {
		t.Errorf("JoinEmojiTags = %q，期望 %q", got, "开心,大笑")
	}
	if got := JoinEmojiTags(nil); got != "" {
		t.Errorf("空列表应得空串，实际 %q", got)
	}
}
