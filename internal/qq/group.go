package qq

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"time"
)

// quotePath 对 URL 路径段做转义。
//
// OpenID 实测只含字母数字与 -_，转义后不变；但它是外部来源的字符串，
// 不转义的话一个带 / 的畸形值就能把请求打到别的接口上。
func quotePath(s string) string { return url.PathEscape(s) }

// 群名获取。
//
// # 为什么需要单独去取
//
// 入站事件的 payload 里有时带 group_name，但**不保证**：
// 部分事件类型（尤其是私聊式推送的全量群消息）没有这个字段，
// 于是 WebUI 会话列表里群聊只能显示一串 group_openid。
// 用户看到的是「qq:ABC123...:group」，不知道这是哪个群。
//
// 参考实现（plugin.py:1370-1399 的 _get_group_name）额外调
// `GET /v2/groups/{group_openid}/info` 补齐，并做了四件事：
//
//  1. **3 秒超时** —— 取群名只是锦上添花，不能让它拖住消息处理；
//  2. **1 小时 TTL** —— 群名很少改，不必每条消息都问；
//  3. **失败也缓存** —— 这是最关键的一条。接口可能因为
//     「未开通群信息权限」（错误码 11253）永久失败，
//     不缓存的话每条消息都会多打一次必然失败的请求；
//  4. **缓存上限 2000 条** —— 防长期运行后无限增长。
const (
	// groupNameTimeout 是单次查询群名的超时。
	groupNameTimeout = 3 * time.Second
	// groupNameTTL 是群名缓存有效期。
	groupNameTTL = time.Hour
	// groupNameCacheLimit 是缓存条数上限。
	groupNameCacheLimit = 2000
)

// groupNameEntry 是一条群名缓存。
type groupNameEntry struct {
	// name 是群名。空串表示「查过但没拿到」，同样会缓存。
	name string
	// expiresAt 是过期时刻。
	expiresAt time.Time
}

// groupNameCache 是群名缓存。
//
// 用简单 map + 惰性清理，不引入 LRU 依赖：条目数上限 2000，
// 超过时整体清空 —— 粗暴但够用，群数超过 2000 的场景下
// 「偶尔多查几次」的代价远小于维护一个 LRU 的复杂度。
type groupNameCache struct {
	mu      sync.Mutex
	entries map[string]groupNameEntry
}

func newGroupNameCache() *groupNameCache {
	return &groupNameCache{entries: make(map[string]groupNameEntry)}
}

// get 查缓存。第二个返回值表示是否命中（含「命中空值」）。
func (c *groupNameCache) get(key string) (string, bool) {
	if c == nil || key == "" {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.entries[key]
	if !ok {
		return "", false
	}
	if time.Now().After(entry.expiresAt) {
		delete(c.entries, key)
		return "", false
	}
	return entry.name, true
}

// put 写缓存。name 为空也会写 —— 「查过但失败」必须缓存，
// 否则每次消息都会重复打一个必然失败的请求。
func (c *groupNameCache) put(key, name string) {
	if c == nil || key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.entries) >= groupNameCacheLimit {
		// 整体清空：比逐条淘汰简单，且不会留下不一致状态。
		c.entries = make(map[string]groupNameEntry)
	}
	c.entries[key] = groupNameEntry{
		name:      name,
		expiresAt: time.Now().Add(groupNameTTL),
	}
}

// groupInfoResponse 是 GET /v2/groups/{openid}/info 的响应。
type groupInfoResponse struct {
	// GroupName 是群名。字段名以官方文档为准，实测下发 group_name。
	GroupName string `json:"group_name"`
	// GroupID 是群号（部分账号有）。
	GroupID string `json:"group_id"`
}

// GetGroupName 取群名，带缓存。
//
// 失败返回空串与错误；调用方应当忽略错误并用原始 group_openid 兜底 ——
// 取不到群名不该阻断消息处理。
//
// 注意：**失败也会写缓存**（见 put 的注释），所以「接口没开通」这种
// 永久失败只会打一次请求，不会每条消息都打。
func (c *Client) GetGroupName(ctx context.Context, groupOpenID string) (string, error) {
	key := strings.TrimSpace(groupOpenID)
	if key == "" {
		return "", nil
	}

	if name, ok := c.groupNames.get(key); ok {
		return name, nil
	}

	// 单独设超时：取群名是次要信息，不能占用消息处理的预算。
	qctx, cancel := context.WithTimeout(ctx, groupNameTimeout)
	defer cancel()

	var resp groupInfoResponse
	err := c.do(qctx, "GET", "/v2/groups/"+quotePath(key)+"/info", nil, &resp)
	if err != nil {
		// 失败也缓存空值：接口可能永久不可用（例如未开通群信息权限），
		// 不缓存会让每条消息都多打一次必然失败的请求。
		c.groupNames.put(key, "")
		return "", err
	}

	name := strings.TrimSpace(resp.GroupName)
	c.groupNames.put(key, name)
	return name, nil
}
