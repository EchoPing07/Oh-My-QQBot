package agent

// 「清理括号内容」这个配置的接线回归。
//
// 只在参数映射这一层能测：配置字段叫 RemoveBracketContent（默认 true = 剥离，
// 与参考 official_configs.py:4490 同名同义），而 chat.SplitConfig 用的是
// KeepBracketContent（零值必须表示「保留」，否则解构体漏填一项就会
// 静默变成剥离）。两者之间隔着唯一一次取反 ——
// 取反写漏、或者接错字段，症状都是「界面上能开关、行为一点不变」，
// 而 tools/cfgaudit 查不出来（那个字段确实被读取了）。

import (
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
)

// TestSplitConfigFromInvertsBracketFlag 守取反方向。
//
// 成对断言：只测一边的话，「恒 false」或「恒 true」的实现也能通过。
func TestSplitConfigFromInvertsBracketFlag(t *testing.T) {
	cfg := config.Default()

	cfg.Response.RemoveBracketContent = true
	if got := splitConfigFrom(cfg); got.KeepBracketContent {
		t.Error("remove_bracket_content=true 时 KeepBracketContent 必须是 false（要剥离）")
	}

	cfg.Response.RemoveBracketContent = false
	if got := splitConfigFrom(cfg); !got.KeepBracketContent {
		t.Error("remove_bracket_content=false 时 KeepBracketContent 必须是 true（要保留）")
	}
}

// TestSplitConfigFromCarriesNickname 守兜底回复的昵称来源。
//
// 不传的话参考候选项会退化成无主语的「不知道哦」，
// 与参考 utils.py:418-429 取 bot.nickname 的行为不符。
func TestSplitConfigFromCarriesNickname(t *testing.T) {
	cfg := config.Default()
	cfg.Bot.Nickname = "木木"
	if got := splitConfigFrom(cfg); got.Nickname != "木木" {
		t.Errorf("Nickname = %q，期望 木木", got.Nickname)
	}
}

// TestSplitConfigFromCarriesAllFields 守「字段逐个搬全」。
//
// 这类映射函数的典型失误是漏搬一项，而漏搬的默认值恰好能用 ——
// 表现是「这个配置项改了没反应」，同样躲过 cfgaudit。
func TestSplitConfigFromCarriesAllFields(t *testing.T) {
	cfg := config.Default()
	cfg.Response.EnableSplit = true
	cfg.Response.MaxLength = 123
	cfg.Response.MaxSentenceNum = 7
	cfg.Response.MaxSplitNum = 5
	cfg.Response.ProtectKaomoji = true
	cfg.Response.OverflowReturnAll = true

	got := splitConfigFrom(cfg)
	if got.Enable != true || !got.ProtectKaomoji || !got.OverflowReturnAll {
		t.Errorf("布尔字段没搬全：%+v", got)
	}
	if got.MaxLength != 123 || got.MaxSentenceNum != 7 || got.MaxSplitNum != 5 {
		t.Errorf("数值字段没搬全：%+v", got)
	}
}