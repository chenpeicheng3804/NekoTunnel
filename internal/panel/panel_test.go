package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nekotunnel/internal/tunnelconfig"
)

type fakeExits struct{ items []ExitInfo }

func (f *fakeExits) List() []ExitInfo { return f.items }

type fakeStats struct{}

func (f *fakeStats) Snapshot() Stats {
	return Stats{Requests: 10, Failures: 2, Active: 3, Domains: map[string]uint64{"a.com": 10}}
}

type fakeStatus struct{}

func (f *fakeStatus) Version() uint64 { return 42 }
func (f *fakeStatus) Connected() bool { return true }

type fakeSync struct{ calls int }

func (f *fakeSync) TriggerSync() { f.calls++ }

// TestGetExits 验证Get Exits 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestGetExits(t *testing.T) {
	p := New(&fakeExits{items: []ExitInfo{{ID: "e1", Endpoint: "a:1"}}}, nil, nil)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/panel/exits", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var resp struct {
		Items []ExitInfo `json:"items"`
		Total int        `json:"total"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Total != 1 || len(resp.Items) != 1 {
		t.Fatalf("resp = %+v", resp)
	}
}

// TestGetExitsEmpty 验证Get Exits Empty 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestGetExitsEmpty(t *testing.T) {
	p := New(nil, nil, nil)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/panel/exits", nil))
	if !json.Valid(rec.Body.Bytes()) {
		t.Fatal("invalid json")
	}
}

// TestGetStats 验证Get Stats 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestGetStats(t *testing.T) {
	p := New(nil, &fakeStats{}, nil)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/panel/stats", nil))
	var stats Stats
	_ = json.Unmarshal(rec.Body.Bytes(), &stats)
	if stats.Requests != 10 || stats.Failures != 2 || stats.Active != 3 {
		t.Fatalf("stats = %+v", stats)
	}
}

// TestGetStatsNil 验证Get Stats Nil 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestGetStatsNil(t *testing.T) {
	p := New(nil, nil, nil)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/panel/stats", nil))
	var stats Stats
	_ = json.Unmarshal(rec.Body.Bytes(), &stats)
	if stats.Domains == nil {
		t.Fatal("domains should be empty map")
	}
}

// fakeAccess 是访问控制 Provider 测试桩，保存可写的规则副本。
type fakeAccess struct{ rules AccessRules }

func (f *fakeAccess) GetAccessRules() AccessRules { return f.rules }
func (f *fakeAccess) UpdateAccessRules(r AccessRules) error {
	f.rules = r
	return nil
}

// TestAccessRoundTrip 验证白名单规则可通过面板读取与热更新。
func TestAccessRoundTrip(t *testing.T) {
	fa := &fakeAccess{rules: AccessRules{Whitelist: []string{"10.0.0.1"}}}
	p := New(nil, nil, nil)
	p.SetAccess(fa)
	h := p.Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/panel/access", nil))
	var got AccessRules
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if len(got.Whitelist) != 1 || got.Whitelist[0] != "10.0.0.1" {
		t.Fatalf("get rules = %+v", got)
	}

	body := `{"whitelist":["10.0.0.2"],"blacklist":["1.2.3.4"],"bypass":[]}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/panel/access", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("post status = %d body=%s", rec.Code, rec.Body.String())
	}
	if len(fa.rules.Whitelist) != 1 || fa.rules.Whitelist[0] != "10.0.0.2" {
		t.Fatalf("updated rules = %+v", fa.rules)
	}
}

// TestAccessNotEnabled 验证未注入 Provider 时白名单 API 返回 404/空。
func TestAccessNotEnabled(t *testing.T) {
	p := New(nil, nil, nil)
	h := p.Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/panel/access", strings.NewReader(`{}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/panel/access", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d", rec.Code)
	}
}

// TestGetStatus 验证Get Status 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestGetStatus(t *testing.T) {
	p := New(nil, nil, &fakeStatus{})
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/panel/status", nil))
	var resp struct {
		Version   uint64 `json:"version"`
		Connected bool   `json:"connected"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Version != 42 || !resp.Connected {
		t.Fatalf("resp = %+v", resp)
	}
}

// TestGetStatusNil 验证Get Status Nil 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestGetStatusNil(t *testing.T) {
	p := New(nil, nil, nil)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/panel/status", nil))
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["version"] == nil || resp["connected"] != false {
		t.Fatalf("resp = %+v", resp)
	}
}

// TestPostSync 验证面板手动同步接口触发一次同步。
func TestPostSync(t *testing.T) {
	fs := &fakeSync{}
	p := New(nil, nil, nil)
	p.SetSync(fs)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/api/panel/sync", nil))
	if rec.Code != http.StatusOK || fs.calls != 1 {
		t.Fatalf("status = %d, calls = %d", rec.Code, fs.calls)
	}
}

// fakeLogs 固定返回一条日志，用于验证查询参数与响应结构。
type fakeLogs struct{}

func (f *fakeLogs) Query(category, level, keyword string, limit int) []LogEntry {
	return []LogEntry{{Time: "2026-12-17 14:00:00", Category: category, Level: level, Message: keyword}}
}

func (f *fakeLogs) Counts() map[string]int { return map[string]int{"proxy": 1} }

// TestGetLogs 验证日志查询 API 透传参数并返回列表。
func TestGetLogs(t *testing.T) {
	p := New(nil, nil, nil)
	p.SetLogs(&fakeLogs{})
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("GET",
		"/api/panel/logs?category=proxy&level=ERROR&q=refused&limit=5", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var resp struct {
		Items  []LogEntry     `json:"items"`
		Total  int            `json:"total"`
		Counts map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Total != 1 || len(resp.Items) != 1 {
		t.Fatalf("resp = %+v", resp)
	}
	if resp.Counts["proxy"] != 1 {
		t.Fatalf("counts = %+v", resp.Counts)
	}
	if resp.Items[0].Category != "proxy" || resp.Items[0].Message != "refused" {
		t.Fatalf("item = %+v", resp.Items[0])
	}
}

// TestGetLogsNil 验证未注入 Provider 时日志 API 返回空列表而非 null。
func TestGetLogsNil(t *testing.T) {
	p := New(nil, nil, nil)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/panel/logs", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !json.Valid(rec.Body.Bytes()) {
		t.Fatal("invalid json")
	}
	if strings.Contains(rec.Body.String(), `"items":null`) {
		t.Fatalf("items should be empty array: %s", rec.Body.String())
	}
}

// fakeProxyConfig 保存可写的运行配置副本。
type fakeProxyConfig struct{ cfg tunnelconfig.Config }

func (f *fakeProxyConfig) GetProxyConfig() tunnelconfig.Config { return f.cfg }
func (f *fakeProxyConfig) UpdateProxyConfig(cfg tunnelconfig.Config) error {
	f.cfg = cfg
	return nil
}

// TestProxyConfigRoundTrip 验证代理配置可通过面板读取与热更新。
func TestProxyConfigRoundTrip(t *testing.T) {
	fc := &fakeProxyConfig{cfg: tunnelconfig.Default("http://api", "u", "p")}
	p := New(nil, nil, nil)
	p.SetProxyConfig(fc)
	h := p.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/panel/proxy-config", nil))
	var got tunnelconfig.Config
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.SelectionMode != tunnelconfig.ModeCycle {
		t.Fatalf("get config = %+v", got)
	}

	body := `{"api_url":"http://new","selection_mode":"loadbalance","check_concurrency":4,"max_concurrent":20}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/panel/proxy-config", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("post status = %d body=%s", rec.Code, rec.Body.String())
	}
	if fc.cfg.SelectionMode != tunnelconfig.ModeLoadBalance || fc.cfg.MaxConcurrent != 20 {
		t.Fatalf("updated config = %+v", fc.cfg)
	}
}

// TestProxyConfigNotEnabled 验证未注入 Provider 时写入返回 404、读取返回默认结构。
func TestProxyConfigNotEnabled(t *testing.T) {
	p := New(nil, nil, nil)
	h := p.Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/panel/proxy-config", strings.NewReader(`{}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("post status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/panel/proxy-config", nil))
	if rec.Code != http.StatusOK || !json.Valid(rec.Body.Bytes()) {
		t.Fatalf("get status = %d body=%s", rec.Code, rec.Body.String())
	}
}

// fakeExitControl 记录出口启停调用。
type fakeExitControl struct{ calls map[string]bool }

func (f *fakeExitControl) SetExitEnabled(id string, enabled bool) error {
	f.calls[id] = enabled
	return nil
}

// TestPostExitEnabled 验证面板可通过 POST 启用/禁用出口，并拒绝缺少 enabled 的请求。
func TestPostExitEnabled(t *testing.T) {
	fake := &fakeExitControl{calls: map[string]bool{}}
	p := New(nil, nil, nil)
	p.SetExitControl(fake)
	h := p.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/panel/exits/nd1/enabled",
		strings.NewReader(`{"enabled":false}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if v, ok := fake.calls["nd1"]; !ok || v {
		t.Fatalf("calls = %+v", fake.calls)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/panel/exits/nd1/enabled", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing enabled status = %d", rec.Code)
	}
}

// TestPostExitEnabledNotAvailable 验证未注入 Provider 时启停接口返回 404。
func TestPostExitEnabledNotAvailable(t *testing.T) {
	p := New(nil, nil, nil)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/api/panel/exits/nd1/enabled",
		strings.NewReader(`{"enabled":true}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
}
