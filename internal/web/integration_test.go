package web

// 本文件守「集成」页接口 GET /api/integrations 的契约
// （docs/integrations-contract.md 第 2 节）。
//
// 全部用假实现：真实注册表要建 adapter.Driver、调 plugin.LoadAll、
// 接能力端口，那些属于 app 包的装配测试。这里只关心
// 「注册表给出这些数据时，接口返回什么形状」。
//
// 独立于 newTestEnv 建环境，是因为要往 Options 里塞三个 lister；
// helpers_test.go 的夹具不涉及注册表，本文件不修改它。

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/config"
)

// fakeAdapterLister 是 AdapterLister 的测试替身。
type fakeAdapterLister struct {
	items []AdapterInfo
}

func (f fakeAdapterLister) List() []AdapterInfo { return f.items }

// fakePluginLister 是 PluginLister 的测试替身。
type fakePluginLister struct {
	items []PluginInfo
}

func (f fakePluginLister) List() []PluginInfo { return f.items }

// fakeCapabilityLister 是 CapabilityLister 的测试替身。
//
// names 的顺序就是「权威清单顺序」，分组聚合必须照它，
// 与字典序无关 —— 这是契约里专门写过的一条。
type fakeCapabilityLister struct {
	total int
	wired []string
	names []string
}

func (f fakeCapabilityLister) Total() int      { return f.total }
func (f fakeCapabilityLister) Wired() []string { return f.wired }
func (f fakeCapabilityLister) Names() []string { return f.names }

// integrationEnv 是本文件专用的 HTTP 测试环境。
type integrationEnv struct {
	t      *testing.T
	ts     *httptest.Server
	client *http.Client
}

// newIntegrationEnv 用给定的 Options 起一个 httptest 服务器。
func newIntegrationEnv(t *testing.T, opts Options) *integrationEnv {
	t.Helper()

	if opts.Config == nil {
		opts.Config = config.Wrap(testConfig())
	}
	s := NewServer(opts)
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("创建 Cookie Jar 失败: %v", err)
	}
	client := ts.Client()
	client.Jar = jar

	env := &integrationEnv{t: t, ts: ts, client: client}
	return env
}

// get 发一次 GET，返回状态码与响应体。
func (e *integrationEnv) get(path string) (int, []byte) {
	e.t.Helper()

	req, err := http.NewRequest(http.MethodGet, e.ts.URL+path, nil)
	if err != nil {
		e.t.Fatalf("构造请求失败: %v", err)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("请求 %s 失败: %v", path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("读取 %s 响应失败: %v", path, err)
	}
	return resp.StatusCode, raw
}

// login 用测试密码登录，之后 client 自动带 Cookie。
func (e *integrationEnv) login() {
	e.t.Helper()

	payload, err := json.Marshal(map[string]string{"password": testPassword})
	if err != nil {
		e.t.Fatalf("编码登录请求失败: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, e.ts.URL+"/api/login", strings.NewReader(string(payload)))
	if err != nil {
		e.t.Fatalf("构造登录请求失败: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("登录请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("登录状态码 = %d，期望 200", resp.StatusCode)
	}
}

// fetchIntegrations 登录后取一次集成数据，返回原始 JSON 与解码结果。
func (e *integrationEnv) fetchIntegrations() ([]byte, integrationsResponse) {
	e.t.Helper()

	e.login()
	status, raw := e.get("/api/integrations")
	if status != http.StatusOK {
		e.t.Fatalf("状态码 = %d，期望 200，body=%s", status, raw)
	}

	var out integrationsResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		e.t.Fatalf("解析集成响应失败: %v，body=%s", err, raw)
	}
	return raw, out
}

// 1. 未鉴权访问必须 401。routes() 是手写注册，最容易漏 requireAuth
// （AGENTS.md 第 64 条）。
func TestIntegrationsRequiresAuth(t *testing.T) {
	env := newIntegrationEnv(t, Options{
		Adapters:     fakeAdapterLister{},
		Plugins:      fakePluginLister{},
		Capabilities: fakeCapabilityLister{},
	})

	status, raw := env.get("/api/integrations")
	if status != http.StatusUnauthorized {
		t.Fatalf("未鉴权状态码 = %d，期望 401，body=%s", status, raw)
	}
}

// 2. 假注册表的数据必须完整渲染，字段名与契约逐字一致。
func TestIntegrationsRendersAllFields(t *testing.T) {
	// 两个驱动共享同一条路由键、优先级不同：用来验证 primary 的区分度。
	// 第三个驱动独占另一条路由键：验证「单驱动路由键上 primary 恒为 true」。
	adapters := fakeAdapterLister{items: []AdapterInfo{
		{
			DriverID: "qq.official", Kind: "native", Platform: "qq",
			AccountID: "7246569821734997014", Scope: "", PluginID: "",
			Priority: 0,
			RouteKey: "qq:7246569821734997014:*", DedupeScope: "qq:7246569821734997014:*",
			Metadata: map[string]string{"region": "cn"},
		},
		{
			DriverID: "qq.official.alt", Kind: "native", Platform: "qq",
			AccountID: "7246569821734997014", Scope: "", PluginID: "",
			Priority: 5,
			RouteKey: "qq:7246569821734997014:*", DedupeScope: "qq:7246569821734997014:*",
			Metadata: nil, // 无元数据时必须渲染成 {}，不是 null
		},
		{
			DriverID: "webui.local", Kind: "local", Platform: "webui",
			AccountID: "", Scope: "console", PluginID: "builtin.webui",
			Priority: 3,
			RouteKey: "webui:*:console", DedupeScope: "webui:*:console",
			Metadata: map[string]string{},
		},
	}}

	plugins := fakePluginLister{items: []PluginInfo{
		{
			ID: "builtin.tools", Name: "内置工具集", Version: "1.0.0",
			State: "ready", Error: "",
			Components: []PluginComponent{
				{Name: "reply", ComponentType: "TOOL", Description: "回复消息", ChatScope: "all"},
				{Name: "wait", ComponentType: "TOOL", Description: "等待", ChatScope: "group"},
			},
		},
		{
			// 组件为空列表：必须渲染成 []，不是 null。
			ID: "builtin.empty", Name: "空插件", Version: "0.0.1",
			State: "discovered", Error: "",
			Components: []PluginComponent{},
		},
	}}

	caps := fakeCapabilityLister{
		total: 3,
		wired: []string{"send.image", "llm.generate"},
		names: []string{"send.text", "send.image", "llm.generate"},
	}

	env := newIntegrationEnv(t, Options{
		Adapters: adapters, Plugins: plugins, Capabilities: caps,
	})
	raw, out := env.fetchIntegrations()

	// 2a. 适配器总数与字段。
	if out.Adapters.Total != 3 {
		t.Errorf("adapters.total = %d，期望 3", out.Adapters.Total)
	}
	if len(out.Adapters.Items) != 3 {
		t.Fatalf("adapters.items 长度 = %d，期望 3", len(out.Adapters.Items))
	}

	first := out.Adapters.Items[0]
	if first.DriverID != "qq.official" {
		t.Errorf("driver_id = %q，期望 qq.official", first.DriverID)
	}
	if first.Kind != "native" {
		t.Errorf("kind = %q，期望 native", first.Kind)
	}
	if first.Platform != "qq" {
		t.Errorf("platform = %q，期望 qq", first.Platform)
	}
	if first.AccountID != "7246569821734997014" {
		t.Errorf("account_id = %q", first.AccountID)
	}
	if first.Scope != "" || first.PluginID != "" {
		t.Errorf("scope/plugin_id 期望空串，实际 %q / %q", first.Scope, first.PluginID)
	}
	if first.Priority != 0 {
		t.Errorf("priority = %d，期望 0", first.Priority)
	}
	if first.RouteKey != "qq:7246569821734997014:*" {
		t.Errorf("route_key = %q", first.RouteKey)
	}
	if first.DedupeScope != "qq:7246569821734997014:*" {
		t.Errorf("dedupe_scope = %q", first.DedupeScope)
	}
	if got := first.Metadata["region"]; got != "cn" {
		t.Errorf("metadata[region] = %q，期望 cn", got)
	}

	// 2b. primary：同路由键上优先级 5 的那个才是主驱动。
	if first.Primary {
		t.Error("qq.official 的 primary = true，但同路由键上有优先级更高的驱动")
	}
	if !out.Adapters.Items[1].Primary {
		t.Error("qq.official.alt 的 primary = false，它才是同路由键上优先级最高的")
	}
	// 独占路由键的驱动恒为 true。
	if !out.Adapters.Items[2].Primary {
		t.Error("webui.local 独占一条路由键，primary 必须为 true")
	}

	// 2c. metadata 无值时是 {}，不是 null（看原始 JSON：null 会以 null 出现）。
	var rawMap map[string]any
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		t.Fatalf("解析原始 JSON 失败: %v", err)
	}
	adsRaw, ok := rawMap["adapters"].(map[string]any)
	if !ok {
		t.Fatal("响应缺少 adapters 对象")
	}
	itemsRaw, ok := adsRaw["items"].([]any)
	if !ok || len(itemsRaw) != 3 {
		t.Fatalf("adapters.items 形状不对: %v", adsRaw["items"])
	}
	secondRaw, _ := itemsRaw[1].(map[string]any)
	if secondRaw == nil {
		t.Fatal("第二条适配器不是对象")
	}
	if secondRaw["metadata"] == nil {
		t.Error("metadata 为 nil 时必须渲染成 {}，绝不能是 null")
	}
	metaMap, ok := secondRaw["metadata"].(map[string]any)
	if !ok {
		t.Errorf("metadata 不是对象: %T", secondRaw["metadata"])
	} else if len(metaMap) != 0 {
		t.Errorf("metadata 期望空对象，实际 %v", metaMap)
	}

	// 校验契约里的字段名全部存在（防 json tag 笔误，AGENTS 第 62 条）。
	for _, key := range []string{
		"driver_id", "kind", "platform", "account_id", "scope", "plugin_id",
		"priority", "route_key", "dedupe_scope", "primary", "metadata",
	} {
		if _, exist := first2Map(itemsRaw[0])[key]; !exist {
			t.Errorf("适配器缺少字段 %q", key)
		}
	}

	// 2d. 插件。
	if out.Plugins.Total != 2 {
		t.Errorf("plugins.total = %d，期望 2", out.Plugins.Total)
	}
	p0 := out.Plugins.Items[0]
	if p0.ID != "builtin.tools" || p0.Name != "内置工具集" || p0.Version != "1.0.0" {
		t.Errorf("插件元信息不符: %+v", p0)
	}
	if p0.State != "ready" {
		t.Errorf("state = %q，期望 ready", p0.State)
	}
	if p0.ComponentCount != 2 {
		t.Errorf("component_count = %d，期望 2", p0.ComponentCount)
	}
	if len(p0.Components) != 2 {
		t.Fatalf("components 长度 = %d，期望 2", len(p0.Components))
	}
	c0 := p0.Components[0]
	if c0.Name != "reply" || c0.ComponentType != "TOOL" ||
		c0.Description != "回复消息" || c0.ChatScope != "all" {
		t.Errorf("组件字段不符: %+v", c0)
	}
	if p0.Components[1].ChatScope != "group" {
		t.Errorf("第二个组件 chat_scope = %q，期望 group", p0.Components[1].ChatScope)
	}

	// error 字段必须存在且是字符串。当前恒为空串（plugin.Registry
	// 没有暴露失败原因），所以不断言具体值，只断言形状。
	plugsRaw, _ := rawMap["plugins"].(map[string]any)
	if plugsRaw == nil {
		t.Fatal("响应缺少 plugins 对象")
	}
	pitemsRaw, _ := plugsRaw["items"].([]any)
	if len(pitemsRaw) != 2 {
		t.Fatalf("plugins.items 长度不对: %v", plugsRaw["items"])
	}
	p0Raw := first2Map(pitemsRaw[0])
	if v, exist := p0Raw["error"]; !exist {
		t.Error("插件缺少 error 字段")
	} else if _, isStr := v.(string); !isStr {
		t.Errorf("error 必须是字符串，实际 %T", v)
	}
	for _, key := range []string{"id", "name", "version", "state", "component_count", "components"} {
		if _, exist := p0Raw[key]; !exist {
			t.Errorf("插件缺少字段 %q", key)
		}
	}

	// 2e. 能力。
	if out.Capabilities.Total != 3 {
		t.Errorf("capabilities.total = %d，期望 3", out.Capabilities.Total)
	}

	// 原始 JSON 里所有数组字段都不能是 null。
	for _, bad := range []string{`"items":null`, `"components":null`, `"wired":null`,
		`"unwired":null`, `"groups":null`} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("响应里出现 null 数组：%s", bad)
		}
	}
}

// first2Map 把 any 断言成 map，失败时返回空 map（便于逐个字段断言）。
func first2Map(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// 3. 三个 lister 都返回空时，items 必须是 [] 而不是 null。
func TestIntegrationsEmptyRegistriesGiveEmptyArrays(t *testing.T) {
	env := newIntegrationEnv(t, Options{
		Adapters:     fakeAdapterLister{items: []AdapterInfo{}},
		Plugins:      fakePluginLister{items: []PluginInfo{}},
		Capabilities: fakeCapabilityLister{total: 0, wired: []string{}, names: []string{}},
	})
	raw, out := env.fetchIntegrations()

	// 原始 JSON 断言：这是「前端 forEach 会不会炸」的真正判据。
	body := string(raw)
	for _, want := range []string{`"items":[]`} {
		if !strings.Contains(body, want) {
			t.Errorf("原始 JSON 里应出现 %s，实际 body=%s", want, body)
		}
	}
	if strings.Contains(body, `"items":null`) {
		t.Error("items 渲染成了 null，前端 forEach 会直接抛错（AGENTS 第 67 条）")
	}

	// 反序列化后也不能是 nil。
	if out.Adapters.Items == nil {
		t.Error("adapters.items 反序列化后是 nil，期望空切片")
	}
	if out.Plugins.Items == nil {
		t.Error("plugins.items 反序列化后是 nil，期望空切片")
	}
	if out.Adapters.Total != 0 || out.Plugins.Total != 0 {
		t.Errorf("空注册表时 total 应为 0，实际 %d / %d", out.Adapters.Total, out.Plugins.Total)
	}
	if out.Capabilities.Wired == nil || out.Capabilities.Unwired == nil || out.Capabilities.Groups == nil {
		t.Error("能力段的三个数组都必须是 []，不能是 nil")
	}
}

// 4. 能力段的计数口径：total 来自 lister，wired_count 等于 wired 长度，
// wired 与 unwired 不能有交集。
func TestIntegrationsCapabilityCounts(t *testing.T) {
	names := []string{"send.text", "send.image", "llm.generate", "api.call", "send.emoji"}
	wired := []string{"send.image", "api.call"}
	env := newIntegrationEnv(t, Options{
		Adapters:     fakeAdapterLister{},
		Plugins:      fakePluginLister{},
		Capabilities: fakeCapabilityLister{total: len(names), wired: wired, names: names},
	})
	_, out := env.fetchIntegrations()

	caps := out.Capabilities
	if caps.Total != len(names) {
		t.Errorf("capabilities.total = %d，期望 %d（等于 lister 的 total）", caps.Total, len(names))
	}
	if caps.WiredCount != len(wired) {
		t.Errorf("wired_count = %d，期望 %d", caps.WiredCount, len(wired))
	}
	if len(caps.Wired) != len(wired) {
		t.Errorf("wired 长度 = %d，期望 %d", len(caps.Wired), len(wired))
	}

	// 交集必须为空。
	wiredSet := make(map[string]bool, len(caps.Wired))
	for _, n := range caps.Wired {
		wiredSet[n] = true
	}
	for _, n := range caps.Unwired {
		if wiredSet[n] {
			t.Errorf("能力 %q 同时出现在 wired 与 unwired 里", n)
		}
	}

	// unwired 必须是「清单里没接线的那几个」，且保持清单顺序。
	wantUnwired := []string{"send.text", "llm.generate", "send.emoji"}
	if len(caps.Unwired) != len(wantUnwired) {
		t.Fatalf("unwired = %v，期望 %v", caps.Unwired, wantUnwired)
	}
	for i, n := range wantUnwired {
		if caps.Unwired[i] != n {
			t.Errorf("unwired[%d] = %q，期望 %q（必须保持清单顺序）", i, caps.Unwired[i], n)
		}
	}

	// 分组计数：send 3 项接线 1 项、llm 1 项未接、api 1 项已接。
	wantGroups := map[string][2]int{
		"send": {1, 3},
		"llm":  {0, 1},
		"api":  {1, 1},
	}
	if len(caps.Groups) != len(wantGroups) {
		t.Fatalf("groups 数量 = %d，期望 %d：%+v", len(caps.Groups), len(wantGroups), caps.Groups)
	}
	for _, g := range caps.Groups {
		want, ok := wantGroups[g.Group]
		if !ok {
			t.Errorf("出现意外的分组 %q", g.Group)
			continue
		}
		if g.Wired != want[0] || g.Total != want[1] {
			t.Errorf("分组 %q 的 wired/total = %d/%d，期望 %d/%d",
				g.Group, g.Wired, g.Total, want[0], want[1])
		}
	}

	// 各分组 total 之和必须等于清单总数 —— 漏了分组或重复计数都会破坏它。
	sum := 0
	for _, g := range caps.Groups {
		sum += g.Total
	}
	if sum != caps.Total {
		t.Errorf("各分组 total 之和 = %d，期望等于 capabilities.total %d", sum, caps.Total)
	}
}

// 5. groups 顺序必须按输入（权威清单）首次出现顺序，不是字典序。
//
// 故意给出一个与字典序完全相反的输入：send → llm → api。
// 字典序会是 api → llm → send，两者不可能混淆。
func TestIntegrationsGroupOrderFollowsInput(t *testing.T) {
	names := []string{
		"send.text", "send.image", // send 先出现
		"llm.generate", // 然后 llm
		"api.call",     // 最后 api
		"send.emoji",   // 回到 send，不能再新开一个分组
	}
	env := newIntegrationEnv(t, Options{
		Adapters:     fakeAdapterLister{},
		Plugins:      fakePluginLister{},
		Capabilities: fakeCapabilityLister{total: len(names), wired: []string{}, names: names},
	})
	_, out := env.fetchIntegrations()

	got := make([]string, 0, len(out.Capabilities.Groups))
	for _, g := range out.Capabilities.Groups {
		got = append(got, g.Group)
	}
	want := []string{"send", "llm", "api"}
	if len(got) != len(want) {
		t.Fatalf("分组顺序 = %v，期望 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("分组顺序 = %v，期望 %v（必须按清单首次出现顺序，不是字典序）", got, want)
		}
	}

	// 重复出现的能力不能重复开组。
	if len(out.Capabilities.Groups) != 3 {
		t.Errorf("分组数 = %d，期望 3（send 出现两次也只算一组）", len(out.Capabilities.Groups))
	}
}

// 6. 三个 lister 都为 nil 时仍然 200，各段为空列表。
//
// 这是「WebUI 单独起、没装注册表」与大量测试场景的路径：
// 没有注册表等价于「本构建什么都没装」，不是错误，绝不能 500。
func TestIntegrationsNilListersReturnEmpty(t *testing.T) {
	env := newIntegrationEnv(t, Options{})
	raw, out := env.fetchIntegrations()

	if out.Adapters.Total != 0 || len(out.Adapters.Items) != 0 {
		t.Errorf("nil lister 时 adapters 应为空，实际 %+v", out.Adapters)
	}
	if out.Plugins.Total != 0 || len(out.Plugins.Items) != 0 {
		t.Errorf("nil lister 时 plugins 应为空，实际 %+v", out.Plugins)
	}
	if out.Capabilities.WiredCount != 0 || len(out.Capabilities.Wired) != 0 {
		t.Errorf("nil lister 时应无已接线能力，实际 %+v", out.Capabilities)
	}
	if out.Capabilities.Total != 0 {
		t.Errorf("nil lister 时 total 应为 0，实际 %d", out.Capabilities.Total)
	}

	body := string(raw)
	if strings.Contains(body, "null") {
		t.Errorf("nil lister 的响应里不该出现 null，body=%s", body)
	}
	if !strings.Contains(body, `"items":[]`) {
		t.Errorf("nil lister 时 items 应为 []，body=%s", body)
	}
}

// 7. 只接受 GET。只读接口也要挡住方法，否则将来加了 DELETE
// 之类的语义会出现「GET 也能触发」的隐患（AGENTS 第 64 条）。
func TestIntegrationsOnlyAcceptsGet(t *testing.T) {
	env := newIntegrationEnv(t, Options{
		Adapters:     fakeAdapterLister{},
		Plugins:      fakePluginLister{},
		Capabilities: fakeCapabilityLister{},
	})
	env.login()

	req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/integrations", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST 状态码 = %d，期望 405", resp.StatusCode)
	}
}

// 8. primary 的边界：同优先级并列时全部为 true。
//
// 硬点一个「主驱动」会让前端显示的结果随注册顺序变，那是假信息。
func TestIntegrationsPrimaryTieIsAllTrue(t *testing.T) {
	items := []AdapterInfo{
		{DriverID: "a", RouteKey: "qq:*:*", Priority: 2},
		{DriverID: "b", RouteKey: "qq:*:*", Priority: 2},
		{DriverID: "c", RouteKey: "qq:*:*", Priority: 1},
	}
	markPrimary(items)

	if !items[0].Primary || !items[1].Primary {
		t.Errorf("同优先级并列时应全部为 true，实际 a=%v b=%v", items[0].Primary, items[1].Primary)
	}
	if items[2].Primary {
		t.Error("优先级更低的不该是主驱动")
	}

	// 只有一个驱动时恒为 true。
	single := []AdapterInfo{{DriverID: "only", RouteKey: "webui:*:*", Priority: -5}}
	markPrimary(single)
	if !single[0].Primary {
		t.Error("唯一驱动必须 primary=true（负优先级也不例外）")
	}
}
