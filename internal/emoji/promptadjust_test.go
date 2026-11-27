package emoji

import (
	"strings"
	"testing"
)

// TestAdjustPromptForInputReplacesCollageSentence 守 §3.45：
// 不抽帧时提示词里「GIF 由抽帧拼接」那句必须被换掉。
//
// 不修的后果不是报错，而是「标签质量莫名变差」：模型会去找几张并不存在的
// 帧，把精力花在描述「这张拼图有几个画面」上。
func TestAdjustPromptForInputReplacesCollageSentence(t *testing.T) {
	rendered := "输入类型：GIF\n" + gifCollageSentence + "\n请提取标签。"

	got := adjustPromptForInput(rendered, false)

	if strings.Contains(got, "由动态图中抽取的不同帧横向拼接而成") {
		t.Errorf("拼图的描述没有被替换掉：%q", got)
	}
	if !strings.Contains(got, gifSingleFrameSentence) {
		t.Errorf("没有替换成真实描述：%q", got)
	}
	// 其余部分必须原样保留：只换那一句，不动提示词的其它内容。
	if !strings.HasPrefix(got, "输入类型：GIF\n") {
		t.Errorf("句首被改动了：%q", got)
	}
	if !strings.HasSuffix(got, "\n请提取标签。") {
		t.Errorf("句尾被改动了：%q", got)
	}
}

// TestAdjustPromptForInputKeepsOriginalWhenCollaged 守「将来真的做抽帧时不必改逻辑」。
func TestAdjustPromptForInputKeepsOriginalWhenCollaged(t *testing.T) {
	rendered := "输入类型：GIF\n" + gifCollageSentence
	if got := adjustPromptForInput(rendered, true); got != rendered {
		t.Errorf("抽帧拼图时不该改动提示词，实际 = %q", got)
	}
}

// TestAdjustPromptForInputIsNoopWhenSentenceMissing 守「用户在 WebUI 里删了那句也不出错」。
//
// 这是必须的：提示词是可编辑的。如果用户把那句删掉（或改成别的措辞），
// strings.Replace 找不到就原样返回，不能凭空多出一条描述。
func TestAdjustPromptForInputIsNoopWhenSentenceMissing(t *testing.T) {
	custom := "输入类型：{image_type}\n自定义的提示词，没有那句拼图描述。"
	if got := adjustPromptForInput(custom, false); got != custom {
		t.Errorf("不该改动自定义提示词，实际 = %q", got)
	}
}

// TestGifCollageSentenceMatchesEmbeddedPrompt 守常量与真实提示词文件同步。
//
// 这段替换的字面量必须与 internal/prompt/embedded/zh-CN/emoji_content_analysis.prompt
// 里那句话**逐字相同**，否则 strings.Replace 静默失效、替换永远不发生，
// 而界面上完全看不出来（提示词还是原样发出去）。
// 谁改了提示词文件，这条测试就会红。
func TestGifCollageSentenceMatchesEmbeddedPrompt(t *testing.T) {
	tmpl := promptTemplate(promptNameAnalysis)
	if !strings.Contains(tmpl, gifCollageSentence) {
		t.Fatalf("提示词模板里找不到 gifCollageSentence 的原文。\n"+
			"模板内容：%q\n"+
			"期望包含：%q\n"+
			"（提示词改了就要同步 promptadjust.go 的常量，否则替换静默失效）",
			tmpl, gifCollageSentence)
	}
}
