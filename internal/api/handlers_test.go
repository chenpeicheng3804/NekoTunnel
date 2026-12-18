package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"nekotunnel/internal/crypto"
	"nekotunnel/internal/registry"
	"nekotunnel/internal/store"
)

type fakeBackend struct {
	mu      sync.Mutex
	nodes   map[string]registry.Node
	proxies map[string]store.Proxy
	version uint64
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		nodes:   map[string]registry.Node{},
		proxies: map[string]store.Proxy{},
	}
}

func (b *fakeBackend) Register(_ context.Context, n registry.Node) (registry.Node, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, x := range b.nodes {
		if x.ExportIP == n.ExportIP {
			return x, true, nil
		}
	}
	n.ID = "nd_test"
	n.RemotePort = 18080
	b.nodes[n.ID] = n
	b.proxies["px1"] = store.Proxy{ID: "px1", Endpoint: "frp:18080", ExportIP: n.ExportIP, City: n.City}
	return n, false, nil
}
func (b *fakeBackend) Heartbeat(_ context.Context, id string, stats registry.NodeStats) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, ok := b.nodes[id]
	if !ok {
		return registryErr()
	}
	n.Stats = stats
	b.nodes[id] = n
	return nil
}
func (b *fakeBackend) Deregister(_ context.Context, id string) error {
	b.mu.Lock()
	delete(b.nodes, id)
	b.mu.Unlock()
	return nil
}
func (b *fakeBackend) DeregisterByIP(_ context.Context, ip string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, n := range b.nodes {
		if n.ExportIP == ip {
			delete(b.nodes, id)
			return nil
		}
	}
	return registryErr()
}
func (b *fakeBackend) NodeByID(_ context.Context, id string) (registry.Node, error) {
	return b.nodes[id], nil
}
func (b *fakeBackend) ListNodes(_ context.Context) ([]registry.Node, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]registry.Node, 0, len(b.nodes))
	for _, n := range b.nodes {
		out = append(out, n)
	}
	return out, nil
}
func (b *fakeBackend) ListProxies(_ context.Context, city, province uint32, protocol string) ([]store.Proxy, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]store.Proxy, 0, len(b.proxies))
	for _, p := range b.proxies {
		if city != 0 && p.City != city {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}
func (b *fakeBackend) ProxyByID(_ context.Context, id string) (store.Proxy, error) {
	p, ok := b.proxies[id]
	if !ok {
		return store.Proxy{}, registryErr()
	}
	return p, nil
}
func (b *fakeBackend) Version(_ context.Context) (uint64, error)                   { return b.version, nil }
func (b *fakeBackend) Feedback(_ context.Context, id, result, reason string) error { return nil }
func (b *fakeBackend) Cleanup(_ context.Context) (string, error)                   { return "task_1", nil }
func (b *fakeBackend) FRPInfo() map[string]any {
	return map[string]any{"server_addr": "frps.example.com", "server_port": 7000, "token": "t"}
}
func (b *fakeBackend) FRPInfoFor(_ context.Context, _ registry.Node) (map[string]any, error) {
	return b.FRPInfo(), nil
}

func nowUnix() int64 { return time.Now().Unix() }

func registryErr() error { return &testError{"not found"} }

type testError struct{ msg string }

func (e *testError) Error() string { return e.msg }

func newTestAPI(t *testing.T) (*API, *fakeBackend, *crypto.KeyPair) {
	t.Helper()
	kp, err := crypto.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	b := newFakeBackend()
	a, err := New(b, AuthKeys{Private: kp.PrivateKey, Public: kp.PublicKey}, "admin-token", "api-key", "10.0.0.0/8,203.0.113.0/24")
	if err != nil {
		t.Fatal(err)
	}
	return a, b, kp
}

func decodeResponse(t *testing.T, rec *httptest.ResponseRecorder) Response {
	t.Helper()
	var resp Response
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v, body=%s", err, rec.Body.String())
	}
	return resp
}

// TestHealth 验证健康检查接口返回 200 且 code=0。
//
// 前置条件：无。
// 预期：响应状态 200 且业务码为 OK。
func TestHealth(t *testing.T) {
	a, _, _ := newTestAPI(t)
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if decodeResponse(t, rec).Code != CodeOK {
		t.Fatal("not ok")
	}
}

// TestAdminAuth 验证管理接口 Bearer Token 鉴权。
//
// 前置条件：分别构造无 Token 与正确 Token 的请求。
// 预期：无 Token 返回 401，正确 Token 返回 200。
func TestAdminAuth(t *testing.T) {
	a, _, _ := newTestAPI(t)
	h := a.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/admin/nodes", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", rec.Code)
	}

	req := httptest.NewRequest("GET", "/api/v1/admin/nodes", nil)
	req.Header.Set("Authorization", "Bearer admin-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authorized status = %d", rec.Code)
	}
}

// TestGatewayAuth 验证网关接口 X-Neko-Key 鉴权与代理过滤。
//
// 前置条件：预置一条城市 440100 的代理，分别用无/有 API Key 请求。
// 预期：无 Key 返回 401，有 Key 返回该城市代理。
func TestGatewayAuth(t *testing.T) {
	a, b, _ := newTestAPI(t)
	b.proxies["px1"] = store.Proxy{ID: "px1", Endpoint: "frp:18080", City: 440100}
	h := a.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/proxies", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", rec.Code)
	}

	req := httptest.NewRequest("GET", "/api/v1/proxies?city=440100", nil)
	req.Header.Set("X-Neko-Key", "api-key")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	resp := decodeResponse(t, rec)
	if resp.Code != CodeOK {
		t.Fatalf("resp = %+v", resp)
	}
	data := resp.Data.(map[string]any)
	if len(data["items"].([]any)) != 1 {
		t.Fatalf("items = %v", data["items"])
	}
}

// TestRegisterWithSM2 验证SM2 加密信封注册流程。
//
// 前置条件：用服务端同源公钥加密 registerReq（含当前时间戳）。
// 预期：注册成功，节点写入 backend。
func TestRegisterWithSM2(t *testing.T) {
	a, b, kp := newTestAPI(t)
	pub, _ := crypto.ParsePublicKey(kp.PublicKey)
	env, err := crypto.Seal(pub, registerReq{
		ExportIP: "1.2.3.4", Province: 440000, City: 440100,
		Protocols: []string{"http"}, Timestamp: nowUnix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(env)
	req := httptest.NewRequest("POST", "/api/v1/nodes/register", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	resp := decodeResponse(t, rec)
	if resp.Code != CodeOK {
		t.Fatalf("register resp = %+v", resp)
	}
	if len(b.nodes) != 1 {
		t.Fatalf("nodes = %d", len(b.nodes))
	}
}

// TestMyIPFallbackToRemoteAddr 验证直连（无代理头）时 myip 返回 TCP 对端 IP。
func TestMyIPFallbackToRemoteAddr(t *testing.T) {
	a, _, _ := newTestAPI(t)
	req := httptest.NewRequest("GET", "/api/v1/system/myip", nil)
	req.RemoteAddr = "203.0.113.9:54321"
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	resp := decodeResponse(t, rec)
	data := resp.Data.(map[string]any)
	if got := data["ip"]; got != "203.0.113.9" {
		t.Errorf("myip = %v, want 203.0.113.9", got)
	}
}

// TestMyIPPrefersProxyHeader 验证来自可信代理时代理头优先于 RemoteAddr。
func TestMyIPPrefersProxyHeader(t *testing.T) {
	a, _, _ := newTestAPI(t)
	req := httptest.NewRequest("GET", "/api/v1/system/myip", nil)
	req.RemoteAddr = "203.0.113.9:54321"
	req.Header.Set("X-Real-IP", "198.51.100.7")
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	resp := decodeResponse(t, rec)
	data := resp.Data.(map[string]any)
	if got := data["ip"]; got != "198.51.100.7" {
		t.Errorf("myip = %v, want 198.51.100.7", got)
	}
}

// TestMyIPIgnoresUntrustedProxyHeader 验证非可信来源不能伪造 X-Real-IP。
func TestMyIPIgnoresUntrustedProxyHeader(t *testing.T) {
	a, _, _ := newTestAPI(t)
	req := httptest.NewRequest("GET", "/api/v1/system/myip", nil)
	req.RemoteAddr = "192.0.2.9:54321"
	req.Header.Set("X-Real-IP", "198.51.100.7")
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	data := decodeResponse(t, rec).Data.(map[string]any)
	if got := data["ip"]; got != "192.0.2.9" {
		t.Errorf("myip = %v, want 192.0.2.9", got)
	}
}

// TestMyIPTrustedProxyXFF 验证可信代理下取 X-Forwarded-For 首段作为客户端 IP。
func TestMyIPTrustedProxyXFF(t *testing.T) {
	a, _, _ := newTestAPI(t)
	req := httptest.NewRequest("GET", "/api/v1/system/myip", nil)
	req.RemoteAddr = "10.0.0.5:54321"
	req.Header.Set("X-Forwarded-For", "198.51.100.8, 10.0.0.5")
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	data := decodeResponse(t, rec).Data.(map[string]any)
	if got := data["ip"]; got != "198.51.100.8" {
		t.Errorf("myip = %v, want 198.51.100.8", got)
	}
}

// TestMyIPIgnoresInvalidProxyHeader 验证非法代理头被忽略并回退 RemoteAddr。
func TestMyIPIgnoresInvalidProxyHeader(t *testing.T) {
	a, _, _ := newTestAPI(t)
	req := httptest.NewRequest("GET", "/api/v1/system/myip", nil)
	req.RemoteAddr = "203.0.113.9:54321"
	req.Header.Set("X-Real-IP", "not-an-ip")
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	data := decodeResponse(t, rec).Data.(map[string]any)
	if got := data["ip"]; got != "203.0.113.9" {
		t.Errorf("myip = %v, want 203.0.113.9", got)
	}
}

// TestNewRejectsInvalidTrustedProxies 验证 trusted_proxies 非法时拒绝启动。
func TestNewRejectsInvalidTrustedProxies(t *testing.T) {
	if _, err := New(newFakeBackend(), AuthKeys{}, "admin", "key", "not-a-cidr"); err == nil {
		t.Fatal("invalid trusted_proxies should be rejected")
	}
}

// TestRegisterFallbackExportIP 验证注册体 export_ip 为空时按来源 IP 兜底。
func TestRegisterFallbackExportIP(t *testing.T) {
	a, b, kp := newTestAPI(t)
	pub, _ := crypto.ParsePublicKey(kp.PublicKey)
	env, err := crypto.Seal(pub, registerReq{
		ExportIP: "", Province: 440000, City: 440100,
		Protocols: []string{"http"}, Timestamp: nowUnix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(env)
	req := httptest.NewRequest("POST", "/api/v1/nodes/register", strings.NewReader(string(body)))
	req.RemoteAddr = "203.0.113.10:12345"
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	resp := decodeResponse(t, rec)
	if resp.Code != CodeOK {
		t.Fatalf("register resp = %+v", resp)
	}
	nodes, _ := b.ListNodes(context.Background())
	if len(nodes) != 1 || nodes[0].ExportIP != "203.0.113.10" {
		t.Fatalf("nodes = %+v", nodes)
	}
}

// TestHeartbeatAndDeregister 验证心跳续期与注销流程。
//
// 前置条件：预置节点，发送明文心跳后删除节点。
// 预期：心跳返回 OK，注销后节点被移除。
func TestHeartbeatAndDeregister(t *testing.T) {
	a, b, _ := newTestAPI(t)
	b.nodes["nd_test"] = registry.Node{ID: "nd_test", ExportIP: "1.2.3.4"}
	h := a.Handler()

	env := &crypto.Envelope{Msg: `{"stats":{"active_conns":3}}`}
	body, _ := json.Marshal(env)
	req := httptest.NewRequest("POST", "/api/v1/nodes/nd_test/heartbeat", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if decodeResponse(t, rec).Code != CodeOK {
		t.Fatalf("heartbeat failed: %s", rec.Body.String())
	}

	req = httptest.NewRequest("DELETE", "/api/v1/nodes/nd_test", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if decodeResponse(t, rec).Code != CodeOK {
		t.Fatalf("deregister failed: %s", rec.Body.String())
	}
	if len(b.nodes) != 0 {
		t.Fatal("node not deleted")
	}
}

// TestPoolChanges 验证出口池增量变更接口。
//
// 前置条件：预置代理与版本号 5，请求 since=3。
// 预期：返回版本号 5 与变更列表。
func TestPoolChanges(t *testing.T) {
	a, b, _ := newTestAPI(t)
	b.proxies["px1"] = store.Proxy{ID: "px1", Endpoint: "frp:18080"}
	b.version = 5
	req := httptest.NewRequest("GET", "/api/v1/pool/changes?since=3", nil)
	req.Header.Set("X-Neko-Key", "api-key")
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	resp := decodeResponse(t, rec)
	if resp.Code != CodeOK {
		t.Fatalf("code = %d", resp.Code)
	}
	data := resp.Data.(map[string]any)
	if data["version"].(float64) != 5 {
		t.Fatalf("version = %v", data["version"])
	}
}

// TestCleanupCompat 验证管理端清理接口。
//
// 前置条件：带 Bearer Token 请求 cleanup。
// 预期：返回 task_id 与 running 状态。
func TestCleanupCompat(t *testing.T) {
	a, _, _ := newTestAPI(t)
	req := httptest.NewRequest("POST", "/api/v1/admin/proxies/cleanup", nil)
	req.Header.Set("Authorization", "Bearer admin-token")
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	if decodeResponse(t, rec).Code != CodeOK {
		t.Fatal("cleanup failed")
	}
}

// TestRequestIDEcho 验证X-Request-Id 全链路回显。
//
// 前置条件：请求头带 trace-123。
// 预期：响应 request_id 等于 trace-123。
func TestRequestIDEcho(t *testing.T) {
	a, _, _ := newTestAPI(t)
	req := httptest.NewRequest("GET", "/healthz", nil)
	req.Header.Set("X-Request-Id", "trace-123")
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	if decodeResponse(t, rec).RequestID != "trace-123" {
		t.Fatal("request id not echoed")
	}
}

// TestPlainEnvelopeCompat 验证明文信封兼容解析。
//
// 前置条件：发送 base64 JSON 的 Msg。
// 预期：不 panic 并返回有效响应。
func TestPlainEnvelopeCompat(t *testing.T) {
	a, _, _ := newTestAPI(t)
	body := strings.NewReader(`{"Msg":"eyJleHBvcnRfaXAiOiIxLjIuMy40In0="}`)
	req := httptest.NewRequest("POST", "/api/v1/nodes/register", body)
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	// 时间戳为 0 会校验失败，只验证不 panic
	if rec.Code == 0 {
		t.Fatal("no response")
	}
}
