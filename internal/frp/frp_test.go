package frp

import (
	"net"
	"strings"
	"testing"
)

func validClient() ClientConfig {
	return ClientConfig{
		Common: CommonConfig{ServerAddr: "frps.example.com", ServerPort: 7000, Token: "token", TLS: true, Protocol: "tcp"},
		Proxy:  TCPProxy{Name: "18080", LocalIP: "127.0.0.1", LocalPort: 23108, RemotePort: 18080},
	}
}

// TestValidateClient 验证Validate Client 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestValidateClient(t *testing.T) {
	if err := ValidateClient(validClient()); err != nil {
		t.Fatalf("valid: %v", err)
	}
	tests := []struct {
		name string
		mod  func(*ClientConfig)
	}{
		{"no addr", func(c *ClientConfig) { c.Common.ServerAddr = "" }},
		{"bad port", func(c *ClientConfig) { c.Common.ServerPort = 0 }},
		{"no token", func(c *ClientConfig) { c.Common.Token = "" }},
		{"bad local port", func(c *ClientConfig) { c.Proxy.LocalPort = 99999 }},
		{"bad remote port", func(c *ClientConfig) { c.Proxy.RemotePort = -1 }},
		{"no local ip", func(c *ClientConfig) { c.Proxy.LocalIP = "" }},
		{"bad protocol", func(c *ClientConfig) { c.Common.Protocol = "udp" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validClient()
			tt.mod(&c)
			if err := ValidateClient(c); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

// TestValidateServer 验证Validate Server 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestValidateServer(t *testing.T) {
	c := ServerConfig{
		Common:    CommonConfig{BindAddr: "0.0.0.0", BindPort: 7000, Token: "t"},
		PortRange: "18000-19000",
	}
	if err := ValidateServer(c); err != nil {
		t.Fatalf("valid: %v", err)
	}
	c.Common.BindAddr = ""
	if err := ValidateServer(c); err == nil {
		t.Fatal("expected error")
	}
}

// TestParsePortRange 验证Parse Port Range 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestParsePortRange(t *testing.T) {
	min, max, err := ParsePortRange("18000-19000")
	if err != nil || min != 18000 || max != 19000 {
		t.Fatalf("got %d,%d,%v", min, max, err)
	}
	for _, s := range []string{"bad", "1", "1-2-3", "0-100", "100-50", "1-99999"} {
		if _, _, err := ParsePortRange(s); err == nil {
			t.Fatalf("%q should fail", s)
		}
	}
}

// TestClientTOML 验证Client TOML 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestClientTOML(t *testing.T) {
	toml := ClientTOML(validClient())
	for _, want := range []string{
		`serverAddr = "frps.example.com"`,
		`serverPort = 7000`,
		`transport.tls.enable = true`,
		`localPort = 23108`,
		`remotePort = 18080`,
		"[[proxies]]",
	} {
		if !strings.Contains(toml, want) {
			t.Fatalf("missing %q in:\n%s", want, toml)
		}
	}
}

// TestServerTOML 验证Server TOML 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestServerTOML(t *testing.T) {
	c := ServerConfig{Common: CommonConfig{BindAddr: "0.0.0.0", BindPort: 7000, Token: "t"}}
	toml := ServerTOML(c)
	if !strings.Contains(toml, `bindPort = 7000`) || !strings.Contains(toml, `auth.token = "t"`) {
		t.Fatalf("toml = %s", toml)
	}
}

// TestIsPortOpen 验证Is Port Open 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestIsPortOpen(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if IsPortOpen(port) {
		t.Fatalf("occupied port %d should not be open", port)
	}
	_ = ln.Close()
	if !IsPortOpen(port) {
		t.Fatal("port should be open after close")
	}
}
