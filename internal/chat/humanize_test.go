package chat

// 打字延迟的数值回归：逐个数字对照参考实现。
//
// 参考：refs/MaiBot/src/chat/utils/utils.py:557-607 的 calculate_typing_time。
// 旧实现是自创公式（50ms/字 中英不分、线性缩放、200ms 下限、6s 上限），
// 本文件的期望值全部来自参考公式，一个都不能改。

import (
	"strings"
	"testing"
	"time"
)

// approxMs 把时长换成毫秒并允许 1ms 误差。
//
// 用 time.Duration(float64(seconds) * float64(time.Second)) 会产生浮点截断
// （0.3*3+0.3 = 1.2000000000000002 之类），所以不能做整数相等比较。
func approxMs(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func assertTypingMs(t *testing.T, name, text string, cfg TypingConfig, wantMs float64) {
	t.Helper()
	got := approxMs(CalculateTypingTime(text, cfg))
	if diff := got - wantMs; diff > 1 || diff < -1 {
		t.Errorf("%s：CalculateTypingTime(%q) = %.2fms，期望 %.2fms", name, text, got, wantMs)
	}
}

// TestTypingTimeMatchesReference 逐点核对参考公式（typing_speed = 1）。
//
// 期望值推导（参考 :581-597）：
//
//	"好"        单汉字特例 → 0.3*3+0.3           = 1.2 s
//	"你好"      2 汉字      → 2*0.3              = 0.6 s
//	"hello"     5 非中文    → 5*0.15             = 0.75 s
//	"你好世界"  4 汉字      → 4*0.3              = 1.2 s
//	"嗯"        单汉字特例                        = 1.2 s
//	"好?"       2 字符(1汉字1非) → 0.3+0.15      = 0.45 s
//	"hi"        2 非中文    → 2*0.15             = 0.3 s
//	"a"         1 非中文    → 0.15               = 0.15 s
//	""          0 字符      → 0                  = 0 s
func TestTypingTimeMatchesReference(t *testing.T) {
	cfg := TypingConfig{Speed: 1, Enabled: true}

	cases := []struct {
		text   string
		wantMs float64
	}{
		{"好", 1200},
		{"嗯", 1200},   // 单汉字特例与具体哪个字无关
		{"你好", 600},  // 2*0.3
		{"hello", 750}, // 5*0.15
		{"你好世界", 1200},
		{"好?", 450}, // 0.3 + 0.15
		{"hi", 300},  // 2*0.15
		{"a", 150},   // 0.15
		{"", 0},
	}
	for _, c := range cases {
		assertTypingMs(t, "speed=1", c.text, cfg, c.wantMs)
	}
}

// TestTypingTimeSingleChineseSpecialCase 守单汉字特例的两个边界。
//
// 参考 :584 的条件是**三个**同时成立：
//
//	not (is_emoji or is_image) and chinese_chars == 1 and len(input_string.strip()) == 1
//
// 任何一条不成立就走普通公式。三个「不成立」都要有断言，
// 否则把条件写成 `chinese_chars == 1` 也能过测试。
func TestTypingTimeSingleChineseSpecialCase(t *testing.T) {
	cfg := TypingConfig{Speed: 1, Enabled: true}

	// 成立：整串 trim 后正好 1 个字符、且是中文。
	assertTypingMs(t, "单汉字", "好", cfg, 1200)
	// 前后带空白，trim 后仍是 1 个字符 → 仍走特例。
	assertTypingMs(t, "单汉字带空白", "  好  ", cfg, 1200)

	// 不成立一：中文 1 个但整串不止 1 个字符 → 普通公式 0.3+0.15。
	assertTypingMs(t, "汉字加英文", "好a", cfg, 450)

	// 不成立二：整串 1 个字符但不是中文 → 普通公式 0.15。
	assertTypingMs(t, "单英文", "a", cfg, 150)

	// 不成立三：is_emoji / is_image 时不走特例（即使文本是单汉字）。
	assertTypingMs(t, "单汉字但标成表情",
		"好", TypingConfig{Speed: 1, Enabled: true, IsEmoji: true}, 1000)
	assertTypingMs(t, "单汉字但标成图片",
		"好", TypingConfig{Speed: 1, Enabled: true, IsImage: true}, 1000)
}

// TestTypingTimeSingleChineseIgnoresSpeed 守「单汉字特例在乘 typing_speed 之前 return」。
//
// 这是最容易「顺手修掉」的一处：看起来像是参考实现的疏漏，
// 但 :585 的 return 确实在 :594 读 typing_speed 之前。
// 按参考照抄，1.2 秒与 speed 无关。
//
// TODO(config): 若将来确认这是参考的 bug 要改，这条测试要一起改 ——
// 但改之前先想清楚：现在「调快打字速度」在单字回复上本来就不生效，
// 用户感知是「回一个字都一样慢」。
func TestTypingTimeSingleChineseIgnoresSpeed(t *testing.T) {
	for _, speed := range []float64{0.5, 1, 1.5, 2} {
		assertTypingMs(t, "单汉字特例不乘速度", "好",
			TypingConfig{Speed: speed, Enabled: true}, 1200)
	}
}

// TestTypingTimeSpeedMultiplies 验证「总额 × typing_speed」（参考 :597 是**乘法**）。
//
// 旧实现是线性插值 `0.25+speed*1.125`：speed=1 时得 1.375 倍，
// 也就是「默认档比参考慢 37.5%」。这条测试就是抓那个。
func TestTypingTimeSpeedMultiplies(t *testing.T) {
	text := "你好" // 基准 0.6 s

	cases := []struct {
		speed  float64
		wantMs float64
	}{
		{0.5, 300}, // 0.6*0.5
		{1, 600},   // 0.6*1
		{1.5, 900}, // 0.6*1.5
		{2, 1200},  // 0.6*2
	}
	for _, c := range cases {
		assertTypingMs(t, "乘法而非插值", text,
			TypingConfig{Speed: c.speed, Enabled: true}, c.wantMs)
	}

	// 100 汉字 × speed=2 = 30*2 = 60 秒。参考没有上限，这条不能出现。
	long := strings.Repeat("字", 100)
	assertTypingMs(t, "speed=2 长文本", long, TypingConfig{Speed: 2, Enabled: true}, 60000)
}

// TestTypingTimeNoUpperOrLowerClamp 守「没有 200ms 下限、没有 6s 上限」。
//
// 参考 :557-607 里两者都不存在。旧实现两个都有，后果是：
//   - 下限 200ms 让 typing_speed < 0.5 完全失效（永远等 200ms）；
//   - 上限 6s 让 100 汉字从 30s 被压到 6s，typing_speed=2 也一样（参数失效）。
func TestTypingTimeNoUpperOrLowerClamp(t *testing.T) {
	// 下限：speed=0.1 的 "你好" = 0.6*0.1 = 60ms，必须小于 200ms。
	got := approxMs(CalculateTypingTime("你好", TypingConfig{Speed: 0.1, Enabled: true}))
	if diff := got - 60; diff > 1 || diff < -1 {
		t.Errorf("speed=0.1 的「你好」= %.2fms，期望 60ms（参考没有 200ms 下限）", got)
	}

	// 上限：100 汉字 speed=1 = 30s，远大于旧的 6s 上限。
	got = approxMs(CalculateTypingTime(strings.Repeat("字", 100),
		TypingConfig{Speed: 1, Enabled: true}))
	if diff := got - 30000; diff > 1 || diff < -1 {
		t.Errorf("100 汉字 = %.2fms，期望 30000ms（参考没有 6s 上限）", got)
	}
}

// TestTypingTimeMediaFixedOneSecond 验证 emoji / 纯图固定 1 秒再乘速度。
//
// 参考 :591-592 是**覆盖**（`total_time = 1`），不是累加。
// 这条区分了「按图片描述字数算」与「固定 1 秒」：
// 旧实现对 emoji 也是按字数算，约 0.35 秒。
func TestTypingTimeMediaFixedOneSecond(t *testing.T) {
	// is_emoji：文本是什么都不影响结果。
	for _, text := range []string{"[表情包]", "", "好", strings.Repeat("字", 20)} {
		assertTypingMs(t, "emoji 固定 1s", text,
			TypingConfig{Speed: 1, Enabled: true, IsEmoji: true}, 1000)
	}

	// is_image 同理。
	for _, text := range []string{"[图片]", "", strings.Repeat("a", 30)} {
		assertTypingMs(t, "纯图固定 1s", text,
			TypingConfig{Speed: 1, Enabled: true, IsImage: true}, 1000)
	}

	// 固定 1 秒之后**仍要乘 typing_speed**（参考 :592 在 :597 之前）。
	assertTypingMs(t, "emoji × speed=2", "[表情包]",
		TypingConfig{Speed: 2, Enabled: true, IsEmoji: true}, 2000)
	assertTypingMs(t, "纯图 × speed=0.5", "[图片]",
		TypingConfig{Speed: 0.5, Enabled: true, IsImage: true}, 500)
}

// TestTypingTimeSpeedZeroReturnsZero 守 `typing_speed <= 0 → 0`（参考 :595-596）。
//
// 与 Enabled=false 的效果一致，但走的是不同分支：
// Enabled 是我们的配置开关，typing_speed<=0 是参考自己的判断。
// 两条路都要返回 0，否则「speed=0 关掉打字延迟」这个用法不成立。
func TestTypingTimeSpeedZeroReturnsZero(t *testing.T) {
	for _, speed := range []float64{0, -1} {
		if d := CalculateTypingTime("你好", TypingConfig{Speed: speed, Enabled: true}); d != 0 {
			t.Errorf("speed=%v 时应为 0，实际 %v", speed, d)
		}
	}
	// Enabled=false 恒为 0（与 speed 无关）。
	if d := CalculateTypingTime("你好", TypingConfig{Speed: 1, Enabled: false}); d != 0 {
		t.Errorf("Enabled=false 时应为 0，实际 %v", d)
	}
	// emoji / 纯图也受 speed<=0 约束（参考 :591 覆盖 total 后仍读 typing_speed）。
	if d := CalculateTypingTime("[表情包]", TypingConfig{Speed: 0, Enabled: true, IsEmoji: true}); d != 0 {
		t.Errorf("emoji 且 speed=0 时应为 0，实际 %v", d)
	}
}

// TestTypingTimeSpeedClamped 守「speed 钳到 [0,2]」这个我们保留的安全垫。
//
// 参考在**配置层**约束 ge=0/le=2（official_configs.py:4503-4506），
// 函数本身不 clamp。我们的 toml 可以手写进越界值，所以函数里钳一次，
// 保证「0..2 内与参考完全一致，越界不至于等上百秒」。
func TestTypingTimeSpeedClamped(t *testing.T) {
	// 超过 2 按 2 算：0.6*2 = 1.2s，而不是 0.6*10 = 6s。
	assertTypingMs(t, "speed 上限钳到 2", "你好",
		TypingConfig{Speed: 10, Enabled: true}, 1200)
	// 低于 0 按 0 算 → 0。
	if d := CalculateTypingTime("你好", TypingConfig{Speed: -5, Enabled: true}); d != 0 {
		t.Errorf("speed=-5 钳到 0 后应为 0，实际 %v", d)
	}
}

// TestTypingTimeChineseRangeBoundary 守汉字判据是 \u4e00-\u9fff 的闭区间。
//
// 参考 :581/:590 的判据就是这两个边界。写成 unicode.Is(unicode.Han) 会把
// U+3400（扩展 A 区，比如「㐀」）也当汉字，单位耗时就差一半。
func TestTypingTimeChineseRangeBoundary(t *testing.T) {
	cfg := TypingConfig{Speed: 1, Enabled: true}

	// 每个用例都配一个确定的非中文（"a" = 0.15s），顺便避开单汉字特例。
	// U+4E00 是闭区间左端 → 中文 0.3s。
	assertTypingMs(t, "U+4E00 左端", "\u4e00a", cfg, 450)
	// U+9FFF 是闭区间右端 → 中文 0.3s。
	assertTypingMs(t, "U+9FFF 右端", "\u9fffa", cfg, 450)
	// U+4DFF 在区间外 → 非中文 0.15s。
	assertTypingMs(t, "U+4DFF 区间外", "\u4dffa", cfg, 300)
	// U+A000 在区间外 → 非中文 0.15s。
	assertTypingMs(t, "U+A000 区间外", "\ua000a", cfg, 300)
}