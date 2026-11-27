package emoji

// 本文件修掉「提示词描述与实际输入不符」这个欺骗模型的问题。
//
// 参考实现（emoji_manager.py:1035-1050 `analyze_emoji_image`）在打标签前
// 统一走 `ImageUtils.gif_2_static_image` 抽帧拼图，然后把**拼图**发给 VLM。
// 提示词里那句「输入类型为 GIF 时，图片由动态图中抽取的不同帧横向拼接而成」
// 描述的就是这个拼图（emoji_content_analysis.prompt）。
//
// 我们不做抽帧（不做图像处理，见 AGENTS 第三节的既定决策），发的是**原图**。
// 于是一个 GIF 请求里同时存在三件互相矛盾的事：
//
//	image_type = "GIF"                       ← 告诉模型这是动图
//	提示词："GIF 时图片由不同帧横向拼接而成"   ← 但它看到的不是拼图
//	实际输入：整张动图（多数 VLM 只看首帧）    ← 与提示词描述不符
//
// 后果不是报错，而是「标签质量莫名变差」：模型会去找那几张并不存在的帧，
// 把精力花在描述「这张拼图有几个画面」上。
//
// 修法：不改提示词文件（internal/prompt 不在本次改动范围），
// 在**运行时渲染之后**把那段描述替换掉。这样用户在 WebUI 里怎么改
// 提示词都不会受这次改动影响，我们只是保证发出去的那句话是真的。

import "strings"

// gifCollageSentence 是提示词里描述「GIF 抽帧拼图」的那句原话。
//
// 逐字摘自 internal/prompt/embedded/zh-CN/emoji_content_analysis.prompt
// 第二行（与 refs/MaiBot/prompts/zh-CN/main/media/emoji_content_analysis.prompt
// 完全一致）：
//
//	这是一个表情包图片。输入类型为 GIF 时，图片由动态图中抽取的不同帧横向拼接而成；输入类型为 STATIC 时，图片为单张静态图。
//
// TODO(config): 待接线 —— 若将来真的实现了抽帧拼图，这个替换要一并撤掉。
const gifCollageSentence = "这是一个表情包图片。输入类型为 GIF 时，图片由动态图中抽取的不同帧横向拼接而成；输入类型为 STATIC 时，图片为单张静态图。"

// gifSingleFrameSentence 是替换后的真实描述。
//
// 用词与 `image_type = "GIF"` 保持一致，明确告诉模型「你看到的可能是首帧」，
// 让它对「另一个画面里发生了什么」保持沉默，而不是凭空编。
const gifSingleFrameSentence = "这是一个表情包图片。输入类型为 GIF 时，图片为动态图（这里只提供整张动图，多数情况下可见其首帧，无法看到后续帧）；输入类型为 STATIC 时，图片为单张静态图。"

// adjustPromptForInput 按「实际送进 VLM 的输入形态」修正渲染好的提示词。
//
// gifFramesCollaged 表示「输入是抽帧拼图」。我们永远传 false ——
// 因为本实现不做抽帧（见文件头）。参数保留成显式的 bool 而不是常量，
// 是为了让调用点上的语义写在代码里：将来接抽帧时改一个实参，
// 而不是回头猜这段替换为什么存在。
func adjustPromptForInput(rendered string, gifFramesCollaged bool) string {
	if gifFramesCollaged {
		return rendered
	}
	// 只在原文真的含有那句时才替换：用户可能已经在 WebUI 里把它删掉了，
	// 那时替换是空操作（Replace 找不到就原样返回），不会多出一句话。
	return strings.Replace(rendered, gifCollageSentence, gifSingleFrameSentence, 1)
}
