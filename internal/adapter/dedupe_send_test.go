package adapter

// 入站去重器与出站路由的回归测试（报告 §2.12 / §2.15）。

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// inboundMsg 造一条带去重信息的入站消息。
func inboundMsg(driverID, messageID string) InboundMessage {
	return InboundMessage{
		RouteKey:          MustRouteKey("qq", "bot-1", ""),
		DriverID:          driverID,
		DriverKind:        KindNative,
		ExternalMessageID: messageID,
		Scene:             "group",
		TargetID:          "g1",
	}
}

// TestDeduperAcceptsOnlyOnce 守：同一 DedupeID 两次只接受一次。
func TestDeduperAcceptsOnlyOnce(t *testing.T) {
	d := NewDeduper(DefaultDedupeTTL, DefaultDedupeMaxEntries)
	msg := inboundMsg("qq.official", "m-1")

	if !d.Accept(msg) {
		t.Fatal("首次出现应当被接受")
	}
	if d.Accept(msg) {
		t.Fatal("同一个 DedupeID 第二次不该再被接受")
	}
	if got := d.Len(); got != 1 {
		t.Errorf("缓存条数 = %d，期望 1", got)
	}
}

// TestDeduperAcceptsAfterTTL 守：TTL 过期后同一条消息可以再次被接受。
func TestDeduperAcceptsAfterTTL(t *testing.T) {
	d := NewDeduper(100*time.Millisecond, DefaultDedupeMaxEntries)
	msg := inboundMsg("qq.official", "m-1")

	if !d.Accept(msg) {
		t.Fatal("首次出现应当被接受")
	}
	// 直接推进注入的时钟，不真的睡 300 秒。
	base := time.Now()
	d.setClock(func() time.Time { return base.Add(200 * time.Millisecond) })

	if !d.Accept(msg) {
		t.Fatal("TTL 过期后应当重新接受")
	}
}

// TestDeduperTTLNotExpiredYet 守 TTL 内跨驱动不会重复接受。
func TestDeduperTTLNotExpiredYet(t *testing.T) {
	d := NewDeduper(time.Minute, DefaultDedupeMaxEntries)
	base := time.Now()
	d.setClock(func() time.Time { return base })
	msg := inboundMsg("qq.official", "m-1")

	if !d.Accept(msg) {
		t.Fatal("首次出现应当被接受")
	}
	d.setClock(func() time.Time { return base.Add(30 * time.Second) })
	if d.Accept(msg) {
		t.Fatal("TTL 内不该重复接受")
	}
}

// TestDeduperEvictsAtCapacity 守：达到上限时淘汰一条，总数不超上限。
//
// 淘汰目标是「最早过期」的那条。用递增的注入时钟把三条的过期时间拉开，
// 让淘汰目标唯一确定 —— 固定时钟下三条过期时间相同，淘汰哪一条
// 取决于 map 遍历顺序，断言就会变成偶发失败。
func TestDeduperEvictsAtCapacity(t *testing.T) {
	const capacity = 3
	d := NewDeduper(time.Minute, capacity)

	base := time.Now()
	// 第 i 条在 base+(i*10s) 的时刻写入：m-0 最早过期，注定先被淘汰。
	for i := 0; i < capacity; i++ {
		offset := time.Duration(i) * 10 * time.Second
		d.setClock(func() time.Time { return base.Add(offset) })
		msg := inboundMsg("qq.official", fmt.Sprintf("m-%d", i))
		if !d.Accept(msg) {
			t.Fatalf("第 %d 条应当被接受", i)
		}
	}
	if got := d.Len(); got != capacity {
		t.Fatalf("缓存条数 = %d，期望 %d", got, capacity)
	}

	// 第 capacity+1 条写入同一时刻，触发淘汰：最早过期的 m-0 被挤掉。
	d.setClock(func() time.Time { return base.Add(30 * time.Second) })
	if !d.Accept(inboundMsg("qq.official", "m-new")) {
		t.Fatal("新消息应当被接受")
	}
	if got := d.Len(); got > capacity {
		t.Errorf("淘汰后条数 = %d，超过上限 %d", got, capacity)
	}
	if !d.Accept(inboundMsg("qq.official", "m-0")) {
		t.Error("最早过期的那条应被淘汰，可重新接受")
	}
}

// TestDeduperKeyIncludesDriverID 守去重键带 driver_id（参考 manager.py:672）。
//
// 不带 driver_id 的后果：同一平台的两个驱动（OneBot + 官方适配器）
// 同时在线时，第二个驱动永远收不到消息。
func TestDeduperKeyIncludesDriverID(t *testing.T) {
	d := NewDeduper(DefaultDedupeTTL, DefaultDedupeMaxEntries)

	if !d.Accept(inboundMsg("qq.official", "m-1")) {
		t.Fatal("第一个驱动应当被接受")
	}
	if !d.Accept(inboundMsg("qq.onebot", "m-1")) {
		t.Fatal("同一条消息 ID 来自不同驱动时应当各自被接受")
	}
}

// TestDeduperUsesExplicitDedupeKey 守 DedupeKey 优先于 ExternalMessageID。
func TestDeduperUsesExplicitDedupeKey(t *testing.T) {
	d := NewDeduper(DefaultDedupeTTL, DefaultDedupeMaxEntries)

	msg := inboundMsg("qq.official", "m-1")
	msg.DedupeKey = "stable-1"
	if !d.Accept(msg) {
		t.Fatal("首次应当被接受")
	}

	// 同 DedupeKey、不同 ExternalMessageID：仍然算重复。
	other := inboundMsg("qq.official", "m-2")
	other.DedupeKey = "stable-1"
	if d.Accept(other) {
		t.Fatal("DedupeKey 相同应当算重复")
	}
}

// TestDeduperAcceptsMessagesWithoutID 守「无法去重」不等于「丢掉」。
//
// InboundMessage.DedupeID() 为空是合法状态（平台没有稳定消息 ID），
// 参考 manager.py:665-666 在同样情况下跳过去重、照常投递。
func TestDeduperAcceptsMessagesWithoutID(t *testing.T) {
	d := NewDeduper(DefaultDedupeTTL, DefaultDedupeMaxEntries)
	msg := inboundMsg("qq.official", "")

	for i := 0; i < 3; i++ {
		if !d.Accept(msg) {
			t.Fatalf("第 %d 次：没有消息 ID 时不能去重，更不能丢消息", i+1)
		}
	}
	if got := d.Len(); got != 0 {
		t.Errorf("没有 ID 的消息不该进缓存，实际 %d 条", got)
	}
}

// TestDeduperReset 守 Reset 清空缓存。
func TestDeduperReset(t *testing.T) {
	d := NewDeduper(DefaultDedupeTTL, DefaultDedupeMaxEntries)
	msg := inboundMsg("qq.official", "m-1")
	d.Accept(msg)
	d.Reset()
	if d.Len() != 0 {
		t.Errorf("Reset 后条数 = %d，期望 0", d.Len())
	}
	if !d.Accept(msg) {
		t.Error("Reset 后同一消息应当被重新接受")
	}
}

// TestNewDeduperFallsBackOnInvalidArgs 守非正参数退化成默认值而不是 panic。
func TestNewDeduperFallsBackOnInvalidArgs(t *testing.T) {
	d := NewDeduper(0, 0)
	if d.ttl != DefaultDedupeTTL {
		t.Errorf("ttl = %v，期望默认值", d.ttl)
	}
	if d.maxSize != DefaultDedupeMaxEntries {
		t.Errorf("maxSize = %d，期望默认值", d.maxSize)
	}
}

// TestDeduperConcurrent 守并发安全（网关协程 + 重连协程会同时投递）。
func TestDeduperConcurrent(t *testing.T) {
	d := NewDeduper(time.Minute, 64)

	var wg sync.WaitGroup
	accepted := make([]int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				// 每个协程都投同一条消息，只有一次应当被接受。
				if d.Accept(inboundMsg("qq.official", "same-id")) {
					accepted[idx]++
				}
			}
		}(i)
	}
	wg.Wait()

	total := 0
	for _, n := range accepted {
		total += n
	}
	if total != 1 {
		t.Errorf("同一消息被接受 %d 次，期望恰好 1 次", total)
	}
}

// TestRegistryAcceptWithoutDeduper 守：没挂去重器时恒为 true。
func TestRegistryAcceptWithoutDeduper(t *testing.T) {
	reg := NewRegistry()
	if !reg.Accept(inboundMsg("qq.official", "m-1")) {
		t.Fatal("没挂去重器时应放行")
	}
	if reg.Deduper() != nil {
		t.Error("默认不该有去重器")
	}
}

// TestRegistryAcceptWithDeduper 守 Registry 级便捷入口。
func TestRegistryAcceptWithDeduper(t *testing.T) {
	reg := NewRegistry()
	d := NewDeduper(DefaultDedupeTTL, DefaultDedupeMaxEntries)
	reg.SetDeduper(d)

	msg := inboundMsg("qq.official", "m-1")
	if !reg.Accept(msg) {
		t.Fatal("首次应当放行")
	}
	if reg.Accept(msg) {
		t.Fatal("重复消息应当拦下")
	}
	if reg.Deduper() != d {
		t.Error("Deduper() 应返回挂上去的那个实例")
	}
}

// TestSendByRoute 守 §2.15：出站真的能走适配器路由。
func TestSendByRoute(t *testing.T) {
	reg := NewRegistry()
	drv := &fakeDriver{desc: DriverDescriptor{
		DriverID: "qq.official", Kind: KindNative, Platform: "qq", AccountID: "bot-1",
	}}
	reg.MustRegister(drv, 0)

	receipt, err := reg.SendByPlatform(context.Background(), "qq", "bot-1", "",
		OutboundMessage{Scene: "group", TargetID: "g1", InternalMessageID: "m-1"})
	if err != nil {
		t.Fatalf("不该失败: %v", err)
	}
	if !receipt.OK() {
		t.Errorf("回执状态 = %q，期望 sent", receipt.Status)
	}
	if drv.sentCount() != 1 {
		t.Errorf("驱动收到 %d 次投递，期望 1", drv.sentCount())
	}
}

// TestSendByRouteFallsBackToPlatformDefault 守路由回退：账号对不上时落到平台默认绑定。
//
// 注意「注册即绑定」的语义：带 account 的驱动只绑 `qq:bot-1:*`，
// 平台级默认键 `qq:*:*` 要靠显式 Bind 加（参考 routing.py 是同一套模型）。
func TestSendByRouteFallsBackToPlatformDefault(t *testing.T) {
	reg := NewRegistry()
	drv := &fakeDriver{desc: DriverDescriptor{
		DriverID: "qq.official", Kind: KindNative, Platform: "qq", AccountID: "bot-1",
	}}
	reg.MustRegister(drv, 0)
	if err := reg.Bind(MustRouteKey("qq", "", ""), "qq.official", 0); err != nil {
		t.Fatalf("绑定平台默认键失败: %v", err)
	}

	// 请求里带了一个不存在的账号：按回退顺序应当落到平台默认绑定。
	if _, err := reg.SendByPlatform(context.Background(), "qq", "未知账号", "",
		OutboundMessage{Scene: "group", TargetID: "g1"}); err != nil {
		t.Fatalf("回退失败: %v", err)
	}
	if drv.sentCount() != 1 {
		t.Errorf("驱动收到 %d 次投递，期望 1", drv.sentCount())
	}
}

// TestSendByRouteNoPlatformDefaultBinding 守：只有账号级绑定时不会乱回退。
//
// 这是刻意保留的行为 —— 回退到「该平台的任意账号」会让消息发到错的机器人上。
func TestSendByRouteNoPlatformDefaultBinding(t *testing.T) {
	reg := NewRegistry()
	drv := &fakeDriver{desc: DriverDescriptor{
		DriverID: "qq.official", Kind: KindNative, Platform: "qq", AccountID: "bot-1",
	}}
	reg.MustRegister(drv, 0)

	_, err := reg.SendByPlatform(context.Background(), "qq", "别的账号", "",
		OutboundMessage{Scene: "group", TargetID: "g1"})
	if err == nil {
		t.Fatal("账号不匹配且没有平台默认绑定时应当报错")
	}
	if !errors.Is(err, ErrNoDriver) {
		t.Errorf("错误 = %v，期望 ErrNoDriver", err)
	}
	if drv.sentCount() != 0 {
		t.Errorf("不该投递，实际投了 %d 次", drv.sentCount())
	}
}

// TestSendByRouteRejectsEmptyPlatform 守平台为空时报错而不是静默兜底。
func TestSendByRouteRejectsEmptyPlatform(t *testing.T) {
	reg := NewRegistry()
	_, err := reg.SendByPlatform(context.Background(), "", "bot-1", "",
		OutboundMessage{Scene: "group", TargetID: "g1"})
	if err == nil {
		t.Fatal("平台为空应当报错")
	}
	if !errors.Is(err, ErrInvalidDriver) {
		t.Errorf("错误 = %v，期望 ErrInvalidDriver", err)
	}
}

// TestSendByRouteNoDriver 守没有驱动时返回明确错误与失败回执。
func TestSendByRouteNoDriver(t *testing.T) {
	reg := NewRegistry()
	receipt, err := reg.SendByPlatform(context.Background(), "telegram", "", "",
		OutboundMessage{Scene: "private", TargetID: "u1"})
	if err == nil {
		t.Fatal("没有驱动应当报错")
	}
	if !errors.Is(err, ErrNoDriver) {
		t.Errorf("错误 = %v，期望 ErrNoDriver", err)
	}
	if receipt.Status != DeliveryFailed {
		t.Errorf("回执状态 = %q，期望 failed", receipt.Status)
	}
}

// TestSendByRouteNormalizesPlatformCase 守平台名大小写被规范化。
func TestSendByRouteNormalizesPlatformCase(t *testing.T) {
	reg := NewRegistry()
	drv := &fakeDriver{desc: DriverDescriptor{
		DriverID: "qq.official", Kind: KindNative, Platform: "qq",
	}}
	reg.MustRegister(drv, 0)

	if _, err := reg.SendByPlatform(context.Background(), "QQ", "", "",
		OutboundMessage{Scene: "group", TargetID: "g1"}); err != nil {
		t.Fatalf("大写平台名应被规范化: %v", err)
	}
}
