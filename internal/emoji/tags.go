package emoji

// 本文件是表情包标签的规范化。
//
// 逐字照抄 refs/MaiBot/src/emoji_system/emoji_manager.py:143-168
// `_normalize_emoji_tag_text`：
//
//	parts = re.split(r"[,，、;；\r\n\t]+", raw_values.strip())
//	normalized_tags = [part.strip() for part in parts if part.strip()]
//	# 再按小写去重，保序
//
// 以及 :1025-1033 `build_emoji_description` 的收尾：
//
//	normalized_emotions = _normalize_emoji_tag_text(normalized_description)
//	if not normalized_emotions: 拒绝注册
//	target_emoji.description = ",".join(normalized_emotions)
//
// **参考没有任何长度截断**：标签数量靠提示词「最多 5 个」约束，
// 长度靠分隔符切分自然收敛。
//
// 我们原来的实现（emoji/manager.go:231-233）是 `text[:120]` 按**字节**切。
// 这是 AGENTS 第 21 条那个老坑的翻版：中文一个字三字节，切在中间会产出
// 非法 UTF-8 —— 坏字节进 emojis.description、进 emoji_fts 的分词索引，
// 再经由 attach_emoji 检索时被读出来，界面上是一堆替换字符。
// 现在改成照抄参考的切分逻辑，并顺带把「只取第一行」也去掉：
// 参考的切分正则里本来就含 `\r\n\t`，多行输出会被切成多个标签，
// 这才是它对付「模型多输出一行解释」的方式，不是靠截首行。

import (
	"strings"
	"unicode"
)

// isEmojiTagSeparator 判断一个 rune 是否是参考切分正则里的分隔符。
//
// 对应正则 `[,，、;；\r\n\t]+` 的字符类。用 rune 判断而不是正则：
// 仓库不引第三方库，标准库 regexp 为这点小事编译一次正则不划算，
// 而且这里要保证「中文逗号、中文顿号、中文分号」都对上。
func isEmojiTagSeparator(r rune) bool {
	switch r {
	case ',', '，', '、', ';', '；', '\r', '\n', '\t':
		return true
	}
	return false
}

// NormalizeEmojiTags 把 VLM 输出切成规范化的标签列表。
//
// 返回空切片表示「一个有效标签都没有」——调用方按参考的做法拒收（见 describe）。
//
// 去重口径照抄参考：`lowered in seen` 即**按小写**去重，但保留首次出现的
// 原始大小写（"LOL" 与 "lol" 视为重复，留下先出现的那个）。
func NormalizeEmojiTags(raw string) []string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil
	}

	parts := strings.FieldsFunc(text, isEmojiTagSeparator)

	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		tag := strings.TrimSpace(part)
		if tag == "" {
			continue
		}
		// 参考只 strip，不去除内部空白。这里额外把标签内部的空白压成单空格：
		// 标签会进 FTS 索引与编辑距离打分，连续空白没有任何语义。
		// 这是**唯一**的规范化偏离，且不改变字符内容。
		tag = strings.Join(strings.FieldsFunc(tag, unicode.IsSpace), " ")
		if tag == "" {
			continue
		}
		lowered := strings.ToLower(tag)
		if _, dup := seen[lowered]; dup {
			continue
		}
		seen[lowered] = struct{}{}
		out = append(out, tag)
	}
	return out
}

// JoinEmojiTags 把标签列表拼成入库用的描述串（英文逗号分隔）。
//
// 对应参考 `target_emoji.description = ",".join(normalized_emotions)`。
func JoinEmojiTags(tags []string) string { return strings.Join(tags, ",") }
