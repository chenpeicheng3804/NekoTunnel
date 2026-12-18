// 本文件测试 neko-server 的配置校验、Backend 组合与 Redis 节点存储。
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"nekotunnel/internal/api"
	"nekotunnel/internal/config"
	"nekotunnel/internal/crypto"
	"nekotunnel/internal/registry"
	"nekotunnel/internal/store"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

// loadServerConfig 按服务端角色解析注入配置。
func loadServerConfig(raw string) (*config.Config, error) {
	return config.LoadWithBuildInfo(raw, "v1", "t", config.RoleServer)
}

// itoa 是 strconv.Itoa 的测试内简称。
func itoa(v int) string { return strconv.Itoa(v) }

// httptestRecorder 创建一个响应记录器。
func httptestRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }

// testFRPSNode 构造测试用的本地 frps 节点信息。
func testFRPSNode(instanceID, addr string, lo, hi int) FRPSNode {
	return FRPSNode{
		InstanceID: instanceID, ServerAddr: addr, ServerPort: 7000,
		Token: "tk", PublicAddr: addr, TLS: true, Protocol: "tcp",
		PortMin: lo, PortMax: hi, RegisteredAt: time.Now().Unix(),
	}
}

// validServerJSON 返回一份通过 RoleServer 校验的注入配置。
func validServerJSON(t *testing.T) (string, *crypto.KeyPair) {
	t.Helper()
	// 这些测试断言配置注入值，需排除外部 frp 运行时环境变量干扰。
	t.Setenv(frpTokenEnv, "")
	t.Setenv(frpPublicAddrEnv, "")
	t.Setenv(frpBindPortEnv, "")
	pair, _ := crypto.GenerateKeyPair()
	m := map[string]any{
		"sm2_private_key": pair.PrivateKey,
		"sm2_public_key":  pair.PublicKey,
		"frp_token":       "tk",
		"frp_public_addr": "frp.example.com:7000",
		"redis_addr":      "127.0.0.1:6379",
		"proxy_user":      "u",
		"proxy_password":  "p",
		"admin_token":     "admin",
		"api_key":         "key",
		"instance_id":     "inst_1",
		"trusted_proxies": "10.0.0.0/8",
	}
	b, _ := json.Marshal(m)
	return string(b), pair
}

// TestValidateConfig 验证 frps 配置校验：端口范围合法通过，非法被拒。
func TestValidateConfig(t *testing.T) {
	raw, _ := validServerJSON(t)
	cfg, err := loadServerConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := resolveFRPRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateConfig(cfg, rt); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	cfg.RemotePortRange = "bad-range"
	if err := validateConfig(cfg, rt); err == nil {
		t.Fatal("want error for invalid port range")
	}
}

// TestFrpInfo 验证下发信息含地址、端口、token 且与客户端字段对齐。
//
// 配置中的 frp_public_addr 带端口（frp.example.com:7000），运行时解析会剥掉端口，
// 只下发纯 host，避免客户端拼出 host:port:port。
func TestFrpInfo(t *testing.T) {
	raw, _ := validServerJSON(t)
	cfg, _ := loadServerConfig(raw)
	rt, _ := resolveFRPRuntime(cfg)
	info := frpInfo(rt)
	for k, want := range map[string]any{
		"server_addr":     "frp.example.com",
		"server_port":     7000,
		"token":           "tk",
		"frp_public_addr": "frp.example.com",
		"tls":             true,
	} {
		if info[k] != want {
			t.Errorf("frpInfo[%q] = %v, want %v", k, info[k], want)
		}
	}
}

// TestFrpInfoUsesRuntimeBindPort 验证注册响应下发运行时覆盖后的端口。
func TestFrpInfoUsesRuntimeBindPort(t *testing.T) {
	info := frpInfo(&frpRuntime{PublicAddr: "frp.example.com", Token: "tk", BindPort: 17000})
	if got := info["server_port"]; got != 17000 {
		t.Errorf("server_port = %v, want 17000", got)
	}
}

// TestBackendRegisterSyncProxy 验证注册成功后代理被同步到 store。
//
// 前置条件：用 miniredis 构造 store 与 registry。
// 预期：Register 后 ListProxies 返回一条记录，Endpoint 由 pubAddr+远程端口组成。
func TestBackendRegisterSyncProxy(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	st := store.New(rc, store.Config{PubSubChannel: "nekotunnel:changes", CacheTTL: 5 * time.Second})
	nodes := newRedisNodeStore(rc, "test")
	reg := registry.New(nodes, 60*time.Second, registry.PortRange{Min: 18000, Max: 18010})
	defer reg.Close()
	be := newBackend(reg, nodes, "test", st, 60*time.Second, map[string]any{
		"server_addr": "frp.example.com:7000", "server_port": 7000,
		"token": "tk", "frp_public_addr": "frp.example.com:7000",
	}, "frp.example.com:7000", newFRPSStore(rc), testFRPSNode("test", "frp.example.com", 18000, 18010))

	got, dup, err := be.Register(context.Background(), registry.Node{
		ExportIP: "1.2.3.4", Province: 440000, City: 440100, Protocols: []string{"http"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if dup {
		t.Error("first register should not be duplicate")
	}
	if got.RemotePort < 18000 || got.RemotePort > 18010 {
		t.Errorf("remote port = %d", got.RemotePort)
	}
	list, err := be.ListProxies(context.Background(), 0, 0, "")
	if err != nil || len(list) != 1 {
		t.Fatalf("proxies = %v err = %v", list, err)
	}
	wantEndpoint := "frp.example.com:" + itoa(got.RemotePort)
	if list[0].Endpoint != wantEndpoint {
		t.Errorf("endpoint = %q, want %q", list[0].Endpoint, wantEndpoint)
	}
	// 幂等：同 IP 再注册返回同一节点。
	again, dup, err := be.Register(context.Background(), registry.Node{ExportIP: "1.2.3.4"})
	if err != nil || !dup || again.ID != got.ID {
		t.Errorf("idempotent register failed: got=%+v dup=%v err=%v", again, dup, err)
	}
}

// TestBackendFeedback 验证反馈更新健康分并钳制范围。
func TestBackendFeedback(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	st := store.New(rc, store.Config{CacheTTL: time.Second, PubSubChannel: "nekotunnel:changes"})
	_ = st.Upsert(context.Background(), store.Proxy{ID: "p1", HealthScore: 98}, time.Minute)
	nodes := newRedisNodeStore(rc, "test")
	reg := registry.New(nodes, time.Minute, registry.PortRange{Min: 18000, Max: 18010})
	defer reg.Close()
	be := newBackend(reg, nodes, "test", st, time.Minute, map[string]any{}, "x:1", newFRPSStore(rc), testFRPSNode("test", "x:1", 18000, 18010))
	if err := be.Feedback(context.Background(), "p1", "fail", "timeout"); err != nil {
		t.Fatal(err)
	}
	p, _ := st.Get(context.Background(), "p1")
	if p.HealthScore != 93 {
		t.Errorf("score = %d, want 93", p.HealthScore)
	}
	if err := be.Feedback(context.Background(), "p1", "bad", ""); err == nil {
		t.Fatal("want error for invalid result")
	}
}

// TestRedisNodeStorePortAlloc 验证 Lua 端口分配不重复且可释放。
func TestRedisNodeStorePortAlloc(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	s := newRedisNodeStore(rc, "test")
	ctx := context.Background()
	n := registry.Node{FRPInstanceID: "test"}
	p1, err := s.AllocatePort(ctx, n, 20000, 20001)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := s.AllocatePort(ctx, n, 20000, 20001)
	if err != nil {
		t.Fatal(err)
	}
	if p1 == p2 {
		t.Fatalf("duplicate port %d", p1)
	}
	if _, err := s.AllocatePort(ctx, n, 20000, 20001); err == nil {
		t.Fatal("want exhausted error")
	}
	n.RemotePort = p1
	if err := s.ReleasePort(ctx, n); err != nil {
		t.Fatal(err)
	}
	p3, err := s.AllocatePort(ctx, n, 20000, 20001)
	if err != nil || p3 != p1 {
		t.Errorf("released port not reused: p3=%d err=%v", p3, err)
	}
}

// TestRedisNodeStoreCRUD 验证节点存取删与 IP 反查。
func TestRedisNodeStoreCRUD(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	s := newRedisNodeStore(rc, "test")
	ctx := context.Background()
	n := registry.Node{ID: "nd_1", ExportIP: "2.3.4.5", Province: 110000, City: 110100}
	if err := s.SaveNode(ctx, n, time.Minute); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetNode(ctx, "nd_1")
	if err != nil || got.ExportIP != "2.3.4.5" {
		t.Fatalf("get node = %+v err = %v", got, err)
	}
	byIP, err := s.GetNodeByIP(ctx, "2.3.4.5")
	if err != nil || byIP.ID != "nd_1" {
		t.Fatalf("get by ip = %+v err = %v", byIP, err)
	}
	list, err := s.ListNodes(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %v err = %v", list, err)
	}
	if err := s.DeleteNode(ctx, "nd_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetNode(ctx, "nd_1"); err == nil {
		t.Fatal("want error after delete")
	}
}

// TestAPIRegisterFlow 验证 API handler 能解密注册请求并返回 node_id。
//
// 用 miniredis 组装完整 Backend 与 api.Handler，经 HTTP 发送 SM2 信封。
func TestAPIRegisterFlow(t *testing.T) {
	raw, pair := validServerJSON(t)
	cfg, _ := loadServerConfig(raw)
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	st := store.New(rc, store.Config{CacheTTL: time.Second, PubSubChannel: "nekotunnel:changes"})
	nodes := newRedisNodeStore(rc, "test")
	reg := registry.New(nodes, time.Minute, registry.PortRange{Min: 18100, Max: 18110})
	defer reg.Close()
	rt, _ := resolveFRPRuntime(cfg)
	be := newBackend(reg, nodes, "test", st, time.Minute, frpInfo(rt), rt.PublicAddr, newFRPSStore(rc), testFRPSNode("test", rt.PublicAddr, 18100, 18110))
	_ = be
	a, err := api.New(be, api.AuthKeys{Private: pair.PrivateKey, Public: pair.PublicKey}, cfg.AdminToken, cfg.APIKey, cfg.TrustedProxies)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := crypto.ParsePublicKey(pair.PublicKey)
	env, err := crypto.Seal(pub, map[string]any{
		"export_ip": "3.4.5.6", "province": 440000, "city": 440100,
		"protocols": []string{"http"}, "timestamp": time.Now().Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(env)
	req, _ := http.NewRequest(http.MethodPost, "/api/v1/nodes/register", strings.NewReader(string(body)))
	rr := httptestRecorder()
	a.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "node_id") {
		t.Errorf("response missing node_id: %s", rr.Body.String())
	}
}

// TestReconcilePortsRemovesExpiredNodePort 验证节点记录过期后端口集合自动清理。
func TestReconcilePortsRemovesExpiredNodePort(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	nodes := newRedisNodeStore(rc, "test")
	ctx := context.Background()

	port, err := nodes.AllocatePort(ctx, registry.Node{FRPInstanceID: "test"}, 18000, 18010)
	if err != nil {
		t.Fatal(err)
	}
	if err := nodes.SaveNode(ctx, registry.Node{
		ID: "nd_expired", ExportIP: "1.2.3.4", RemotePort: port, FRPInstanceID: "test",
	}, time.Second); err != nil {
		t.Fatal(err)
	}
	if got := rc.SMembers(ctx, store.KeyPortPool+":test:nodes").Val(); len(got) != 1 {
		t.Fatalf("members before expire = %v", got)
	}

	mr.FastForward(2 * time.Second)
	removed, _, err := nodes.ReconcilePorts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if got := rc.SMembers(ctx, store.KeyPortPool+":test:nodes").Val(); len(got) != 0 {
		t.Fatalf("members after expire = %v", got)
	}
	if rc.Exists(ctx, store.KeyPortPool+":test:nodes").Val() != 0 {
		t.Fatal("empty port pool key should be deleted")
	}
}

// TestReconcilePortsKeepsLiveNodePort 验证存活节点占用的端口不会被误删。
func TestReconcilePortsKeepsLiveNodePort(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	nodes := newRedisNodeStore(rc, "test")
	ctx := context.Background()

	port, err := nodes.AllocatePort(ctx, registry.Node{FRPInstanceID: "test"}, 18100, 18110)
	if err != nil {
		t.Fatal(err)
	}
	if err := nodes.SaveNode(ctx, registry.Node{
		ID: "nd_live", ExportIP: "2.3.4.5", RemotePort: port, FRPInstanceID: "test",
	}, time.Minute); err != nil {
		t.Fatal(err)
	}
	removed, _, err := nodes.ReconcilePorts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 0 {
		t.Fatalf("removed = %d, want 0", removed)
	}
	got := rc.SMembers(ctx, store.KeyPortPool+":test:nodes").Val()
	if len(got) != 1 || got[0] != strconv.Itoa(port) {
		t.Fatalf("members = %v, want [%d]", got, port)
	}
	if rc.Exists(ctx, store.KeyPortPool+":test:nodes").Val() == 0 {
		t.Fatal("active port pool key should be kept")
	}
}

// TestReconcilePortsGlobalCleansOtherInstance 验证全局对账能清理无 server 承载的孤儿实例端口。
// 场景：请求由实例 current 处理，端口却分配到实例 orphan；orphan 无在线 server 跑自己的对账，
// 必须由 current 的全局对账清掉，否则端口永久残留占满池子。
func TestReconcilePortsGlobalCleansOtherInstance(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	ctx := context.Background()
	current := newRedisNodeStore(rc, "current")

	// orphan 实例的端口被分配，但没有对应存活节点（节点记录已过期）。
	orphan := newRedisNodeStore(rc, "orphan")
	if _, err := orphan.AllocatePort(ctx, registry.Node{FRPInstanceID: "orphan"}, 18400, 18410); err != nil {
		t.Fatal(err)
	}
	if got := rc.SMembers(ctx, store.KeyPortPool+":orphan:nodes").Val(); len(got) != 1 {
		t.Fatalf("orphan members before = %v", got)
	}

	// AllocatePort 会写 5s pending 键防止刚分配就被误删；快进使其过期，
	// 模拟"节点记录已过期、pending 也已消失"的真实残留状态。
	mr.FastForward(portPendingTTL + time.Second)

	// current 实例的全局对账应清掉 orphan 的残留端口。
	removed, _, err := current.ReconcilePorts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if got := rc.SMembers(ctx, store.KeyPortPool+":orphan:nodes").Val(); len(got) != 0 {
		t.Fatalf("orphan members after = %v, want empty", got)
	}
	if rc.Exists(ctx, store.KeyPortPool+":orphan:nodes").Val() != 0 {
		t.Fatal("orphan empty port pool key should be deleted")
	}
}

// TestReconcilePortsGlobalKeepsOtherInstanceLivePort 验证全局对账不误删其他实例的存活端口。
func TestReconcilePortsGlobalKeepsOtherInstanceLivePort(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	ctx := context.Background()
	current := newRedisNodeStore(rc, "current")
	other := newRedisNodeStore(rc, "other")

	port, err := other.AllocatePort(ctx, registry.Node{FRPInstanceID: "other"}, 18500, 18510)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.SaveNode(ctx, registry.Node{
		ID: "nd_other_live", ExportIP: "3.4.5.6", RemotePort: port, FRPInstanceID: "other",
	}, time.Minute); err != nil {
		t.Fatal(err)
	}

	// current 全局对账不应删除 other 实例仍存活节点占用的端口。
	removed, _, err := current.ReconcilePorts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 0 {
		t.Fatalf("removed = %d, want 0", removed)
	}
	got := rc.SMembers(ctx, store.KeyPortPool+":other:nodes").Val()
	if len(got) != 1 || got[0] != strconv.Itoa(port) {
		t.Fatalf("other members = %v, want [%d]", got, port)
	}
}

// TestPortPoolIsolatedByInstance 验证不同 frps 实例可复用相同远程端口范围。
func TestPortPoolIsolatedByInstance(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	ctx := context.Background()
	a := newRedisNodeStore(rc, "frps-a")
	b := newRedisNodeStore(rc, "frps-b")

	pa, err := a.AllocatePort(ctx, registry.Node{FRPInstanceID: "frps-a"}, 19000, 19000)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := b.AllocatePort(ctx, registry.Node{FRPInstanceID: "frps-b"}, 19000, 19000)
	if err != nil {
		t.Fatal(err)
	}
	if pa != 19000 || pb != 19000 {
		t.Fatalf("ports = %d, %d, want 19000/19000", pa, pb)
	}
	if _, err := a.AllocatePort(ctx, registry.Node{FRPInstanceID: "frps-a"}, 19000, 19000); err == nil {
		t.Fatal("same instance should not reuse allocated port")
	}
}

// TestBackendMultiServerReadsRedis 验证节点查询、列表与按 IP 注销不依赖本地实例内存。
func TestBackendMultiServerReadsRedis(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	nodes := newRedisNodeStore(rc, "test")
	reg := registry.New(nodes, time.Minute, registry.PortRange{Min: 18200, Max: 18210})
	st := store.New(rc, store.Config{CacheTTL: time.Second, PubSubChannel: "nekotunnel:changes"})
	be := newBackend(reg, nodes, "test", st, time.Minute, map[string]any{"token": "tk"}, "frp.example.com", newFRPSStore(rc), testFRPSNode("test", "frp.example.com", 18200, 18210))
	ctx := context.Background()

	port, err := nodes.AllocatePort(ctx, registry.Node{FRPInstanceID: "test"}, 18200, 18210)
	if err != nil {
		t.Fatal(err)
	}
	node := registry.Node{
		ID: "nd_shared", ExportIP: "9.9.9.9", RemotePort: port,
		Province: 110000, City: 110100, FRPInstanceID: "test",
	}
	if err := nodes.SaveNode(ctx, node, time.Minute); err != nil {
		t.Fatal(err)
	}

	got, err := be.NodeByID(ctx, "nd_shared")
	if err != nil {
		t.Fatalf("NodeByID: %v", err)
	}
	if got.ExportIP != "9.9.9.9" {
		t.Errorf("NodeByID export ip = %q", got.ExportIP)
	}
	list, err := be.ListNodes(ctx)
	if err != nil {
		t.Fatalf("ListNodes: %v", err)
	}
	if len(list) != 1 || list[0].ID != "nd_shared" {
		t.Fatalf("ListNodes = %+v", list)
	}
	if err := be.DeregisterByIP(ctx, "9.9.9.9"); err != nil {
		t.Fatalf("DeregisterByIP: %v", err)
	}
	if _, err := be.NodeByID(ctx, "nd_shared"); err == nil {
		t.Fatal("node should be gone after DeregisterByIP")
	}
}

// TestFRPSStoreRegisterListExpire 验证 frps 节点注册、列表与 TTL 过期。
func TestFRPSStoreRegisterListExpire(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	s := newFRPSStore(rc)
	ctx := context.Background()

	if err := s.Register(ctx, testFRPSNode("frps-a", "10.0.0.1", 18000, 18010), 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := s.Register(ctx, testFRPSNode("frps-b", "10.0.0.2", 18000, 18010), 5*time.Second); err != nil {
		t.Fatal(err)
	}
	list, err := s.List(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %v err = %v", list, err)
	}
	if list[0].InstanceID != "frps-a" || list[1].InstanceID != "frps-b" {
		t.Fatalf("unexpected order: %+v", list)
	}
	got, err := s.Get(ctx, "frps-a")
	if err != nil || got.ServerAddr != "10.0.0.1" || got.PortMax != 18010 {
		t.Fatalf("get = %+v err = %v", got, err)
	}

	mr.FastForward(6 * time.Second)
	list, err = s.List(ctx)
	if err != nil || len(list) != 0 {
		t.Fatalf("list after expire = %v err = %v", list, err)
	}
	if _, err := s.Get(ctx, "frps-a"); err == nil {
		t.Fatal("frps node should expire")
	}
}

// TestBackendSelectsLeastLoadedFRPS 验证按负载选择 frps、按实例隔离分配端口，
// 并返回被选中 frps 的连接信息。
func TestBackendSelectsLeastLoadedFRPS(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	st := store.New(rc, store.Config{CacheTTL: time.Second, PubSubChannel: "nekotunnel:changes"})
	nodes := newRedisNodeStore(rc, "local")
	reg := registry.New(nodes, time.Minute, registry.PortRange{Min: 18000, Max: 18010})
	defer reg.Close()
	frpsReg := newFRPSStore(rc)
	ctx := context.Background()

	a := testFRPSNode("frps-a", "10.0.0.1", 19000, 19010)
	b := testFRPSNode("frps-b", "10.0.0.2", 19000, 19010)
	b.Token = "token-b"
	if err := frpsReg.Register(ctx, a, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := frpsReg.Register(ctx, b, time.Minute); err != nil {
		t.Fatal(err)
	}
	// 给 frps-a 预置一个节点，制造负载差异；其端口池占用 19000。
	pa, err := nodes.AllocatePort(ctx, registry.Node{FRPInstanceID: a.InstanceID}, 19000, 19010)
	if err != nil {
		t.Fatal(err)
	}
	if err := nodes.SaveNode(ctx, registry.Node{
		ID: "nd_a", ExportIP: "1.1.1.1", RemotePort: pa,
		FRPInstanceID: a.InstanceID, FRPAddr: a.PublicAddr,
		ExpiresAt: time.Now().Add(time.Minute),
	}, time.Minute); err != nil {
		t.Fatal(err)
	}

	local := testFRPSNode("local", "127.0.0.1", 18000, 18010)
	be := newBackend(reg, nodes, "local", st, time.Minute, map[string]any{}, "127.0.0.1", frpsReg, local)
	got, dup, err := be.Register(ctx, registry.Node{ExportIP: "2.2.2.2"})
	if err != nil || dup {
		t.Fatalf("register = %+v dup=%v err=%v", got, dup, err)
	}
	if got.FRPInstanceID != b.InstanceID {
		t.Fatalf("selected instance = %q, want %q", got.FRPInstanceID, b.InstanceID)
	}
	// 两个实例端口范围相同，但 frps-b 独立分配，仍应从 19000 开始。
	if got.RemotePort != 19000 {
		t.Fatalf("remote port = %d, want 19000 (isolated pool)", got.RemotePort)
	}

	info, err := be.FRPInfoFor(ctx, got)
	if err != nil {
		t.Fatal(err)
	}
	if info["server_addr"] != b.ServerAddr || info["token"] != b.Token || info["instance_id"] != b.InstanceID {
		t.Fatalf("frp info = %+v", info)
	}

	list, err := be.ListProxies(ctx, 0, 0, "")
	if err != nil || len(list) != 1 {
		t.Fatalf("proxies = %v err = %v", list, err)
	}
	wantEndpoint := b.PublicAddr + ":" + itoa(got.RemotePort)
	if list[0].Endpoint != wantEndpoint {
		t.Fatalf("endpoint = %q, want %q", list[0].Endpoint, wantEndpoint)
	}
}

// TestBackendFRPSFailover 验证端口池耗尽时自动切换到下一个候选 frps。
func TestBackendFRPSFailover(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	st := store.New(rc, store.Config{CacheTTL: time.Second, PubSubChannel: "nekotunnel:changes"})
	nodes := newRedisNodeStore(rc, "local")
	reg := registry.New(nodes, time.Minute, registry.PortRange{Min: 18000, Max: 18010})
	defer reg.Close()
	frpsReg := newFRPSStore(rc)
	ctx := context.Background()

	// 两实例负载相同，按 instanceID 排序会先试 frps-a，但其唯一端口已耗尽。
	if err := frpsReg.Register(ctx, testFRPSNode("frps-a", "10.0.0.1", 19000, 19000), time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := frpsReg.Register(ctx, testFRPSNode("frps-b", "10.0.0.2", 19100, 19100), time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := nodes.AllocatePort(ctx, registry.Node{FRPInstanceID: "frps-a"}, 19000, 19000); err != nil {
		t.Fatal(err)
	}

	local := testFRPSNode("local", "127.0.0.1", 18000, 18010)
	be := newBackend(reg, nodes, "local", st, time.Minute, map[string]any{}, "127.0.0.1", frpsReg, local)
	got, _, err := be.Register(ctx, registry.Node{ExportIP: "5.5.5.5"})
	if err != nil {
		t.Fatal(err)
	}
	if got.FRPInstanceID != "frps-b" || got.RemotePort != 19100 {
		t.Fatalf("failover result = %+v, want frps-b:19100", got)
	}
}

// TestAPIRegisterReturnsSelectedFRPS 验证 API 注册响应下发被选中 frps 的连接信息。
func TestAPIRegisterReturnsSelectedFRPS(t *testing.T) {
	raw, pair := validServerJSON(t)
	cfg, _ := loadServerConfig(raw)
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	st := store.New(rc, store.Config{CacheTTL: time.Second, PubSubChannel: "nekotunnel:changes"})
	nodes := newRedisNodeStore(rc, "local")
	reg := registry.New(nodes, time.Minute, registry.PortRange{Min: 18300, Max: 18310})
	defer reg.Close()
	frpsReg := newFRPSStore(rc)
	ctx := context.Background()
	remote := testFRPSNode("frps-remote", "203.0.113.1", 18300, 18310)
	remote.Token = "remote-token"
	if err := frpsReg.Register(ctx, remote, time.Minute); err != nil {
		t.Fatal(err)
	}
	be := newBackend(reg, nodes, "local", st, time.Minute, map[string]any{}, "127.0.0.1", frpsReg, testFRPSNode("local", "127.0.0.1", 18000, 18010))
	a, err := api.New(be, api.AuthKeys{Private: pair.PrivateKey, Public: pair.PublicKey}, cfg.AdminToken, cfg.APIKey, cfg.TrustedProxies)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := crypto.ParsePublicKey(pair.PublicKey)
	env, err := crypto.Seal(pub, map[string]any{
		"export_ip": "4.4.4.4", "timestamp": time.Now().Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(env)
	req, _ := http.NewRequest(http.MethodPost, "/api/v1/nodes/register", strings.NewReader(string(body)))
	rr := httptestRecorder()
	a.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Data struct {
			NodeID     string `json:"node_id"`
			RemotePort int    `json:"remote_port"`
			ServerAddr string `json:"server_addr"`
			ServerPort int    `json:"server_port"`
			Token      string `json:"token"`
			InstanceID string `json:"instance_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Data.ServerAddr != remote.ServerAddr || resp.Data.ServerPort != remote.ServerPort ||
		resp.Data.Token != remote.Token || resp.Data.InstanceID != remote.InstanceID {
		t.Fatalf("response data = %+v", resp.Data)
	}
	if resp.Data.NodeID == "" || resp.Data.RemotePort <= 0 {
		t.Fatalf("response missing node/port: %+v", resp.Data)
	}
}
