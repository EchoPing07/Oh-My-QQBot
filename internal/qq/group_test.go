package qq

import (
	"testing"
	"time"
)

// TestGroupNameCacheCachesFailure 守「失败也缓存」。
//
// 这是参考实现 plugin.py:1370-1399 最容易被抄漏的一条。
//
// 为什么要缓存失败：群信息接口可能因为「未开通群信息权限」
// （错误码 11253）**永久失败**。不缓存的话每条群消息都会多打一次
// 必然失败的请求 —— 群越活跃，浪费越多，而且日志里全是同一个错误。
//
// 实现方式：失败时也写一条空值缓存。
func TestGroupNameCacheCachesFailure(t *testing.T) {
	c := newGroupNameCache()

	// 第一次查：未命中。
	if _, ok := c.get("G1"); ok {
		t.Fatal("空缓存不该命中")
	}

	// 模拟「查了但没拿到」。
	c.put("G1", "")

	name, ok := c.get("G1")
	if !ok {
		t.Fatal("失败结果必须缓存，否则每条消息都会重试")
	}
	if name != "" {
		t.Errorf("缓存的空值应读回空串，实际 %q", name)
	}
}

// TestGroupNameCacheExpires 守 TTL。
func TestGroupNameCacheExpires(t *testing.T) {
	c := newGroupNameCache()
	c.put("G1", "测试群")

	if name, ok := c.get("G1"); !ok || name != "测试群" {
		t.Fatalf("刚写入应命中，实际 (%q, %v)", name, ok)
	}

	// 手工把条目改成已过期。
	c.mu.Lock()
	c.entries["G1"] = groupNameEntry{name: "测试群", expiresAt: time.Now().Add(-time.Second)}
	c.mu.Unlock()

	if _, ok := c.get("G1"); ok {
		t.Fatal("过期条目不该命中")
	}
	// 过期条目应被顺手删掉，不能无限堆积。
	c.mu.Lock()
	_, stillThere := c.entries["G1"]
	c.mu.Unlock()
	if stillThere {
		t.Error("过期条目应在读取时被删除")
	}
}

// TestGroupNameCacheLimit 守缓存上限。
//
// 不设上限的话长期运行会无限增长：每个群一条，
// 而群 openid 是随账号变化的，不会复用到别的群上。
func TestGroupNameCacheLimit(t *testing.T) {
	c := newGroupNameCache()
	// 写到上限。
	for i := 0; i < groupNameCacheLimit; i++ {
		c.put(string(rune('A'+i%26))+string(rune('a'+i/26)), "群")
	}
	if len(c.entries) > groupNameCacheLimit {
		t.Fatalf("缓存条目 %d 超过上限 %d", len(c.entries), groupNameCacheLimit)
	}

	// 再写一条应触发整体清空，然后再写入这一条。
	c.put("trigger", "新群")
	c.mu.Lock()
	n := len(c.entries)
	c.mu.Unlock()
	if n >= groupNameCacheLimit {
		t.Errorf("超限后应清空重建，实际仍有 %d 条", n)
	}
	if name, ok := c.get("trigger"); !ok || name != "新群" {
		t.Errorf("触发清空的那条应该还在，实际 (%q, %v)", name, ok)
	}
}

// TestGroupNameCacheEmptyKey 守空 key 不进入缓存。
func TestGroupNameCacheEmptyKey(t *testing.T) {
	c := newGroupNameCache()
	c.put("", "不该被缓存")
	c.mu.Lock()
	n := len(c.entries)
	c.mu.Unlock()
	if n != 0 {
		t.Errorf("空 key 不该写入缓存，实际 %d 条", n)
	}
	if _, ok := c.get(""); ok {
		t.Error("空 key 不该命中")
	}
}

// TestGetGroupNameEmptyOpenID 守空 openid 不发请求。
func TestGetGroupNameEmptyOpenID(t *testing.T) {
	// 用一个必然会失败的地址；如果实现了空值短路，就不会走到网络。
	c := NewClient("http://127.0.0.1:1", "id", "secret")

	name, err := c.GetGroupName(t.Context(), "   ")
	if err != nil {
		t.Errorf("空 openid 不该报错（应直接返回），实际 %v", err)
	}
	if name != "" {
		t.Errorf("空 openid 应返回空名字，实际 %q", name)
	}
}
