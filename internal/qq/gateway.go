package qq

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
)

// 网关 opcode，与 QQ 官方文档一致。
const (
	opDispatch       = 0  // 事件分发
	opHeartbeat      = 1  // 客户端心跳
	opIdentify       = 2  // 首次鉴权
	opResume         = 6  // 恢复会话
	opReconnect      = 7  // 服务端要求重连
	opInvalidSession = 9  // 会话无效，需重新 identify
	opHello          = 10 // 服务端下发心跳间隔
	opHeartbeatACK   = 11 // 心跳确认
)

// 连接状态事件。
const (
	eventReady   = "READY"
	eventResumed = "RESUMED"
)

// GatewayEvent 是网关推送的一条消息事件。
type GatewayEvent struct {
	// Type 是事件类型，例如 GROUP_AT_MESSAGE_CREATE。
	Type string
	// Data 是原始 payload 的 d 字段。
	Data json.RawMessage
	// Sequence 是事件序号，用于 resume。
	Sequence int64
}

// Gateway 是 QQ WebSocket 网关连接。
// 对应插件里的 _run / _connect / _handle_gateway_payload / _heartbeat。
type Gateway struct {
	client  *Client
	log     *logx.Logger
	onEvent func(GatewayEvent)

	// intents 是订阅的事件位图。
	//
	// 以前这里硬编码 1<<25（GROUP_AND_C2C_EVENT），配置里的
	// qq.intents 完全没人读 —— 改配置不生效，是最坑的那种陷阱。
	// 现在从配置注入，0 表示用默认值。
	intents int

	mu        sync.Mutex
	conn      *websocket.Conn
	sessionID string
	seq       int64
	botID     string
	botName   string
	ready     bool

	// hbAck 标记「上一拍心跳已经被服务端确认」。
	//
	// 对齐参考实现 plugin.py:1018-1022：
	//
	//	if not self._heartbeat_ack:
	//	    self.ctx.logger.warning("QQ 网关心跳未确认，重新建立连接")
	//	    await self._ws.close()
	//	    return
	//	self._heartbeat_ack = False
	//
	// 为什么必须有它：半开连接（NAT 超时、对端静默掉线）下
	// **读循环不会报错、写心跳也不会报错**（TCP 缓冲区还没满），
	// 于是「看起来在线、实际收不到任何事件」，只能等平台主动断开。
	// 没有 ack 检测时这个窗口可以持续几十分钟。
	hbAck atomic.Bool

	hbCancel context.CancelFunc
	wg       sync.WaitGroup
}

// DefaultIntents 是 QQ 官方机器人订阅群与私聊消息所需的事件位。
//
// 1<<25 = GROUP_AND_C2C_EVENT，覆盖群 @ 消息与私聊消息。
// 申请了全量群消息权限后这个位仍然是对的 —— 权限影响的是能收到
// 哪些消息，不改变事件分类的位定义。
const DefaultIntents = 1 << 25

// NewGateway 创建网关。
//
// intents <= 0 时用 DefaultIntents。
func NewGateway(client *Client, intents int, onEvent func(GatewayEvent)) *Gateway {
	if intents <= 0 {
		intents = DefaultIntents
	}
	return &Gateway{
		client:  client,
		log:     logx.Get("qq.gateway"),
		onEvent: onEvent,
		intents: intents,
	}
}

// BotID 返回机器人自己的 openid，由 READY 事件回填。
func (g *Gateway) BotID() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.botID
}

// BotName 返回机器人自己的名字。
func (g *Gateway) BotName() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.botName
}

// Ready 返回连接是否已就绪。
func (g *Gateway) Ready() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ready
}

// Run 持续运行网关，直到 ctx 取消。
// 对应插件 _run：断线后按重连间隔重试，但按关闭码决定要不要重试、等多久。
func (g *Gateway) Run(ctx context.Context, reconnectDelay time.Duration) error {
	if reconnectDelay <= 0 {
		// 与配置层 `<=0 兜底 5s` 保持同一口径（config.go:636-638）。
		reconnectDelay = 5 * time.Second
	}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		err := g.connect(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// 从读错误里取关闭码。
		//
		// coder/websocket 的 Read 错误带回 close frame 里的状态码
		// （websocket.CloseStatus），原来没读它，于是所有关闭码
		// 都走同一条「无限重试」路径 —— 凭据错误会无限刷错误日志。
		code := closeCodeOf(err)
		retry, delay := classifyClose(code, reconnectDelay)
		g.applyCloseCode(code)

		if err != nil {
			g.log.Warn("QQ 网关连接结束", "code", code, "retry", retry, "delay", delay, "err", err)
		}
		if !retry {
			// 不可恢复：返回错误让上层知道网关是真的停了，
			// 而不是「在重连中」。参考实现是 break 出循环。
			if err != nil {
				return err
			}
			return fmt.Errorf("QQ 网关不可恢复地断开: code=%d", code)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// classifyClose 按关闭码决定「要不要重连、等多久」。
//
// 逐条对齐参考实现 plugin.py:900-911 的 _handle_gateway_close 与
// plugin.py:834-858 的 _run：
//
//	if code in {4914, 4915}:            # 不可恢复
//	    return False
//	if code == 4004: self._invalidate_token()
//	elif code in {4006,4007,4009} or 4900 <= code <= 4913:
//	    self._reset_gateway_session(); self._invalidate_token()
//	... if close_code == 4008: delay = max(delay, 60.0)
//
// 抽成纯函数（code → 决策）是为了能直接单测：
// 重连循环本身要注入假 dialer 才能测，而决策表才是真正容易写错的地方。
//
// 副作用（失效 token / 重置会话）在 applyCloseCode 里，与决策分开：
// 纯决策能单测，副作用那半只被 Run 调用一次。
func classifyClose(code int, reconnectDelay time.Duration) (retry bool, delay time.Duration) {
	if reconnectDelay < 0 {
		reconnectDelay = 0
	}
	switch {
	case code == 4914 || code == 4915:
		// 机器人被下线 / 被平台封禁：重连只会无限刷错误日志。
		// 参考实现直接 return False 停止重试，日志文案也照抄。
		return false, 0
	case code == 4008:
		// 频率限制：至少等 60 秒，否则会越撞越久。
		if reconnectDelay > 60*time.Second {
			return true, reconnectDelay
		}
		return true, 60 * time.Second
	default:
		return true, reconnectDelay
	}
}

// closeCodeOf 从读错误里提取 WebSocket 关闭码。
//
// 拿不到时返回 0（表示「没有关闭帧」），按默认分支处理。
func closeCodeOf(err error) int {
	if err == nil {
		return 0
	}
	if code := websocket.CloseStatus(err); code >= 0 {
		return int(code)
	}
	return 0
}

// applyCloseCode 施加关闭码带来的凭据/会话后果。
//
// 与 classifyClose 分开：classifyClose 是纯决策（可单测），
// 这里是有副作用的那一半，只被 Run 调用一次。
//
// 对应参考实现 plugin.py:905-909 的两个分支：
//   - 4004：token 失效
//   - 4006/4007/4009/4900-4913：重置会话 + token 失效
func (g *Gateway) applyCloseCode(code int) {
	switch {
	case code == 4004:
		g.log.Warn("QQ 网关关闭码 4004：访问凭证已失效，将重新申请")
		g.client.InvalidateToken()
	case code == 4006 || code == 4007 || code == 4009 || (code >= 4900 && code <= 4913):
		g.log.Warn("QQ 网关关闭码要求重新鉴权，重置会话游标并失效凭证", "code", code)
		g.resetSession()
		g.client.InvalidateToken()
	}
}

// resetSession 清空恢复游标，**保留账号身份**。
//
// 对齐参考实现 plugin.py:894-898 的 _reset_gateway_session 及其 docstring：
// 「重置恢复游标；账号身份保留给断线前已接收的任务」。
// botID / botName 不清：断线前已经收下的消息还要用它判定是否被 @。
func (g *Gateway) resetSession() {
	g.mu.Lock()
	g.sessionID = ""
	g.seq = 0
	g.mu.Unlock()
}

// connect 建立一次连接并处理消息，直到连接断开。
func (g *Gateway) connect(ctx context.Context) error {
	url, err := g.client.GatewayURL(ctx)
	if err != nil {
		return err
	}

	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		// QQ 网关单帧可能较大（含图片消息），放宽读取上限。
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return fmt.Errorf("连接 QQ 网关失败: %w", err)
	}
	conn.SetReadLimit(8 * 1024 * 1024)

	g.mu.Lock()
	g.conn = conn
	g.mu.Unlock()

	// 连接断开时释放心跳。
	defer func() {
		g.mu.Lock()
		if g.hbCancel != nil {
			g.hbCancel()
			g.hbCancel = nil
		}
		g.conn = nil
		g.ready = false
		g.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		readCtx, cancel := context.WithCancel(ctx)
		_, data, err := conn.Read(readCtx)
		cancel()

		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("读取网关消息失败: %w", err)
		}

		if err := g.handlePayload(ctx, data); err != nil {
			g.log.Warn("处理网关消息失败", "err", err)
		}
	}
}

// gatewayPayload 是网关帧结构。
type gatewayPayload struct {
	Op int             `json:"op"`
	D  json.RawMessage `json:"d"`
	S  int64           `json:"s"`
	T  string          `json:"t"`
}

// handlePayload 处理一条网关帧。
// 对应插件 _handle_gateway_payload。
func (g *Gateway) handlePayload(ctx context.Context, data []byte) error {
	var p gatewayPayload
	if err := json.Unmarshal(data, &p); err != nil {
		return fmt.Errorf("解析网关帧失败: %w", err)
	}

	switch p.Op {
	case opHello:
		var hello struct {
			HeartbeatInterval float64 `json:"heartbeat_interval"`
		}
		if err := json.Unmarshal(p.D, &hello); err != nil {
			return fmt.Errorf("解析 Hello 失败: %w", err)
		}
		if hello.HeartbeatInterval <= 0 {
			return fmt.Errorf("QQ 网关心跳间隔无效: %v", hello.HeartbeatInterval)
		}

		// 先启动心跳，再决定 identify 还是 resume。
		g.startHeartbeat(ctx, time.Duration(hello.HeartbeatInterval)*time.Millisecond)

		g.mu.Lock()
		hasSession := g.sessionID != "" && g.seq > 0
		sessionID := g.sessionID
		seq := g.seq
		g.mu.Unlock()

		if hasSession {
			g.log.Info("QQ 网关尝试恢复会话", "session", sessionID)
			return g.send(ctx, map[string]any{
				"op": opResume,
				"d": map[string]any{
					"token":      "QQBot " + g.token(ctx),
					"session_id": sessionID,
					"seq":        seq,
				},
			})
		}

		return g.send(ctx, map[string]any{
			"op": opIdentify,
			"d": map[string]any{
				"token":   "QQBot " + g.token(ctx),
				"intents": g.intents,
				"shard":   []int{0, 1},
			},
		})

	case opDispatch:
		return g.handleDispatch(p)

	case opHeartbeat:
		// 服务端要求立即心跳。
		return g.sendHeartbeat(ctx)

	case opHeartbeatACK:
		// 心跳已被服务端确认：置位，下一拍心跳再清掉。
		// 对齐参考实现 plugin.py:999-1000 的 `self._heartbeat_ack = True`。
		g.hbAck.Store(true)

	case opReconnect:
		// 服务端要求重连：非优雅路径，不等关闭握手。
		g.log.Info("QQ 网关要求重连")
		g.closeConnNow()
		return nil

	case opInvalidSession:
		// op 9 的 d=true 表示**会话可恢复**。
		//
		// 对齐参考实现 plugin.py:1001-1005：
		//
		//	elif op in {7, 9}:
		//	    if op == 9 and data is not True:
		//	        # INVALID_SESSION 的 d=true 允许恢复；
		//	        # 不可恢复时才重新鉴权和 Identify。
		//	        self._reset_gateway_session()
		//	        self._invalidate_token()
		//
		// 我们原来无条件清 sessionID/seq，于是每次 op 9 都重走 identify：
		// 多一次 QUIC/TLS + identify 握手，而且丢掉了 resume 的补发能力。
		sessionID, _ := g.sessionState()
		if isRecoverableInvalidSession(p.D) {
			g.log.Info("QQ 网关会话无效但可恢复，仅重建连接",
				"session", sessionID)
			g.closeConnNow()
			return nil
		}
		g.log.Warn("QQ 网关会话不可恢复，将重新鉴权并失效凭证", "session", sessionID)
		g.resetSession()
		g.client.InvalidateToken()
		g.closeConnNow()
		return nil
	}
	return nil
}

// isRecoverableInvalidSession 判断 op 9 的 d 是否为 true（可恢复）。
//
// d 是原始 JSON，可能是 true、也可能是 "true" 字符串，
// 所以要 trim 后比较而不是直接比字节。
func isRecoverableInvalidSession(d json.RawMessage) bool {
	s := strings.TrimSpace(string(d))
	return s == "true" || s == `"true"`
}

// sessionState 读当前恢复游标。
func (g *Gateway) sessionState() (string, int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sessionID, g.seq
}

// handleDispatch 处理事件分发。
func (g *Gateway) handleDispatch(p gatewayPayload) error {
	g.mu.Lock()
	if p.S > 0 {
		g.seq = p.S
	}
	g.mu.Unlock()

	switch p.T {
	case eventReady:
		var ready struct {
			SessionID string `json:"session_id"`
			User      struct {
				ID       string `json:"id"`
				Username string `json:"username"`
			} `json:"user"`
		}
		if err := json.Unmarshal(p.D, &ready); err != nil {
			return fmt.Errorf("解析 READY 失败: %w", err)
		}
		if ready.SessionID == "" || ready.User.ID == "" {
			return fmt.Errorf("QQ 网关 READY 缺少账号或会话 ID")
		}

		g.mu.Lock()
		g.sessionID = ready.SessionID
		g.botID = ready.User.ID
		g.botName = ready.User.Username
		g.ready = true
		g.mu.Unlock()

		g.log.Info("QQ 网关已就绪", "bot", ready.User.Username, "id", ready.User.ID)
		return nil

	case eventResumed:
		g.mu.Lock()
		g.ready = true
		g.mu.Unlock()
		g.log.Info("QQ 网关会话已恢复")
		return nil
	}

	if !IsMessageEvent(p.T) {
		return nil
	}

	g.mu.Lock()
	ready := g.ready
	g.mu.Unlock()
	if !ready {
		// Resume 的补发事件先于 RESUMED 到达，补发事件本身就说明已恢复。
		g.mu.Lock()
		g.ready = true
		g.mu.Unlock()
	}

	if g.onEvent != nil {
		g.onEvent(GatewayEvent{
			Type:     p.T,
			Data:     p.D,
			Sequence: p.S,
		})
	}
	return nil
}

// startHeartbeat 启动心跳协程。
func (g *Gateway) startHeartbeat(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}

	g.mu.Lock()
	if g.hbCancel != nil {
		g.hbCancel()
	}
	hbCtx, cancel := context.WithCancel(ctx)
	g.hbCancel = cancel
	g.mu.Unlock()

	// 刚开始就当「已确认」：否则第一拍一定会因为还没收到过 ack 而误判
	// 成半开连接。参考实现也是在建任务前 `self._heartbeat_ack = True`
	// （plugin.py:944）。
	g.hbAck.Store(true)

	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				// 上一拍没被 ack 就重连。
				//
				// 对齐参考实现 plugin.py:1018-1022：
				//
				//	if not self._heartbeat_ack:
				//	    self.ctx.logger.warning("QQ 网关心跳未确认，重新建立连接")
				//	    await self._ws.close()
				//	    return
				//	self._heartbeat_ack = False
				//
				// 顺序不能反：先判 ack（上一拍的结果），再清位、再发新的一拍。
				// 反过来就等于「发了才清、清完立刻判」，永远判不到
				// （这一拍刚发出去，ack 还没回来）。
				if !g.hbAck.Load() {
					g.log.Warn("QQ 网关心跳未确认，重新建立连接")
					g.closeConnNow()
					return
				}
				g.hbAck.Store(false)
				if err := g.sendHeartbeat(hbCtx); err != nil {
					g.log.Debug("发送心跳失败", "err", err)
				}
			}
		}
	}()
}

func (g *Gateway) sendHeartbeat(ctx context.Context) error {
	g.mu.Lock()
	seq := g.seq
	g.mu.Unlock()
	return g.send(ctx, map[string]any{"op": opHeartbeat, "d": seq})
}

// send 发送一帧。
func (g *Gateway) send(ctx context.Context, payload any) error {
	g.mu.Lock()
	conn := g.conn
	g.mu.Unlock()

	if conn == nil {
		return fmt.Errorf("QQ WebSocket 未连接")
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return conn.Write(writeCtx, websocket.MessageText, raw)
}

// token 拿访问凭证，失败时返回空串（后续发送会因为鉴权失败暴露问题）。
func (g *Gateway) token(ctx context.Context) string {
	t, err := g.client.Token(ctx)
	if err != nil {
		g.log.Warn("获取网关鉴权 token 失败", "err", err)
		return ""
	}
	return t
}

// closeConnNow 立即断开，不做关闭握手。
//
// 对应参考实现 aiohttp 的 `ws.close()`（不阻塞事件循环）。
//
// 为什么非优雅路径必须用它：coder/websocket 的 Close 会走完整握手
// （写 close 帧最多 5 秒 + 等对端 close 帧最多 5 秒 +
// waitGoroutines 最多 15 秒）。opReconnect / opInvalidSession /
// 心跳未确认都是「连接已经不可信，赶紧换一条」的场景，等这段毫无收益；
// Stop 更是在进程退出路径上，等 25 秒会直接变成用户可见的「关不掉」。
//
// 正常断开（connect 的 defer）仍用 Close：那条路上对端是健康的，
// 走握手才能让对方立刻知道我们走了。
func (g *Gateway) closeConnNow() {
	g.mu.Lock()
	conn := g.conn
	g.mu.Unlock()
	if conn != nil {
		_ = conn.CloseNow()
	}
}

// Stop 停止网关并等待心跳退出。
func (g *Gateway) Stop() {
	// 非优雅路径：进程要退出了，不等关闭握手。
	g.closeConnNow()
	g.wg.Wait()
}
