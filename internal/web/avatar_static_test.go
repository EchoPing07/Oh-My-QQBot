package web

// 前端头像渲染的静态守门。
//
// 为什么用源码字符串而不是浏览器：这类退化（图片头像做不出来、
// 或者做出来但没人传 src）不报任何错，只能在浏览器里肉眼看出来。
// 与 static_test.go 的 TestStaticMessageRendersAvatarAndBubble 同一思路，
// 但那条只守「有头像这个元素」，不守「头像能是图片」。

import (
	"strings"
	"testing"
)

// TestStaticAvatarRendersImage 守 renderAvatar 真的能显示图片。
//
// 改之前它只有「名字首字 + 六档配色」一种形态，avatar 数据从来没有
// 真正被用上 —— 后端把头像 URL 透出来了，前端也没人读，等于白做。
func TestStaticAvatarRendersImage(t *testing.T) {
	js := readStatic(t, "app.js")

	// renderAvatar 必须接受第三个参数（头像地址）。
	if !strings.Contains(js, "function renderAvatar(name, isBot, src)") {
		t.Errorf("renderAvatar 应当接收头像地址参数（第三位 src），实际签名不是这样")
	}
	// 有地址时要造 <img class="avatar-img">。
	if !strings.Contains(js, "class: 'avatar-img'") {
		t.Error("app.js 里没有 avatar-img 的图片头像形态")
	}
	// 图片加载失败要退回首字，不能留一个空方块。
	if !strings.Contains(js, "box.textContent = msgInitial(name)") {
		t.Error("图片加载失败时应把首字补回去，否则头像位是个空方块")
	}
}

// TestStaticMessagePassesAvatarToRenderer 守「没人传 src」这个断点。
//
// 这是最容易漏的一环：renderAvatar 支持了图片，但调用点仍然只传两个参数，
// 于是头像永远是首字 —— 代码看起来完整，数据永远到不了。
func TestStaticMessagePassesAvatarToRenderer(t *testing.T) {
	js := readStatic(t, "app.js")

	// 会话页与对话页两个调用点都要把 m.avatar 传进去。
	if !strings.Contains(js, "renderAvatar(who, isSelf, m.avatar)") {
		t.Error("会话页的消息渲染没有把 m.avatar 传给 renderAvatar，" +
			"头像永远是首字（后端透出的 avatar 字段没人读）")
	}
	if !strings.Contains(js, "renderAvatar(name, m.is_self, m.avatar)") {
		t.Error("对话页的消息渲染没有把 m.avatar 传给 renderAvatar")
	}
}

// TestStaticAvatarImageStyle 守图片头像的样式真的定义了。
//
// 没有 object-fit: cover 时，非正方形头像会被拉伸变形；
// 没有 width/height: 100% 时图片会溢出 28px 的圆角框。
func TestStaticAvatarImageStyle(t *testing.T) {
	css := readStatic(t, "style.css")

	if !strings.Contains(css, ".avatar-img {") {
		t.Fatal("style.css 里缺少 .avatar-img 规则")
	}
	block := extractCSSBlock(css, ".avatar-img {")
	if block == "" {
		t.Fatal("解析 .avatar-img 规则块失败")
	}
	for _, want := range []string{"object-fit: cover", "width: 100%", "height: 100%"} {
		if !strings.Contains(block, want) {
			t.Errorf(".avatar-img 缺少 %s：头像会变形或溢出", want)
		}
	}
}
