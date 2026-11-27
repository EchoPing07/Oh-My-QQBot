// Command liveui 用真实 headless Chrome 核对**已部署**的 WebUI。
//
// # 为什么不复用 tools/uicheck
//
// uicheck 自己起一个 web.NewServer、塞假数据、在本机跑，验的是「代码对不对」。
// 它验不到的一类问题是：**部署到目标机上的那个二进制，页面到底能不能用**。
// 本轮就真出过一次 —— 二进制里前端资源全在，但集成页取的是注册快照，
// 上线后显示「不限账号」，本地 uicheck 因为是假数据所以全绿。
//
// 所以这个工具只做一件事：指向一个已经在跑的 URL，用真浏览器断言真实数据。
// 它不塞假数据、不改服务状态，只登录然后看。
//
// 用法：
//
//	go run ./tools/liveui -base http://192.168.8.4:7800 -password ******
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const cdpPort = 9337

var (
	base     = flag.String("base", "http://127.0.0.1:7800", "目标 WebUI 地址")
	password = flag.String("password", "", "登录密码")
	chrome   = flag.String("chrome", `C:\Program Files\Google\Chrome\Application\chrome.exe`, "Chrome 路径")
)

func main() {
	flag.Parse()
	if *password == "" {
		fmt.Println("必须用 -password 指定 WebUI 密码")
		os.Exit(2)
	}

	cookie := login()
	dir, err := os.MkdirTemp("", "liveui")
	must(err)
	defer os.RemoveAll(dir)

	cmd := exec.Command(*chrome,
		"--headless=new", "--disable-gpu", "--no-first-run",
		"--no-default-browser-check",
		fmt.Sprintf("--remote-debugging-port=%d", cdpPort),
		"--user-data-dir="+filepath.Join(dir, "chrome"),
		"about:blank")
	must(cmd.Start())
	defer func() { _ = cmd.Process.Kill() }()

	c := dialCDP()
	defer c.close()

	c.mustCall("Network.enable", map[string]any{})
	c.mustCall("Page.enable", map[string]any{})
	c.mustCall("Network.setCookie", map[string]any{
		"name": "omq_session", "value": cookie,
		"domain": hostOf(*base), "path": "/",
	})

	fails := 0
	check := func(name string, ok bool) {
		if ok {
			fmt.Println("  OK   " + name)
		} else {
			fmt.Println("  FAIL " + name)
			fails++
		}
	}

	// 每页取 innerText，断言真实数据而非静态文案。
	texts := map[string]string{}
	for _, tab := range []string{"adapters", "plugins", "capabilities"} {
		texts[tab] = c.navigate(fmt.Sprintf("%s/#/integrations?tab=%s", *base, tab))
	}

	fmt.Println("\n【适配器页】")
	a := texts["adapters"]
	fmt.Println(indent(a, 12))
	// 这三条正是 2026-11-26 线上真实出过的问题：显示「不限账号」+ qq:*:*。
	check("显示网关回填的真实账号 7246569821734997014", strings.Contains(a, "7246569821734997014"))
	check("显示完整路由键 qq:7246569821734997014:*", strings.Contains(a, "qq:7246569821734997014:*"))
	check("没有退化成「不限账号」", !strings.Contains(a, "不限账号"))
	check("显示驱动 ID qq.official", strings.Contains(a, "qq.official"))

	fmt.Println("\n【插件页】")
	p := texts["plugins"]
	fmt.Println(indent(p, 12))
	check("显示 builtin.tools", strings.Contains(p, "builtin.tools"))
	check("显示内置工具集", strings.Contains(p, "内置工具集"))
	// 前端把 plugin.State 翻成中文徽章（ready → 就绪）。
	// 这里断言中文，不能断言 "ready" —— 那是后端口径，界面上不该出现。
	check("状态显示为「就绪」（ready 的中文徽章）", strings.Contains(p, "就绪"))
	check("列出 reply 工具", strings.Contains(p, "reply"))
	check("列出 recall_message 工具", strings.Contains(p, "recall_message"))

	fmt.Println("\n【能力页】")
	cap := texts["capabilities"]
	fmt.Println(indent(cap, 12))
	check("显示总数 104", strings.Contains(cap, "104"))
	check("显示已接线 3", strings.Contains(cap, "3"))
	check("列出 send.text", strings.Contains(cap, "send.text"))
	check("有「不会伪造成功」说明", strings.Contains(cap, "不会伪造成功"))

	fmt.Println()
	if fails > 0 {
		fmt.Printf("线上浏览器检查：%d 项失败\n", fails)
		os.Exit(1)
	}
	fmt.Println("线上浏览器检查：全部通过")
}

// indent 给多行文本加缩进，便于阅读。
func indent(s string, n int) string {
	pad := strings.Repeat(" ", n)
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := range lines {
		lines[i] = pad + strings.TrimRight(lines[i], " ")
	}
	return strings.Join(lines, "\n")
}

// hostOf 从 URL 里取主机名，给 CDP 的 setCookie 用。
func hostOf(u string) string {
	s := strings.TrimPrefix(strings.TrimPrefix(u, "http://"), "https://")
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, ':'); i >= 0 {
		s = s[:i]
	}
	return s
}

// login 登录并取回 omq_session 的值。
func login() string {
	out, err := exec.Command("curl", "-s", "-i", "-X", "POST",
		*base+"/api/login",
		"-H", "Content-Type: application/json",
		"-d", fmt.Sprintf(`{"password":%q}`, *password)).Output()
	must(err)

	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(strings.ToLower(line), "set-cookie:") {
			continue
		}
		rest := strings.TrimSpace(line[len("set-cookie:"):])
		kv := strings.SplitN(strings.SplitN(rest, ";", 2)[0], "=", 2)
		if len(kv) == 2 && kv[0] == "omq_session" {
			return kv[1]
		}
	}
	fmt.Println("登录失败，没拿到 omq_session：")
	fmt.Println(string(out))
	os.Exit(1)
	return ""
}

/* ---------- 最小 CDP 客户端（与 tools/uicheck 同一实现思路） ---------- */

type cdpConn struct {
	ws   *websocket.Conn
	mu   sync.Mutex
	next int
}

func dialCDP() *cdpConn {
	var url string
	for i := 0; i < 40; i++ {
		out, _ := exec.Command("curl", "-s",
			fmt.Sprintf("http://127.0.0.1:%d/json/list", cdpPort)).Output()
		var list []struct {
			Type                 string `json:"type"`
			WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
		}
		if json.Unmarshal(out, &list) == nil {
			for _, t := range list {
				if t.Type == "page" && t.WebSocketDebuggerURL != "" {
					url = t.WebSocketDebuggerURL
				}
			}
		}
		if url != "" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if url == "" {
		panic("连不上 Chrome CDP")
	}

	conn, _, err := websocket.Dial(context.Background(), url, nil)
	must(err)
	conn.SetReadLimit(64 << 20)
	return &cdpConn{ws: conn}
}

func (c *cdpConn) close() { _ = c.ws.Close(websocket.StatusNormalClosure, "") }

func (c *cdpConn) call(method string, params any) (map[string]any, error) {
	c.mu.Lock()
	c.next++
	id := c.next
	c.mu.Unlock()

	msg, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err := c.ws.Write(context.Background(), websocket.MessageText, msg); err != nil {
		return nil, err
	}

	for {
		_, data, err := c.ws.Read(context.Background())
		if err != nil {
			return nil, err
		}
		var resp struct {
			ID     int            `json:"id"`
			Result map[string]any `json:"result"`
			Error  map[string]any `json:"error"`
		}
		if json.Unmarshal(data, &resp) != nil || resp.ID != id {
			continue
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("%s: %v", method, resp.Error)
		}
		return resp.Result, nil
	}
}

func (c *cdpConn) mustCall(method string, params any) map[string]any {
	r, err := c.call(method, params)
	must(err)
	return r
}

func (c *cdpConn) eval(expr string) string {
	r := c.mustCall("Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	res, _ := r["result"].(map[string]any)
	raw, _ := json.Marshal(res["value"])
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// navigate 跳到目标 URL 并等页面渲染完成，返回整页 innerText。
//
// 等待策略与 uicheck 一致，但**排除骨架屏**：骨架屏本身是非空文本，
// 如果只判断「非空」就会拿到骨架屏快照，然后所有断言都基于空页面失败。
func (c *cdpConn) navigate(u string) string {
	c.mustCall("Page.navigate", map[string]any{"url": u})
	deadline := time.Now().Add(20 * time.Second)
	last := ""
	for time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		text := c.eval("document.body.innerText")
		skeleton := c.eval("document.querySelectorAll('.skeleton').length")
		if skeleton == "0" && len(text) > 120 && text == last {
			return text
		}
		last = text
	}
	return c.eval("document.body.innerText")
}

func must(err error) {
	if err != nil {
		fmt.Println("出错:", err)
		os.Exit(1)
	}
}
