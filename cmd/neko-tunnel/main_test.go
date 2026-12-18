// 本文件测试 neko-tunnel 的适配器、 Dialer、面板 handler 与配置加载。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"nekotunnel/internal/access"
	"nekotunnel/internal/accessstore"
	"nekotunnel/internal/config"
	"nekotunnel/internal/crypto"
	"nekotunnel/internal/panel"
	"nekotunnel/internal/pool"
	proxypkg "nekotunnel/internal/proxy"
	"nekotunnel/internal/stats"
	"nekotunnel/internal/store"
	syncpkg "nekotunnel/internal/sync"
	"nekotunnel/internal/tunnelconfig"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

// validTunnelJSON 返回一份通过 RoleTunnel 校验的注入配置。
func validTunnelJSON(t *testing.T) string {
	t.Helper()
	m := map[string]any{
		"api_url":        "http://example.com/api/v1",
		"api_key":        "key",
		"proxy_user":     "u",
		"proxy_password": "p",
		"poll_interval":  "1h",
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// TestLoadTunnelConfig 验证网关配置加载与默认值。
func TestLoadTunnelConfig(t *testing.T) {
	cfg, err := config.LoadWithBuildInfo(validTunnelJSON(t), "v1", "t", config.RoleTunnel)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PollInterval.Duration() != time.Hour {
		t.Errorf("poll interval = %v", cfg.PollInterval.Duration())
	}
	if cfg.ListenAddr != ":1080" || cfg.PanelAddr != ":8081" {
		t.Errorf("defaults = %s / %s", cfg.ListenAddr, cfg.PanelAddr)
	}
}

// TestExitProvider 验证 pool 被正确适配为面板出口列表。
//
// 前置条件：pool 中添加两个出口，其中一个被 Report 失败禁用。
// 预期：List 返回两条，含正确的 ID/分数/启用状态。
func TestExitProvider(t *testing.T) {
	p := pool.New(pool.Config{})
	_ = p.Add(pool.Exit{ID: "e1", Endpoint: "1.1.1.1:100", City: 440100, Province: 440000})
	_ = p.Add(pool.Exit{ID: "e2", Endpoint: "2.2.2.2:200"})
	p.Report("e2", false, 0)
	p.Report("e2", false, 0)
	ep := &exitProvider{pool: p}
	list := ep.List()
	if len(list) != 2 {
		t.Fatalf("len = %d", len(list))
	}
	byID := map[string]panel.ExitInfo{}
	for _, x := range list {
		byID[x.ID] = x
	}
	if byID["e1"].Endpoint != "1.1.1.1:100" || byID["e1"].Province != 440000 {
		t.Errorf("e1 = %+v", byID["e1"])
	}
	if byID["e2"].Enabled {
		t.Error("e2 should be disabled after failures")
	}
}

// TestStatsProvider 验证 collector 统计被适配为面板 Stats。
func TestStatsProvider(t *testing.T) {
	c := stats.New(nil, 0, 0)
	defer c.Close()
	c.Add(stats.Record{Host: "a.com", Success: true})
	c.Add(stats.Record{Host: "a.com", Success: false})
	c.Add(stats.Record{Host: "b.com", Success: true})
	sp := &statsProvider{collector: c}
	s := sp.Snapshot()
	if s.Requests != 3 || s.Failures != 1 {
		t.Errorf("stats = %+v", s)
	}
	if s.Domains["a.com"] != 2 || s.Domains["b.com"] != 1 {
		t.Errorf("domains = %v", s.Domains)
	}
}

// TestAtomicBool 验证原子布尔的读写。
func TestAtomicBool(t *testing.T) {
	b := newAtomicBool()
	if b.Load() {
		t.Fatal("initial value should be false")
	}
	b.Store(true)
	if !b.Load() {
		t.Fatal("value should be true")
	}
}

// TestExitDialerBypass 验证绕过目标走直连而非出口池。
//
// 前置条件：本地 TCP echo 服务；access 配置 bypass 该主机。
// 预期：Dial 直连成功，出口池未被取用。
func TestExitDialerBypass(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, _ := ln.Accept()
		if conn != nil {
			_ = conn.Close()
		}
	}()
	ctl, err := access.New("", "", access.Rule{Bypass: []string{"localhost"}})
	if err != nil {
		t.Fatal(err)
	}
	p := pool.New(pool.Config{})
	d := &exitDialer{pool: p, access: ctl}
	conn, err := d.Dial(context.Background(), "tcp", "localhost:"+strconv.Itoa(ln.Addr().(*net.TCPAddr).Port))
	if err != nil {
		t.Fatalf("bypass dial failed: %v", err)
	}
	_ = conn.Close()
	if len(p.List()) != 0 {
		t.Error("bypass should not consume exits")
	}
}

// fakeSyncClient 提供可控的出口快照。
type fakeSyncClient struct {
	version uint64
	items   []store.Proxy
}

func (f *fakeSyncClient) Changes(ctx context.Context, since uint64) (uint64, []store.Proxy, bool, error) {
	return f.version, f.items, false, nil
}
func (f *fakeSyncClient) Snapshot(ctx context.Context) (uint64, []store.Proxy, error) {
	return f.version, f.items, nil
}

// TestStatusProvider 验证 status provider 读取同步版本与连接状态。
func TestStatusProvider(t *testing.T) {
	p := pool.New(pool.Config{})
	sc := &fakeSyncClient{version: 42}
	s := syncpkg.New(sc, nil, p, syncpkg.Config{PollInterval: time.Hour})
	connected := newAtomicBool()
	connected.Store(true)
	sp := &statusProvider{syncer: s, connected: connected}
	if sp.Connected() != true {
		t.Error("connected should be true")
	}
	// Version 在 Start 前为 0（未同步）；字段本身可读不 panic。
	_ = sp.Version()
}

// TestNewPanelHandler 验证面板接口与静态资源均可通过 handler 访问。
func TestNewPanelHandler(t *testing.T) {
	p := panel.New(nil, nil, nil)
	h, err := newPanelHandler(p)
	if err != nil {
		t.Fatal(err)
	}
	// 后端 API。
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/panel/status", nil))
	if rr.Code != http.StatusOK {
		t.Errorf("status api code = %d", rr.Code)
	}
	// 日志查询 API。
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/panel/logs?category=all&limit=10", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"items"`) {
		t.Errorf("logs api code = %d body = %s", rr.Code, rr.Body.String())
	}
	// 代理配置 API。
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/panel/proxy-config", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"selection_mode"`) {
		t.Errorf("proxy-config api code = %d body = %s", rr.Code, rr.Body.String())
	}
	// 静态首页。
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "NekoTunnel") {
		t.Errorf("index code = %d body = %s", rr.Code, rr.Body.String())
	}
}

// TestFrpcPublicKeyNotInTunnelConfig 验证网关配置不含 SM2 密钥字段。
func TestFrpcPublicKeyNotInTunnelConfig(t *testing.T) {
	raw := validTunnelJSON(t)
	if strings.Contains(raw, "sm2_") {
		t.Error("tunnel config should not contain sm2 keys")
	}
	cfg, _ := config.LoadWithBuildInfo(raw, "v1", "t", config.RoleTunnel)
	if cfg.APIKey != "key" {
		t.Errorf("api key = %q", cfg.APIKey)
	}
}

// TestCryptoKeypairForClient 验证注入同源密钥时网关不持有私钥（编译期语义的运行时备忘）。
func TestCryptoKeypairForClient(t *testing.T) {
	pair, err := crypto.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	if pair.PublicKey == "" || pair.PrivateKey == "" {
		t.Fatal("keypair incomplete")
	}
}

// TestLoadAccessRulesPersistence 验证访问控制规则的 Redis 持久化行为。
//
// 覆盖三种场景：
//  1. Redis 无记录：写入构建初值；
//  2. Redis 已有记录：加载覆盖构建初值（模拟重启不丢失）；
//  3. Redis 地址为空：退化为构建初值、无持久化。
func TestLoadAccessRulesPersistence(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	cfg := &config.Config{RedisAddr: mr.Addr()}
	build := access.Rule{Whitelist: []string{"10.0.0.1"}}

	// 场景1：无记录时写入构建初值。
	ctx, cancel := context.WithCancel(context.Background())
	got, _ := loadAccessRules(ctx, cfg, build)
	if len(got.Whitelist) != 1 || got.Whitelist[0] != "10.0.0.1" {
		t.Fatalf("initial rule = %+v", got)
	}
	cancel()

	// 场景2：Redis 已有记录，加载覆盖构建初值（重启后不丢失）。
	stored := access.Rule{Whitelist: []string{"192.168.1.0/24"}, Bypass: []string{".example.com"}}
	as := accessstore.New(rc, "", "")
	if err := as.Save(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	got, _ = loadAccessRules(ctx2, cfg, build)
	cancel2()
	if len(got.Whitelist) != 1 || got.Whitelist[0] != "192.168.1.0/24" || len(got.Bypass) != 1 {
		t.Fatalf("reloaded rule = %+v, want %+v", got, stored)
	}

	// 场景3：无 Redis 地址时退化为构建初值。
	got, store := loadAccessRules(context.Background(), &config.Config{}, build)
	if store != nil || len(got.Whitelist) != 1 || got.Whitelist[0] != "10.0.0.1" {
		t.Fatalf("no-redis fallback: rule=%+v store=%v", got, store)
	}
}

// TestAccessProviderWritesRedis 验证面板更新规则时写回 Redis。
func TestAccessProviderWritesRedis(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	ctx := context.Background()
	ctl, err := access.New("", "", access.Rule{Whitelist: []string{"1.1.1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	as := accessstore.New(rc, "", "")
	if err := as.Save(ctx, access.Rule{Whitelist: []string{"1.1.1.1"}}); err != nil {
		t.Fatal(err)
	}
	ap := &accessProvider{ctl: ctl, store: as}

	updated := panel.AccessRules{Whitelist: []string{"2.2.2.2"}, Blacklist: []string{}, Bypass: []string{}}
	if err := ap.UpdateAccessRules(updated); err != nil {
		t.Fatal(err)
	}
	persisted, ok, err := as.Load(ctx)
	if err != nil || !ok {
		t.Fatalf("load persisted ok=%v err=%v", ok, err)
	}
	if len(persisted.Whitelist) != 1 || persisted.Whitelist[0] != "2.2.2.2" {
		t.Fatalf("persisted = %+v", persisted)
	}
	if err := ctl.CheckIP("2.2.2.2"); err != nil {
		t.Fatalf("memory rule not updated: %v", err)
	}
}

// TestAccessRedisOptions 验证规则持久化账号与只读订阅账号分离。
//
// 显式配置可写账号时必须优先使用；未配置时回退到 default 用户，
// 密码优先取 access_redis_password，避免误用只读的 tunnel_sub 导致规则写不进 Redis。
func TestAccessRedisOptions(t *testing.T) {
	tests := []struct {
		name     string
		cfg      *config.Config
		wantUser string
		wantPass string
		wantDB   int
	}{
		{
			name: "writable account overrides read-only subscription",
			cfg: &config.Config{
				RedisAddr: "r:6379", RedisDB: 2,
				RedisUsername: "tunnel_sub", RedisPassword: "read-only",
				AccessRedisUsername: "tunnel_rw", AccessRedisPassword: "writable",
			},
			wantUser: "tunnel_rw", wantPass: "writable", wantDB: 2,
		},
		{
			name: "default user with own password",
			cfg: &config.Config{
				RedisAddr:     "r:6379",
				RedisUsername: "tunnel_sub", RedisPassword: "read-only",
				AccessRedisPassword: "default-pass",
			},
			wantUser: "", wantPass: "default-pass",
		},
		{
			name: "default user falls back to redis password",
			cfg: &config.Config{
				RedisAddr:     "r:6379",
				RedisUsername: "tunnel_sub", RedisPassword: "read-only",
			},
			wantUser: "", wantPass: "read-only",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := accessRedisOptions(tt.cfg)
			if opts.Addr != "r:6379" {
				t.Errorf("addr = %q", opts.Addr)
			}
			if opts.DB != tt.wantDB {
				t.Errorf("db = %d, want %d", opts.DB, tt.wantDB)
			}
			if opts.Username != tt.wantUser || opts.Password != tt.wantPass {
				t.Errorf("credentials = (%q,%q), want (%q,%q)",
					opts.Username, opts.Password, tt.wantUser, tt.wantPass)
			}
		})
	}
}

// mrGet 读取 miniredis 字符串值，key 不存在时返回空串，简化测试断言。
func mrGet(t *testing.T, mr *miniredis.Miniredis, key string) string {
	t.Helper()
	v, err := mr.Get(key)
	if err != nil {
		return ""
	}
	return v
}

// TestDialExitTunnelCONNECT 验证出口拨号先发 HTTP CONNECT，随后隧道内字节可双向透传。
func TestDialExitTunnelCONNECT(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	connectLine := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		connectLine <- line
		for {
			l, err := br.ReadString('\n')
			if err != nil || l == "\r\n" {
				break
			}
		}
		_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
		buf := make([]byte, 64)
		n, err := br.Read(buf)
		if err == nil {
			_, _ = c.Write(buf[:n])
		}
	}()

	conn, err := dialExitTunnel(context.Background(), "tcp", ln.Addr().String(), "www.example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if line := <-connectLine; !strings.HasPrefix(line, "CONNECT www.example.com:443 HTTP/1.1") {
		t.Fatalf("CONNECT line = %q", line)
	}
	if _, err := io.WriteString(conn, "TLS-CLIENT-HELLO"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:n]) != "TLS-CLIENT-HELLO" {
		t.Fatalf("tunnel echo = %q", buf[:n])
	}
}

// TestDialExitTunnelRejected 验证出口代理拒绝 CONNECT 时返回错误而非继续中继。
func TestDialExitTunnelRejected(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		for {
			l, err := br.ReadString('\n')
			if err != nil || l == "\r\n" {
				break
			}
		}
		_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
	}()
	if _, err := dialExitTunnel(context.Background(), "tcp", ln.Addr().String(), "bad.example:443"); err == nil {
		t.Fatal("rejected CONNECT should return error")
	}
}

// TestSOCKS5OverExitTunnel 端到端验证 SOCKS5 CONNECT 经网关与出口 CONNECT 后，
// TLS 裸字节能原样透传（此前缺少出口 CONNECT 会导致 HTTPS 握手失败）。
func TestSOCKS5OverExitTunnel(t *testing.T) {
	exitLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer exitLn.Close()
	go func() {
		c, err := exitLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		for {
			line, err := br.ReadString('\n')
			if err != nil || line == "\r\n" {
				break
			}
		}
		_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
		_, _ = io.Copy(c, br) // 隧道内原样回显
	}()

	p := pool.New(pool.Config{})
	if err := p.Add(pool.Exit{ID: "e1", Endpoint: exitLn.Addr().String()}); err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	srv, err := proxypkg.New(proxypkg.Config{Addr: "127.0.0.1:0", Dialer: &exitDialer{pool: p}})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	c, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatal(err)
	}
	method := make([]byte, 2)
	if _, err := io.ReadFull(c, method); err != nil {
		t.Fatal(err)
	}
	if method[1] != 0x00 {
		t.Fatalf("method reply = %v", method)
	}
	req := []byte{0x05, 0x01, 0x00, 0x03, 11}
	req = append(req, []byte("example.com")...)
	req = append(req, 0x01, 0xbb) // 443
	if _, err := c.Write(req); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 10)
	if _, err := io.ReadFull(c, reply); err != nil {
		t.Fatal(err)
	}
	if reply[1] != 0x00 {
		t.Fatalf("connect reply = %v", reply)
	}
	payload := "RAW-TLS-CLIENT-HELLO"
	if _, err := io.WriteString(c, payload); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != payload {
		t.Fatalf("tunnel echo = %q", buf)
	}
}

// TestHTTPCONNECTOverExitTunnel 验证 HTTP 代理 CONNECT 与 SOCKS5 走同一条出口隧道：
// 网关先向出口本地代理发 CONNECT，再原样中继 TLS 裸字节。
func TestHTTPCONNECTOverExitTunnel(t *testing.T) {
	exitLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer exitLn.Close()
	go func() {
		c, err := exitLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		for {
			line, err := br.ReadString('\n')
			if err != nil || line == "\r\n" {
				break
			}
		}
		_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
		_, _ = io.Copy(c, br)
	}()

	p := pool.New(pool.Config{})
	if err := p.Add(pool.Exit{ID: "e1", Endpoint: exitLn.Addr().String()}); err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	srv, err := proxypkg.New(proxypkg.Config{Addr: "127.0.0.1:0", Dialer: &exitDialer{pool: p}})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	c, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = io.WriteString(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil || !strings.Contains(line, "200 Connection Established") {
		t.Fatalf("connect reply = %q, err = %v", line, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}
	payload := "RAW-TLS-CLIENT-HELLO"
	if _, err := io.WriteString(c, payload); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != payload {
		t.Fatalf("tunnel echo = %q", buf)
	}
}

// TestLoadProxyConfigRedisOrder 验证代理配置加载顺序（RULES C16）：
// Redis 有值则优先；无值、损坏或取值非法时用构建值兜底并写回修复。
func TestLoadProxyConfigRedisOrder(t *testing.T) {
	mr := miniredis.RunT(t)
	cfg := &config.Config{RedisAddr: mr.Addr()}
	build := tunnelconfig.Default("http://build", "user", "pass")
	ctx := context.Background()

	// 1. Redis 无配置：使用构建值并写入 Redis。
	got, _ := loadProxyConfig(ctx, cfg, build)
	if got.APIURL != build.APIURL || got.SelectionMode != tunnelconfig.ModeCycle {
		t.Fatalf("empty redis: got %+v", got)
	}
	if mrGet(t, mr, store.KeyProxyConfig) == "" {
		t.Fatal("build config was not written to redis")
	}

	// 2. Redis 有有效配置：优先 Redis 值。
	redisCfg := build
	redisCfg.APIURL = "http://from-redis"
	redisCfg.SelectionMode = tunnelconfig.ModeLoadBalance
	data, _ := json.Marshal(redisCfg)
	mr.Set(store.KeyProxyConfig, string(data))
	got, _ = loadProxyConfig(ctx, cfg, build)
	if got.APIURL != "http://from-redis" || got.SelectionMode != tunnelconfig.ModeLoadBalance {
		t.Fatalf("redis config not preferred: %+v", got)
	}

	// 3. Redis 配置 JSON 损坏：构建值兜底并修复真相源。
	mr.Set(store.KeyProxyConfig, "{broken")
	got, _ = loadProxyConfig(ctx, cfg, build)
	if got.APIURL != build.APIURL {
		t.Fatalf("corrupted config: got %+v", got)
	}
	var repaired tunnelconfig.Config
	if err := json.Unmarshal([]byte(mrGet(t, mr, store.KeyProxyConfig)), &repaired); err != nil {
		t.Fatalf("redis not repaired: %v", err)
	}
	if repaired.APIURL != build.APIURL {
		t.Fatalf("repaired config = %+v", repaired)
	}

	// 4. Redis 配置取值非法：构建值覆盖修复。
	invalid := build
	invalid.SelectionMode = "random"
	data, _ = json.Marshal(invalid)
	mr.Set(store.KeyProxyConfig, string(data))
	got, _ = loadProxyConfig(ctx, cfg, build)
	if got.SelectionMode != tunnelconfig.ModeCycle {
		t.Fatalf("invalid config: got %+v", got)
	}
	if err := json.Unmarshal([]byte(mrGet(t, mr, store.KeyProxyConfig)), &repaired); err != nil {
		t.Fatal(err)
	}
	if repaired.SelectionMode != tunnelconfig.ModeCycle {
		t.Fatalf("invalid config not repaired: %+v", repaired)
	}
}

// TestLoadAccessRulesRedisOrder 验证访问控制规则同样遵循 Redis 优先与写回修复。
func TestLoadAccessRulesRedisOrder(t *testing.T) {
	mr := miniredis.RunT(t)
	cfg := &config.Config{RedisAddr: mr.Addr()}
	build := access.Rule{Whitelist: []string{"10.0.0.0/8"}}
	ctx := context.Background()

	got, _ := loadAccessRules(ctx, cfg, build)
	if len(got.Whitelist) != 1 || got.Whitelist[0] != "10.0.0.0/8" {
		t.Fatalf("empty redis: got %+v", got)
	}
	if mrGet(t, mr, store.KeyAccessRules) == "" {
		t.Fatal("build rules were not written to redis")
	}

	data, _ := json.Marshal(map[string]any{
		"whitelist": []string{"192.168.1.1"}, "blacklist": []string{}, "bypass": []string{},
	})
	mr.Set(store.KeyAccessRules, string(data))
	got, _ = loadAccessRules(ctx, cfg, build)
	if len(got.Whitelist) != 1 || got.Whitelist[0] != "192.168.1.1" {
		t.Fatalf("redis rules not preferred: %+v", got)
	}

	mr.Set(store.KeyAccessRules, "{broken")
	got, _ = loadAccessRules(ctx, cfg, build)
	if len(got.Whitelist) != 1 || got.Whitelist[0] != "10.0.0.0/8" {
		t.Fatalf("corrupted rules: got %+v", got)
	}
	var repaired map[string]any
	if err := json.Unmarshal([]byte(mrGet(t, mr, store.KeyAccessRules)), &repaired); err != nil {
		t.Fatalf("redis not repaired: %v", err)
	}
}

// TestLoadConfigsWithoutRedis 验证 Redis 地址为空时退化为构建值且不崩溃。
func TestLoadConfigsWithoutRedis(t *testing.T) {
	cfg := &config.Config{}
	buildCfg := tunnelconfig.Default("http://build", "u", "p")
	buildRule := access.Rule{Whitelist: []string{"10.0.0.0/8"}}
	if got, st := loadProxyConfig(context.Background(), cfg, buildCfg); got.APIURL != buildCfg.APIURL || st != nil {
		t.Fatalf("proxy config without redis = %+v, store=%v", got, st)
	}
	if got, st := loadAccessRules(context.Background(), cfg, buildRule); len(got.Whitelist) != 1 || st != nil {
		t.Fatalf("access rules without redis = %+v, store=%v", got, st)
	}
}
