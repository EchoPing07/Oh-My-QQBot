// Package qq 实现 QQ 官方机器人适配。
//
// 对应 refs/MaiBot-QQ-Adapter 插件：
//   - 直连 QQ 开放平台 WebSocket 网关接收事件
//   - 通过 OpenAPI 发送消息、上传图片、禁言、撤回
//
// 与插件版的区别只在于：这里是主程序内建适配器，不需要跨进程通信。
package qq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// 平台常量。
const (
	Platform = "qq"

	// GroupAtMessageEvent 是「@机器人」的群消息事件。
	GroupAtMessageEvent = "GROUP_AT_MESSAGE_CREATE"
	// GroupMessageEvent 是全量群消息事件。
	GroupMessageEvent = "GROUP_MESSAGE_CREATE"
	// C2CMessageEvent 是单聊消息事件。
	C2CMessageEvent = "C2C_MESSAGE_CREATE"
)

// IsGroupEvent 判断事件是否为群聊消息。
func IsGroupEvent(event string) bool {
	return event == GroupAtMessageEvent || event == GroupMessageEvent
}

// IsMessageEvent 判断事件是否为消息事件。
func IsMessageEvent(event string) bool {
	return IsGroupEvent(event) || event == C2CMessageEvent
}

// mediaUploadTimeout 是单个富媒体上传请求的超时。
//
// 逐字对齐参考实现 plugin.py:57-58 的 MEDIA_UPLOAD_TIMEOUT_SEC = 300.0，
// 连注释一起抄：**富媒体上传独立设置超时，避免沿用消息会话的 20 秒总超时**。
// 一个 20 MiB 的图在慢上行链路上用 30 秒大概率超时，表现是
// 「机器人说要发图，然后报发送失败」。
//
// 注意：不要直接把全局 30 秒改大 —— 那会让网关与普通 API 也一直挂着，
// 超时必须能被打断（AGENTS 第 70 条）。
const mediaUploadTimeout = 300 * time.Second

// ErrUnauthorized 表示平台拒绝了当前 access token。
//
// 单独一个哨兵错误的原因：调用方（网关重连循环）要能分清
// 「凭据问题」与「一般网络故障」。参考实现 plugin.py:848-850 在 HTTP 401 时
// 清空缓存 token 后重试，我们同样需要这个分支。
var ErrUnauthorized = errors.New("QQ access token 已失效")

// APIError 是 OpenAPI 返回的错误。
type APIError struct {
	StatusCode int
	Path       string
	Code       any
	Message    string
	Raw        string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("QQ 接口 %s 失败: HTTP %d code=%v message=%s",
		e.Path, e.StatusCode, e.Code, e.Message)
}

// Unwrap 让 HTTP 401 能被 errors.Is(err, ErrUnauthorized) 识别。
//
// 为什么用 Unwrap 而不是另造一个错误类型：现有调用方（admin.go:162）
// 已经在用 errors.As 取 *APIError 读平台错误码，换类型会让那条路断掉。
func (e *APIError) Unwrap() error {
	if e.StatusCode == http.StatusUnauthorized {
		return ErrUnauthorized
	}
	return nil
}

// Client 是 OpenAPI 客户端。
// 对应插件里的 _authorize / _api_post / _upload_image。
type Client struct {
	baseURL   string
	appID     string
	appSecret string
	http      *http.Client

	// uploadHTTP 专供富媒体上传（upload_prepare / 分片 PUT / upload_part_finish / files）。
	//
	// 与 http 分开只因为超时不同（见 mediaUploadTimeout）：
	// 上传走 300 秒，普通 API 与网关地址请求仍是 30 秒。
	uploadHTTP *http.Client

	mu           sync.Mutex
	accessToken  string
	tokenExpires time.Time

	// groupNames 是群名缓存（见 group.go）。
	//
	// 放在 Client 上而不是 Adapter 上：群名是「平台侧信息」，
	// 与账号绑定，而 Client 本来就是账号级实例。
	groupNames *groupNameCache
}

// NewClient 创建 OpenAPI 客户端。
func NewClient(baseURL, appID, appSecret string) *Client {
	if baseURL == "" {
		baseURL = "https://api.bot.qq.com"
	}
	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		appID:      appID,
		appSecret:  appSecret,
		http:       &http.Client{Timeout: 30 * time.Second},
		uploadHTTP: &http.Client{Timeout: mediaUploadTimeout},
		groupNames: newGroupNameCache(),
	}
}

// Token 获取访问凭证，提前 50 秒刷新。
// 对应插件 _authorize。
func (c *Client) Token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.accessToken != "" && time.Now().Before(c.tokenExpires.Add(-50*time.Second)) {
		return c.accessToken, nil
	}

	body, err := json.Marshal(map[string]string{
		"appId":        strings.TrimSpace(c.appID),
		"clientSecret": strings.TrimSpace(c.appSecret),
	})
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+"/app/getAppAccessToken", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("获取 QQ 访问凭证失败: %w", err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)

	var parsed struct {
		AccessToken string `json:"access_token"`
		// QQ 平台实际返回的是字符串 "7126" 而不是数字。
		// 用 json.Number 兼容两种形态，避免死在一个类型上。
		ExpiresIn json.Number `json:"expires_in"`
		Code      any         `json:"code"`
		Message   string      `json:"message"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("解析访问凭证失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK || parsed.AccessToken == "" {
		return "", fmt.Errorf("获取 QQ 访问凭证失败: HTTP %d code=%v message=%s",
			resp.StatusCode, parsed.Code, parsed.Message)
	}

	// 拿不到有效期就按官方默认 7200 秒处理，总比不缓存好。
	expiresIn := 7200
	if n, err := parsed.ExpiresIn.Int64(); err == nil && n > 0 {
		expiresIn = int(n)
	}

	c.accessToken = parsed.AccessToken
	c.tokenExpires = time.Now().Add(time.Duration(expiresIn) * time.Second)
	return c.accessToken, nil
}

// InvalidateToken 让当前缓存的访问凭证立即作废。
//
// 对应参考实现 plugin.py:890-892 的 _invalidate_token：
//
//	self._access_token = ""
//	self._token_expires_at = 0.0
//
// 为什么必须有这个入口：凭据被改掉、被平台吊销（4004 / 401）时，
// 只靠「过期才刷新」要等最长 7200 秒才会换新的 ——
// 这段时间里每一次请求都拿同一个坏 token 去撞墙，
// 表现是「机器人一直报鉴权失败，重启才好」。
func (c *Client) InvalidateToken() {
	c.mu.Lock()
	c.accessToken = ""
	c.tokenExpires = time.Time{}
	c.mu.Unlock()
}

// GatewayURL 获取 WebSocket 网关地址。
// 对应插件 _connect 里的 GET /gateway。
func (c *Client) GatewayURL(ctx context.Context) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	if err := c.do(ctx, http.MethodGet, "/gateway", nil, &out); err != nil {
		return "", err
	}
	if !strings.HasPrefix(out.URL, "wss://") {
		return "", fmt.Errorf("QQ 网关没有返回有效的 wss 地址: %q", out.URL)
	}
	return out.URL, nil
}

// do 是统一的 OpenAPI 调用。
// 对应插件 _api_post：HTTP 错误时带上平台错误码与说明抛出。
func (c *Client) do(ctx context.Context, method, path string, payload, out any) error {
	return c.doWithClient(ctx, c.http, method, path, payload, out)
}

// doUpload 是富媒体上传专用的 OpenAPI 调用。
//
// 只有 uploadImage 的四个请求（upload_prepare / upload_part_finish / files）
// 走这里，超时放大到 mediaUploadTimeout。
func (c *Client) doUpload(ctx context.Context, method, path string, payload, out any) error {
	return c.doWithClient(ctx, c.uploadHTTP, method, path, payload, out)
}

// doWithClient 是 do 的实际实现，按客户端区分超时。
func (c *Client) doWithClient(ctx context.Context, hc *http.Client, method, path string, payload, out any) error {
	token, err := c.Token(ctx)
	if err != nil {
		return err
	}

	var bodyReader io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "QQBot "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("QQ 接口请求失败 %s: %w", path, err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)

	if resp.StatusCode >= 400 {
		// 401 说明当前 token 已经不可用（被吊销、AppSecret 被改、
		// 或平台侧换了密钥）。对齐参考实现 plugin.py:848-850：
		// 立刻清空缓存，下一次调用自己会重新申请。
		//
		// 只清缓存不重试：这里重试会把「凭据真的错了」变成
		// 一次鉴权请求 + 一次业务请求的循环，日志刷屏且掩盖根因。
		if resp.StatusCode == http.StatusUnauthorized {
			c.InvalidateToken()
		}
		var errBody struct {
			Code    any    `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &errBody)
		return &APIError{
			StatusCode: resp.StatusCode,
			Path:       path,
			Code:       errBody.Code,
			Message:    errBody.Message,
			Raw:        truncate(string(raw), 200),
		}
	}

	if out == nil {
		return nil
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("解析 QQ 接口响应失败 %s: %w", path, err)
	}
	return nil
}

// truncate 截断错误响应正文，便于放进 APIError.Raw。
//
// 必须按 rune 切：按 byte 切会把汉字劈成非法 UTF-8，
// 这个值随后要进 JSON 日志，坏字节会让整条日志解析失败
// （同 AGENTS.md 第 21 条的教训）。
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
