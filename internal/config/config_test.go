package config

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func validClientJSON() string {
	return `{
		"api_domain":"https://rpa-tools.example.com",
		"sm2_public_key":"MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE",
		"proxy_user":"user","proxy_password":"pass",
		"heartbeat_interval":"20s"
	}`
}

func validServerJSON() string {
	return `{
		"sm2_private_key":"MIIEvQIBADANBgkqhkiG9w0BA",
		"sm2_public_key":"MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE",
		"frp_token":"token","frp_public_addr":"frps.example.com:7000",
		"redis_addr":"127.0.0.1:6379",
		"proxy_user":"user","proxy_password":"pass",
		"admin_token":"admin","api_key":"key","instance_id":"server-1",
		"trusted_proxies":"10.0.0.0/8"
	}`
}

func validTunnelJSON() string {
	return `{
		"api_url":"http://neko-server/api/v1",
		"api_key":"key","proxy_user":"user","proxy_password":"pass",
		"pool_source":"api","poll_interval":"5s"
	}`
}

// TestLoadEmpty 验证Load Empty 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestLoadEmpty(t *testing.T) {
	if _, err := Load("", RoleClient); err == nil {
		t.Fatal("expected error for empty config")
	}
	if _, err := Load("   ", RoleClient); err == nil {
		t.Fatal("expected error for whitespace config")
	}
}

// TestLoadInvalidJSON 验证Load Invalid JSON 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestLoadInvalidJSON(t *testing.T) {
	if _, err := Load("{not json", RoleClient); err == nil {
		t.Fatal("expected error for invalid json")
	}
}

// TestLoadClient 验证Load Client 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestLoadClient(t *testing.T) {
	cfg, err := Load(validClientJSON(), RoleClient)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.HeartbeatInterval.Duration() != 20*time.Second {
		t.Fatalf("heartbeat interval = %v, want 20s", cfg.HeartbeatInterval.Duration())
	}
	if cfg.LocalAddr != "127.0.0.1" {
		t.Fatalf("local addr = %q, want 127.0.0.1", cfg.LocalAddr)
	}
	if cfg.RegisterRetries != 3 {
		t.Fatalf("retries = %d, want 3", cfg.RegisterRetries)
	}
	if cfg.LogLevel != "info" {
		t.Fatalf("log level = %q, want info", cfg.LogLevel)
	}
}

// TestLoadServer 验证Load Server 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestLoadServer(t *testing.T) {
	cfg, err := Load(validServerJSON(), RoleServer)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.HeartbeatTimeout.Duration() != 60*time.Second {
		t.Fatalf("heartbeat timeout = %v, want 60s", cfg.HeartbeatTimeout.Duration())
	}
	if cfg.FRPBindPort != 7000 {
		t.Fatalf("frp port = %d, want 7000", cfg.FRPBindPort)
	}
	if cfg.PubSubChannel != "nekotunnel:changes" {
		t.Fatalf("pubsub channel = %q", cfg.PubSubChannel)
	}
	if cfg.HealthPath != "/healthz" {
		t.Fatalf("health path = %q", cfg.HealthPath)
	}
}

// TestLoadTunnel 验证Load Tunnel 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestLoadTunnel(t *testing.T) {
	cfg, err := Load(validTunnelJSON(), RoleTunnel)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.ListenAddr != ":1080" {
		t.Fatalf("listen addr = %q, want :1080", cfg.ListenAddr)
	}
	if cfg.PollInterval.Duration() != 5*time.Second {
		t.Fatalf("poll interval = %v, want 5s", cfg.PollInterval.Duration())
	}
}

// TestValidateMissingFields 验证Validate Missing Fields 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestValidateMissingFields(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		role Role
	}{
		{"client missing domain", `{"sm2_public_key":"k","proxy_user":"u","proxy_password":"p"}`, RoleClient},
		{"client bad domain", `{"api_domain":"ftp://x","sm2_public_key":"k","proxy_user":"u","proxy_password":"p"}`, RoleClient},
		{"client heartbeat too long", `{"api_domain":"https://x.com","sm2_public_key":"k","proxy_user":"u","proxy_password":"p","heartbeat_interval":"60s"}`, RoleClient},
		{"server missing key", `{"frp_token":"t","frp_public_addr":"x:7000","redis_addr":"x:6379","proxy_user":"u","proxy_password":"p","admin_token":"a","api_key":"k","instance_id":"i","trusted_proxies":"10.0.0.0/8"}`, RoleServer},
		{"server missing admin", `{"sm2_private_key":"a","sm2_public_key":"b","frp_token":"t","frp_public_addr":"x:7000","redis_addr":"x:6379","proxy_user":"u","proxy_password":"p","api_key":"k","instance_id":"i","trusted_proxies":"10.0.0.0/8"}`, RoleServer},
		{"server missing api key", `{"sm2_private_key":"a","sm2_public_key":"b","frp_token":"t","frp_public_addr":"x:7000","redis_addr":"x:6379","proxy_user":"u","proxy_password":"p","admin_token":"a","instance_id":"i","trusted_proxies":"10.0.0.0/8"}`, RoleServer},
		{"tunnel bad source", `{"api_url":"http://x","api_key":"k","proxy_user":"u","proxy_password":"p","pool_source":"bad"}`, RoleTunnel},
		{"unknown role", validClientJSON(), Role("bad")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Load(tt.raw, tt.role); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

// TestDurationJSON 验证Duration JSON 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestDurationJSON(t *testing.T) {
	var d Duration
	if err := json.Unmarshal([]byte(`"1500ms"`), &d); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if d.Duration() != 1500*time.Millisecond {
		t.Fatalf("duration = %v", d.Duration())
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(b) != `"1.5s"` {
		t.Fatalf("marshaled = %s, want 1.5s", b)
	}
}

// TestLoadWithBuildInfo 验证Load With Build Info 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestLoadWithBuildInfo(t *testing.T) {
	cfg, err := LoadWithBuildInfo(validClientJSON(), "v1.0.0", "2026-12-16", RoleClient)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.BuildVersion != "v1.0.0" || cfg.BuildTime != "2026-12-16" {
		t.Fatalf("build info not set: %+v", cfg)
	}
}

// TestRedisDB 验证 server/tunnel 均可选 Redis 逻辑库，负数被拒绝。
func TestRedisDB(t *testing.T) {
	serverJSON := strings.Replace(validServerJSON(), `"redis_addr":"127.0.0.1:6379"`,
		`"redis_addr":"127.0.0.1:6379","redis_db":3`, 1)
	server, err := Load(serverJSON, RoleServer)
	if err != nil {
		t.Fatalf("load server with redis_db: %v", err)
	}
	if server.RedisDB != 3 {
		t.Fatalf("server redis_db = %d, want 3", server.RedisDB)
	}

	tunnelJSON := strings.Replace(validTunnelJSON(), `"pool_source":"api"`,
		`"pool_source":"api","redis_db":5`, 1)
	tunnel, err := Load(tunnelJSON, RoleTunnel)
	if err != nil {
		t.Fatalf("load tunnel with redis_db: %v", err)
	}
	if tunnel.RedisDB != 5 {
		t.Fatalf("tunnel redis_db = %d, want 5", tunnel.RedisDB)
	}

	bad := strings.Replace(validServerJSON(), `"redis_addr":"127.0.0.1:6379"`,
		`"redis_addr":"127.0.0.1:6379","redis_db":-1`, 1)
	if _, err := Load(bad, RoleServer); err == nil {
		t.Fatal("negative redis_db should be rejected")
	}
}
