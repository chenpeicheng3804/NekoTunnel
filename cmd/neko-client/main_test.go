// 本文件测试 neko-client 的注册、心跳、frpc 配置生成与配置加载。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nekotunnel/internal/config"
	"nekotunnel/internal/crypto"
	"nekotunnel/internal/frp"
)

// validClientJSON 返回一份通过 RoleClient 校验的注入配置。
func validClientJSON(t *testing.T, pub string, interval string) string {
	t.Helper()
	m := map[string]any{
		"api_domain":         "http://example.com",
		"sm2_public_key":     pub,
		"proxy_user":         "u",
		"proxy_password":     "p",
		"heartbeat_interval": interval,
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// TestDetectExportIP 验证 myip 探测能解析统一响应中的 data.ip。
//
// 前置条件：测试服务器返回 {"code":0,"data":{"ip":"1.2.3.4"}}。
// 预期：detectExportIP 返回 1.2.3.4。
func TestDetectExportIP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/system/myip" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"ip":"1.2.3.4"}}`))
	}))
	defer srv.Close()
	ip, err := detectExportIP(context.Background(), srv.Client(), srv.URL)
	if err != nil || ip != "1.2.3.4" {
		t.Fatalf("ip=%q err=%v", ip, err)
	}
}

// TestDetectExportIPPlain 验证纯文本 IP 兼容路径。
func TestDetectExportIPPlain(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("5.6.7.8\n"))
	}))
	defer srv.Close()
	ip, err := detectExportIP(context.Background(), srv.Client(), srv.URL)
	if err != nil || ip != "5.6.7.8" {
		t.Fatalf("ip=%q err=%v", ip, err)
	}
}

// TestRegister 验证注册请求被 SM2 加密，且响应 data 被正确解析。
//
// 前置条件：生成 SM2 密钥对；服务端用私钥解封请求校验 export_ip。
// 输入：服务器返回 code=0 且 data 含 node_id 与 frp 信息。
// 预期：register 返回正确结果；请求体为 {"Msg": "<密文>"} 且不含明文 export_ip。
func TestRegister(t *testing.T) {
	pair, _ := crypto.GenerateKeyPair()
	priv, _ := crypto.ParsePrivateKey(pair.PrivateKey)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/nodes/register" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		body := make([]byte, 4096)
		n, _ := r.Body.Read(body)
		raw := string(body[:n])
		if strings.Contains(raw, "9.9.9.9") {
			t.Error("request body leaks plaintext export ip")
		}
		var env crypto.Envelope
		_ = json.Unmarshal([]byte(raw), &env)
		var got registerPayload
		if err := crypto.Unseal(priv, &env, &got); err != nil {
			t.Errorf("unseal: %v", err)
		} else if got.ExportIP != "9.9.9.9" {
			t.Errorf("export_ip = %q", got.ExportIP)
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"ok","data":{"node_id":"nd_1","remote_port":18001,"server_addr":"frp.example.com","server_port":7000,"token":"tk"}}`))
	}))
	defer srv.Close()
	result, err := register(context.Background(), srv.Client(), srv.URL, pair.PublicKey, "9.9.9.9")
	if err != nil {
		t.Fatal(err)
	}
	if result.NodeID != "nd_1" || result.RemotePort != 18001 || result.ServerAddr != "frp.example.com" {
		t.Fatalf("result = %+v", result)
	}
}

// TestHeartbeat 验证心跳被加密发送且使用正确的 node_id 路径。
func TestHeartbeat(t *testing.T) {
	pair, _ := crypto.GenerateKeyPair()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/nodes/nd_9/heartbeat") {
			t.Errorf("unexpected heartbeat path %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"code":0,"data":null}`))
	}))
	defer srv.Close()
	if err := heartbeat(context.Background(), srv.Client(), srv.URL, pair.PublicKey, "nd_9", "1.1.1.1"); err != nil {
		t.Fatal(err)
	}
}

// TestHeartbeatEmptyNode 验证空 node_id 直接返回错误。
func TestHeartbeatEmptyNode(t *testing.T) {
	if err := heartbeat(context.Background(), nil, "", "", "", ""); err == nil {
		t.Fatal("want error for empty node id")
	}
}

// TestFrpcTOML 验证 frpc 配置生成：优先 frp_public_addr、含 token 与远程端口。
//
// 前置条件：注册结果同时给出 server_addr 与 frp_public_addr。
// 预期：TOML 使用 frp_public_addr，包含 tls 与正确端口。
func TestFrpcTOML(t *testing.T) {
	toml, err := frpcTOML(&registerResult{
		ServerAddr: "10.0.0.1", PublicAddr: "frp.example.com",
		ServerPort: 7000, Token: "tk", RemotePort: 18002,
	}, 1080)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"frp.example.com", "serverPort = 7000", `"tk"`, "localPort = 1080", "remotePort = 18002", "transport.tls.enable = true"} {
		if !strings.Contains(toml, want) {
			t.Errorf("frpc toml missing %q:\n%s", want, toml)
		}
	}
}

// TestFrpcTOMLInvalid 验证缺少 token 时生成配置返回错误。
func TestFrpcTOMLInvalid(t *testing.T) {
	if _, err := frpcTOML(&registerResult{ServerAddr: "x", ServerPort: 7000, RemotePort: 1}, 1080); err == nil {
		t.Fatal("want error for empty token")
	}
}

// TestBackoff 验证退避时长单调增长且封顶 30s。
func TestBackoff(t *testing.T) {
	if backoff(0) != time.Second || backoff(1) != 2*time.Second {
		t.Error("backoff sequence mismatch")
	}
	if backoff(99) != 30*time.Second {
		t.Errorf("backoff cap = %v", backoff(99))
	}
}

// TestLocalProxyAddr 验证本地代理地址由 local_addr 与端口范围起始值组成。
func TestLocalProxyAddr(t *testing.T) {
	cfg := &config.Config{LocalAddr: "127.0.0.1", PortRange: "20000-20100"}
	if got := localProxyAddr(cfg); got != "127.0.0.1:20000" {
		t.Errorf("addr = %q", got)
	}
	cfg.PortRange = ""
	if got := localProxyAddr(cfg); got != "127.0.0.1:0" {
		t.Errorf("addr = %q", got)
	}
}

// TestListeningPort 验证从监听地址提取端口。
func TestListeningPort(t *testing.T) {
	if got := listeningPort("127.0.0.1:12345"); got != 12345 {
		t.Errorf("port = %d", got)
	}
	if got := listeningPort("bad-address"); got != 0 {
		t.Errorf("invalid addr should yield 0, got %d", got)
	}
}

// TestLoadClientConfig 验证注入配置能按客户端角色校验。
func TestLoadClientConfig(t *testing.T) {
	pair, _ := crypto.GenerateKeyPair()
	raw := validClientJSON(t, pair.PublicKey, "20s")
	cfg, err := config.LoadWithBuildInfo(raw, "v1", "t", config.RoleClient)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HeartbeatInterval.Duration() != 20*time.Second {
		t.Errorf("interval = %v", cfg.HeartbeatInterval.Duration())
	}
}

// TestReconnectReregisters 验证心跳失败后的重连会重新探测 IP 并重新注册。
//
// 预期：返回新 node_id 与新 IP，onRegistered 被再次通知，调用方可据此更新 frpc 配置。
func TestReconnectReregisters(t *testing.T) {
	pair, _ := crypto.GenerateKeyPair()
	registers := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/system/myip":
			_, _ = w.Write([]byte(`{"code":0,"data":{"ip":"8.8.8.8"}}`))
		case "/api/v1/nodes/register":
			registers++
			_, _ = w.Write([]byte(`{"code":0,"data":{"node_id":"nd_re","remote_port":18009,"server_addr":"frp.example.com","server_port":7000,"token":"tk"}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	findIP := func(ctx context.Context) (string, error) {
		return detectExportIP(ctx, srv.Client(), srv.URL)
	}
	var callbacks []string
	result, ip, err := reconnect(context.Background(), srv.Client(), srv.URL, pair.PublicKey, "old-ip", findIP, 20000, func(r *registerResult) {
		callbacks = append(callbacks, r.NodeID)
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.NodeID != "nd_re" {
		t.Errorf("node_id = %q, want nd_re", result.NodeID)
	}
	if ip != "8.8.8.8" {
		t.Errorf("ip = %q, want 8.8.8.8", ip)
	}
	if registers != 1 {
		t.Errorf("registers = %d, want 1", registers)
	}
	if len(callbacks) != 1 || callbacks[0] != "nd_re" {
		t.Errorf("callbacks = %v", callbacks)
	}
}

// TestStartEmbeddedFrpcReportsUnreachable 验证 frps 不可达时会话句柄上报信号。
// 主循环据此重新注册获取新 frps，而不是死守已下线节点。
func TestStartEmbeddedFrpcReportsUnreachable(t *testing.T) {
	// 找一个无人监听的端口模拟 frps 已下线（connection refused）。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := startEmbeddedFrpc(ctx, &registerResult{
		NodeID: "nd_test", ServerAddr: "127.0.0.1", ServerPort: deadPort,
		Token: "tk", RemotePort: 18000,
	}, "127.0.0.1", freeClientPort(t), 1)
	defer session.cancel()

	select {
	case err := <-session.unreachable:
		if !errors.Is(err, frp.ErrFRPSUnreachable) {
			t.Fatalf("unreachable = %v, want ErrFRPSUnreachable", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for frpc unreachable signal")
	}
}

// freeClientPort 返回一个当前空闲端口，用于测试中本地代理端口。
func freeClientPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// TestLocalProxyConfigNoAuth 验证出口本地代理不带凭证（免认证）。
//
// 前置条件：client 配置含 proxy_user/password（兼容旧构建配置）。
// 预期：localProxyConfig 生成的 User/Password 均为空，避免与网关认证形成双重认证。
func TestLocalProxyConfigNoAuth(t *testing.T) {
	cfg := &config.Config{LocalAddr: "127.0.0.1", PortRange: "20000-20100", ProxyUser: "neko", ProxyPassword: "pass"}
	pc := localProxyConfig(cfg)
	if pc.User != "" || pc.Password != "" {
		t.Fatalf("local proxy must be auth-free, got user=%q pass=%q", pc.User, pc.Password)
	}
	if pc.Addr != "127.0.0.1:20000" {
		t.Fatalf("local proxy addr = %q", pc.Addr)
	}
}

// TestClientConfigAllowsEmptyProxyCredentials 验证 client 配置不再强制要求代理凭证。
func TestClientConfigAllowsEmptyProxyCredentials(t *testing.T) {
	pair, err := crypto.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	raw := map[string]any{
		"api_domain": "http://example.com", "sm2_public_key": pair.PublicKey,
		"heartbeat_interval": "20s",
	}
	b, _ := json.Marshal(raw)
	if _, err := config.LoadWithBuildInfo(string(b), "v1", "t", config.RoleClient); err != nil {
		t.Fatalf("client config without proxy credentials rejected: %v", err)
	}
}
