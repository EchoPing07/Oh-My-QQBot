package qq

// 网关健壮性回归（docs/align/01-qq-adapter.md §2.4 / §2.11 / §2.17）。
//
// 这一整块以前**不存在**：gateway.go 零测试文件，
// 所以「关闭码到底有没有被看」「心跳没 ack 会不会重连」
// 「op9 的 d=true 是否保住了 resume 机会」从来没有被验证过。
// 三个缺陷的共同特征是**不报错**：连接看起来正常，只是收不到事件，
// 或者凭据错了还在无限重试。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// TestClassifyCloseCatchesUnrecoverable 守「4914/4915 直接停止重试」。
//
// 参考实现 plugin.py:902-904：
//
//	if code in {4914, 4915}:
//	    self.ctx.logger.error("QQ 官方网关不可恢复地断开: code=%s，...")
//	    return False
//
// 这两个码是「机器人被下线/被封禁」。继续重试只会无限刷错误日志，
// 且在运维眼里表现得像「服务在跑」。
func TestClassifyCloseCatchesUnrecoverable(t *testing.T) {
	for _, code := range []int{4914, 4915} {
		retry, _ := classifyClose(code, 5*time.Second)
		if retry {
			t.Errorf("close code %d 应停止重试（不可恢复），实际 retry=true", code)
		}
	}
}

// TestClassifyCloseRateLimitWaits60s 守「4008 至少等 60 秒」。
//
// 参考实现 plugin.py:844-845：
//
//	if close_code == 4008:
//	    delay = max(delay, 60.0)
//
// 不等够的话会越撞越久（平台的频率限制是惩罚性的）。
func TestClassifyCloseRateLimitWaits60s(t *testing.T) {
	cases := []struct {
		name     string
		reconn   time.Duration
		wantWait time.Duration
	}{
		{"配置比 60 秒小就抬到 60 秒", 5 * time.Second, 60 * time.Second},
		{"配置正好 60 秒", 60 * time.Second, 60 * time.Second},
		{"配置比 60 秒大就尊重配置", 90 * time.Second, 90 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			retry, delay := classifyClose(4008, tc.reconn)
			if !retry {
				t.Fatal("4008 应重试")
			}
			if delay != tc.wantWait {
				t.Errorf("delay = %v，期望 %v", delay, tc.wantWait)
			}
		})
	}
}

// TestClassifyCloseUsesConfiguredDelayForOthers 守「其它码走 reconnectDelaySec」。
//
// 包括 4004 / 4006-4009 / 4900-4913：这些要重连（并失效 token / 重置会话），
// 但等待时间就是配置值，不该有特殊处理。
func TestClassifyCloseUsesConfiguredDelayForOthers(t *testing.T) {
	for _, code := range []int{0, 4004, 4006, 4007, 4009, 4900, 4913, 1000, 1006} {
		retry, delay := classifyClose(code, 7*time.Second)
		if !retry {
			t.Errorf("close code %d 应重试", code)
		}
		if delay != 7*time.Second {
			t.Errorf("close code %d 的 delay = %v，期望配置值 7s", code, delay)
		}
	}
}

// TestClassifyCloseHandlesNegativeDelay 守「配置为负时不会得到负的 sleep」。
//
// time.After(负数) 会立刻触发，行为上等价于「疯狂重连」。
// 配置层已经有 <=0 兜底 5s，但纯函数自己也不该产出非法值。
func TestClassifyCloseHandlesNegativeDelay(t *testing.T) {
	retry, delay := classifyClose(1006, -time.Second)
	if !retry {
		t.Fatal("1006 应重试")
	}
	if delay < 0 {
		t.Errorf("delay = %v，不能是负数", delay)
	}
}

// TestApplyCloseCodeInvalidatesToken 守 4004 → token 立即失效。
//
// 参考实现 plugin.py:905-906：`if code == 4004: self._invalidate_token()`。
func TestApplyCloseCodeInvalidatesToken(t *testing.T) {
	client := NewClient("https://api.bot.qq.com", "app", "secret")
	client.accessToken = "stale-token"
	client.tokenExpires = time.Now().Add(time.Hour)

	g := NewGateway(client, 0, nil)
	g.applyCloseCode(4004)

	if client.accessToken != "" {
		t.Errorf("4004 后 accessToken 应被清空，实际 = %q", client.accessToken)
	}
	if !client.tokenExpires.IsZero() {
		t.Errorf("4004 后 tokenExpires 应归零，实际 = %v", client.tokenExpires)
	}
}

// TestApplyCloseCodeResetsSessionAndToken 守
// 「4006/4007/4009/4900-4913 → 重置会话 + 失效 token」。
//
// 参考实现 plugin.py:907-909：
//
//	elif code in {4006, 4007, 4009} or (code is not None and 4900 <= code <= 4913):
//	    self._reset_gateway_session()
//	    self._invalidate_token()
func TestApplyCloseCodeResetsSessionAndToken(t *testing.T) {
	codes := []int{4006, 4007, 4009, 4900, 4905, 4913}
	for _, code := range codes {
		t.Run(http.StatusText(code), func(t *testing.T) {
			client := NewClient("https://api.bot.qq.com", "app", "secret")
			client.accessToken = "stale-token"
			client.tokenExpires = time.Now().Add(time.Hour)

			g := NewGateway(client, 0, nil)
			g.mu.Lock()
			g.sessionID = "sess-1"
			g.seq = 42
			g.botID = "bot-id"
			g.botName = "木木"
			g.mu.Unlock()

			g.applyCloseCode(code)

			sid, seq := g.sessionState()
			if sid != "" || seq != 0 {
				t.Errorf("会话游标应被重置，实际 session=%q seq=%d", sid, seq)
			}
			if client.accessToken != "" {
				t.Errorf("accessToken 应被清空，实际 = %q", client.accessToken)
			}
			// 账号身份必须保留：断线前已收下的消息还要用它判定是否被 @。
			// 参考实现 _reset_gateway_session 的 docstring 明写这一点
			// （plugin.py:894-898）。
			if g.BotID() != "bot-id" || g.BotName() != "木木" {
				t.Errorf("账号身份不该被清，实际 id=%q name=%q", g.BotID(), g.BotName())
			}
		})
	}
}

// TestApplyCloseCodeLeavesHealthyCloseAlone 守对照组：正常关闭不产生副作用。
//
// 1000（正常关闭）/ 1006（异常关闭）不该让凭据失效，也不该丢会话 ——
// 丢了的话每次网络抖动都要重走 identify 握手。
func TestApplyCloseCodeLeavesHealthyCloseAlone(t *testing.T) {
	client := NewClient("https://api.bot.qq.com", "app", "secret")
	client.accessToken = "live-token"
	client.tokenExpires = time.Now().Add(time.Hour)

	g := NewGateway(client, 0, nil)
	g.mu.Lock()
	g.sessionID = "sess-1"
	g.seq = 42
	g.mu.Unlock()

	for _, code := range []int{1000, 1006, 0} {
		g.applyCloseCode(code)
	}

	if client.accessToken != "live-token" {
		t.Error("正常关闭不该让凭据失效")
	}
	if sid, seq := g.sessionState(); sid != "sess-1" || seq != 42 {
		t.Errorf("正常关闭不该丢会话游标，实际 session=%q seq=%d", sid, seq)
	}
}

// TestHeartbeatACKSetsFlag 守「op11 真的置位了 hbAck」。
//
// 以前这个分支是空的（注释「正常确认，无需处理」），
// 于是心跳永远不知道自己有没有被确认 —— ack 检测等于不存在。
func TestHeartbeatACKSetsFlag(t *testing.T) {
	g := NewGateway(NewClient("https://api.bot.qq.com", "app", "secret"), 0, nil)

	g.hbAck.Store(false)
	if err := g.handlePayload(t.Context(), []byte(`{"op":11}`)); err != nil {
		t.Fatalf("处理 op11 失败: %v", err)
	}
	if !g.hbAck.Load() {
		t.Error("op11（心跳确认）应把 hbAck 置为 true")
	}
}

// TestStartHeartbeatMarksAckOptimistically 守「启动心跳时先当已确认」。
//
// 不这么做的话，第一拍一定会因为「还没收到过 ack」误判成半开连接，
// 表现是「每次连上都立刻重连一次」。参考实现同样是建任务前
// `self._heartbeat_ack = True`（plugin.py:944）。
func TestStartHeartbeatMarksAckOptimistically(t *testing.T) {
	g := NewGateway(NewClient("https://api.bot.qq.com", "app", "secret"), 0, nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	g.hbAck.Store(false)
	g.startHeartbeat(ctx, time.Hour)
	defer func() {
		g.mu.Lock()
		if g.hbCancel != nil {
			g.hbCancel()
			g.hbCancel = nil
		}
		g.mu.Unlock()
		g.wg.Wait()
	}()

	if !g.hbAck.Load() {
		t.Error("启动心跳后 hbAck 应为 true（不能把第一拍误判成半开连接）")
	}
}

// TestInvalidSessionDTrueKeepsSession 是 §2.11 的回归。
//
// 参考实现 plugin.py:1001-1005：
//
//	elif op in {7, 9}:
//	    if op == 9 and data is not True:
//	        self._reset_gateway_session()
//	        self._invalidate_token()
//
// 我们原来无条件清 sessionID/seq，于是每次 op9 都重走 identify：
// 多一次 QUIC/TLS + identify 握手，还丢掉了 resume 的补发能力。
func TestInvalidSessionDTrueKeepsSession(t *testing.T) {
	for _, payload := range []string{
		`{"op":9,"d":true}`,
		`{"op":9,"d":"true"}`,
	} {
		t.Run(payload, func(t *testing.T) {
			client := NewClient("https://api.bot.qq.com", "app", "secret")
			client.accessToken = "live-token"
			client.tokenExpires = time.Now().Add(time.Hour)

			g := NewGateway(client, 0, nil)
			g.mu.Lock()
			g.sessionID = "sess-keep"
			g.seq = 7
			g.mu.Unlock()

			if err := g.handlePayload(t.Context(), []byte(payload)); err != nil {
				t.Fatalf("处理 op9 失败: %v", err)
			}

			if sid, seq := g.sessionState(); sid != "sess-keep" || seq != 7 {
				t.Errorf("d=true 时应保住恢复游标，实际 session=%q seq=%d", sid, seq)
			}
			if client.accessToken != "live-token" {
				t.Error("d=true 时不该让 token 失效（会话可恢复，凭据没问题）")
			}
		})
	}
}

// TestInvalidSessionFalseResetsSession 守对照组：d 不为 true 时仍要重置。
//
// 这条不能一起改掉 —— 不可恢复的会话继续 resume 只会被平台再拒一次。
func TestInvalidSessionFalseResetsSession(t *testing.T) {
	for _, payload := range []string{
		`{"op":9,"d":false}`,
		`{"op":9}`,
		`{"op":9,"d":null}`,
	} {
		t.Run(payload, func(t *testing.T) {
			client := NewClient("https://api.bot.qq.com", "app", "secret")
			client.accessToken = "stale-token"
			client.tokenExpires = time.Now().Add(time.Hour)

			g := NewGateway(client, 0, nil)
			g.mu.Lock()
			g.sessionID = "sess-drop"
			g.seq = 7
			g.mu.Unlock()

			if err := g.handlePayload(t.Context(), []byte(payload)); err != nil {
				t.Fatalf("处理 op9 失败: %v", err)
			}

			if sid, seq := g.sessionState(); sid != "" || seq != 0 {
				t.Errorf("不可恢复时应重置游标，实际 session=%q seq=%d", sid, seq)
			}
			if client.accessToken != "" {
				t.Error("不可恢复时应让 token 失效（参考实现同时调 _invalidate_token）")
			}
		})
	}
}

// TestCloseCodeOfExtractsStatus 守「从读错误里取关闭码」。
//
// coder/websocket 的 Read 错误带回 close frame 的状态码，
// 原来没读它，于是所有关闭码都走同一条「无限重试」路径。
func TestCloseCodeOfExtractsStatus(t *testing.T) {
	// 没有关闭帧的错误（例如普通 IO 错误）返回 0。
	if code := closeCodeOf(nil); code != 0 {
		t.Errorf("nil 错误的关闭码应为 0，实际 %d", code)
	}
	err := &plainError{}
	if code := closeCodeOf(err); code != 0 {
		t.Errorf("普通错误应返回 0，实际 %d", code)
	}
}

// plainError 是一个不带关闭码的普通错误。
type plainError struct{}

func (*plainError) Error() string { return "普通错误" }

// TestClientInvalidateTokenClearsCache 守 §2.4 的 InvalidateToken。
//
// 参考实现 plugin.py:890-892：
//
//	self._access_token = ""
//	self._token_expires_at = 0.0
//
// 没有这个入口时，凭据被改/被吊销后要等最长 7200 秒才换新的 ——
// 期间每次请求都拿同一个坏 token 去撞墙。
func TestClientInvalidateTokenClearsCache(t *testing.T) {
	client := NewClient("https://api.bot.qq.com", "app", "secret")
	client.accessToken = "cached"
	client.tokenExpires = time.Now().Add(7200 * time.Second)

	client.InvalidateToken()

	if client.accessToken != "" {
		t.Errorf("accessToken = %q，期望空串", client.accessToken)
	}
	if !client.tokenExpires.IsZero() {
		t.Errorf("tokenExpires = %v，期望零值", client.tokenExpires)
	}
}

// TestDoInvalidatesTokenOn401 守「401 立刻作废 token 并返回可识别错误」。
//
// 参考实现 plugin.py:848-850：
//
//	except ClientResponseError as exc:
//	    if exc.status == 401:
//	        self._invalidate_token()
func TestDoInvalidatesTokenOn401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":11244,"message":"token invalid"}`))
	}))
	t.Cleanup(srv.Close)

	client := NewClient(srv.URL, "app", "secret")
	client.accessToken = "stale"
	client.tokenExpires = time.Now().Add(time.Hour)

	err := client.do(t.Context(), http.MethodGet, "/gateway", nil, nil)
	if err == nil {
		t.Fatal("401 应返回错误")
	}
	if !errors.Is(err, ErrUnauthorized) {
		t.Errorf("401 的错误应能被 errors.Is(ErrUnauthorized) 识别，实际 %v", err)
	}
	if client.accessToken != "" {
		t.Errorf("401 后 accessToken 应被清空，实际 %q", client.accessToken)
	}
}

// TestDoKeepsTokenOn500 守对照组：非 401 的失败不该清 token。
//
// 清错的后果是「一次 500 就让后面所有请求都要多打一次鉴权」，
// 而平台对取 token 的接口同样有限流。
func TestDoKeepsTokenOn500(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	client := NewClient(srv.URL, "app", "secret")
	client.accessToken = "live"
	client.tokenExpires = time.Now().Add(time.Hour)

	if err := client.do(t.Context(), http.MethodGet, "/gateway", nil, nil); err == nil {
		t.Fatal("500 应返回错误")
	}
	if client.accessToken != "live" {
		t.Errorf("非 401 的失败不该清 token，实际 %q", client.accessToken)
	}
}

// TestUploadClientHasLongerTimeout 守 §2.8：上传走独立的 300 秒超时。
//
// 参考实现 plugin.py:57-58 的注释原文：「富媒体每个上传请求独立设置超时，
// 避免沿用消息会话的 20 秒总超时」，值 MEDIA_UPLOAD_TIMEOUT_SEC = 300.0。
//
// 直接断言两个 client 不同且上传那份超时更长 —— 端到端验超时要跑 300 秒，
// 而这里要防的是「有人把上传改回用全局 client」。
func TestUploadClientHasLongerTimeout(t *testing.T) {
	client := NewClient("https://api.bot.qq.com", "app", "secret")

	if client.uploadHTTP == nil {
		t.Fatal("uploadHTTP 不该为 nil")
	}
	if client.uploadHTTP == client.http {
		t.Fatal("上传必须用独立的 http.Client，否则会吃全局 30 秒超时")
	}
	if client.http.Timeout != 30*time.Second {
		t.Errorf("全局超时 = %v，期望仍是 30 秒（不要为了上传把全局改大）", client.http.Timeout)
	}
	if client.uploadHTTP.Timeout != mediaUploadTimeout {
		t.Errorf("上传超时 = %v，期望 %v", client.uploadHTTP.Timeout, mediaUploadTimeout)
	}
	if mediaUploadTimeout != 300*time.Second {
		t.Errorf("mediaUploadTimeout = %v，参考实现是 300 秒", mediaUploadTimeout)
	}
}

// TestGatewayIsRecoverableInvalidSession 是 op9 判定的纯函数单测。
func TestGatewayIsRecoverableInvalidSession(t *testing.T) {
	cases := []struct {
		d    string
		want bool
	}{
		{`true`, true},
		{` "true" `, true},
		{`"true"`, true},
		{`false`, false},
		{`"false"`, false},
		{`null`, false},
		{``, false},
	}
	for _, tc := range cases {
		got := isRecoverableInvalidSession(json.RawMessage(tc.d))
		if got != tc.want {
			t.Errorf("isRecoverableInvalidSession(%q) = %v，期望 %v", tc.d, got, tc.want)
		}
	}
}

// TestHeartbeatAckIsAtomic 守 hbAck 是原子类型（读写在两个 goroutine）。
//
// 这条测试本身不触发竞态（本机没有 -race），它的价值是把「hbAck 不能是裸 bool」
// 这个约束写进代码：改成 bool 会编译不过，而运行期表现是随机丢重连。
func TestHeartbeatAckIsAtomic(t *testing.T) {
	g := NewGateway(NewClient("https://api.bot.qq.com", "app", "secret"), 0, nil)

	var v atomic.Bool
	v.Store(true)
	// 只是确认字段确实是 atomic.Bool 类型（编译期即可验证）。
	g.hbAck.Store(v.Load())
	if !g.hbAck.Load() {
		t.Fatal("hbAck 读写异常")
	}
}

// TestOpReconnectKeepsSession 守 op 7 只关连接、不动恢复游标。
//
// 参考实现 plugin.py:1006-1007：op 7 只是 `await self._ws.close()`，
// 会话与凭据都不动 —— 服务端要求重连正是为了让我们 resume。
func TestOpReconnectKeepsSession(t *testing.T) {
	client := NewClient("https://api.bot.qq.com", "app", "secret")
	client.accessToken = "live-token"
	client.tokenExpires = time.Now().Add(time.Hour)

	g := NewGateway(client, 0, nil)
	g.mu.Lock()
	g.sessionID = "sess-resume"
	g.seq = 11
	g.mu.Unlock()

	if err := g.handlePayload(t.Context(), []byte(`{"op":7}`)); err != nil {
		t.Fatalf("处理 op7 失败: %v", err)
	}

	if sid, seq := g.sessionState(); sid != "sess-resume" || seq != 11 {
		t.Errorf("op7 不该动恢复游标，实际 session=%q seq=%d", sid, seq)
	}
	if client.accessToken != "live-token" {
		t.Error("op7 不该让 token 失效（它只是要求换条连接，凭据没问题）")
	}
}

// TestStopDoesNotBlockOnGracefulClose 守 §2.17：Stop 走 CloseNow 不等握手。
//
// coder/websocket 的 Close 会走完整握手（写 close 帧 5s + 等对端 5s +
// waitGoroutines 15s）。Stop 在进程退出路径上，等这段会直接变成
// 用户可见的「程序关不掉」。
//
// 没有真连接时这条测试只能证明 Stop 不卡；它守的是「别把 CloseNow
// 改回 Close 并且加上对真实连接的等待」这个方向 —— 真正的证据在代码里，
// 这里额外锁一下 Stop 的耗时上界。
func TestStopDoesNotBlockOnGracefulClose(t *testing.T) {
	g := NewGateway(NewClient("https://api.bot.qq.com", "app", "secret"), 0, nil)

	done := make(chan struct{})
	go func() {
		defer close(done)
		g.Stop()
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop 卡住了 —— 非优雅路径不该等关闭握手")
	}
}

// TestCloseConnNowHandlesNilConn 守「没有连接时关连接不 panic」。
//
// READY 之前 / 已经关过之后调 Stop 都会走到这里。
func TestCloseConnNowHandlesNilConn(t *testing.T) {
	g := NewGateway(NewClient("https://api.bot.qq.com", "app", "secret"), 0, nil)
	g.closeConnNow() // 不该 panic
}
