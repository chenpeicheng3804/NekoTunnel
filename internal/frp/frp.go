// Package frp 封装 frpc/frps 启动配置与端口校验。
package frp

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
)

// CommonConfig 是 frpc/frps 通用认证配置。
type CommonConfig struct {
	ServerAddr string `json:"server_addr,omitempty"`
	ServerPort int    `json:"server_port,omitempty"`
	BindAddr   string `json:"bind_addr,omitempty"`
	BindPort   int    `json:"bind_port,omitempty"`
	Token      string `json:"token,omitempty"`
	TLS        bool   `json:"tls,omitempty"`
	Protocol   string `json:"protocol,omitempty"`
}

// TCPProxy 描述一条 TCP 隧道。
type TCPProxy struct {
	// TCPProxy 描述一条 TCP 隧道：把本地端口映射到远程端口。
	Name       string `json:"name"`
	LocalIP    string `json:"local_ip"`
	LocalPort  int    `json:"local_port"`
	RemotePort int    `json:"remote_port"`
}

// ClientConfig 是 frpc 配置。
type ClientConfig struct {
	Common CommonConfig
	Proxy  TCPProxy
	// MaxSessionFailures 是连续会话失败上限，达到后 TunnelClient.Run 返回
	// ErrFRPSUnreachable，提示调用方重新注册获取新的 frps 信息。<=0 时用默认值 3。
	MaxSessionFailures int `json:"-"`
}

// ServerConfig 是 frps 配置。
type ServerConfig struct {
	Common     CommonConfig
	PortRange  string
	PublicAddr string
}

// ValidateClient 校验 frpc 配置。
func ValidateClient(c ClientConfig) error {
	// ValidateClient 校验 frpc 配置。
	// 检查地址、端口范围、token、本地 IP 与协议类型。
	if c.Common.ServerAddr == "" {
		return errors.New("server_addr required")
	}
	if c.Common.ServerPort <= 0 || c.Common.ServerPort > 65535 {
		return errors.New("invalid server_port")
	}
	if c.Common.Token == "" {
		return errors.New("token required")
	}
	if c.Proxy.LocalPort <= 0 || c.Proxy.LocalPort > 65535 {
		return errors.New("invalid local_port")
	}
	if c.Proxy.RemotePort <= 0 || c.Proxy.RemotePort > 65535 {
		return errors.New("invalid remote_port")
	}
	if c.Proxy.LocalIP == "" {
		return errors.New("local_ip required")
	}
	if c.Common.Protocol != "" && c.Common.Protocol != "tcp" {
		return fmt.Errorf("unsupported protocol %q", c.Common.Protocol)
	}
	return nil
}

// ValidateServer 校验 frps 配置。
func ValidateServer(c ServerConfig) error {
	// ValidateServer 校验 frps 配置。
	// 检查监听地址、端口、token 与端口范围格式。
	if c.Common.BindAddr == "" {
		return errors.New("bind_addr required")
	}
	if c.Common.BindPort <= 0 || c.Common.BindPort > 65535 {
		return errors.New("invalid bind_port")
	}
	if c.Common.Token == "" {
		return errors.New("token required")
	}
	if c.PortRange != "" {
		if _, _, err := ParsePortRange(c.PortRange); err != nil {
			return err
		}
	}
	return nil
}

// ParsePortRange 解析 "18000-19000" 形式的端口范围。
func ParsePortRange(s string) (int, int, error) {
	// ParsePortRange 解析 "MIN-MAX" 形式的端口范围。
	// 返回 min/max；格式或取值非法返回错误。
	parts := strings.Split(strings.TrimSpace(s), "-")
	if len(parts) != 2 {
		return 0, 0, errors.New("port range must be MIN-MAX")
	}
	min, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid min port: %w", err)
	}
	max, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid max port: %w", err)
	}
	if min <= 0 || max > 65535 || min > max {
		return 0, 0, errors.New("invalid port range")
	}
	return min, max, nil
}

// ClientTOML 生成 frpc 的 TOML 配置文本。
func ClientTOML(c ClientConfig) string {
	// ClientTOML 生成 frpc 的 TOML 配置文本。
	// 包含 common 段与一个 proxies 段。
	var b strings.Builder
	b.WriteString("[common]\n")
	fmt.Fprintf(&b, "serverAddr = %q\n", c.Common.ServerAddr)
	fmt.Fprintf(&b, "serverPort = %d\n", c.Common.ServerPort)
	fmt.Fprintf(&b, "auth.token = %q\n", c.Common.Token)
	fmt.Fprintf(&b, "transport.protocol = %q\n", defaultString(c.Common.Protocol, "tcp"))
	fmt.Fprintf(&b, "transport.tls.enable = %t\n\n", c.Common.TLS)
	b.WriteString("[[proxies]]\n")
	fmt.Fprintf(&b, "name = %q\n", c.Proxy.Name)
	b.WriteString("type = \"tcp\"\n")
	fmt.Fprintf(&b, "localIP = %q\n", c.Proxy.LocalIP)
	fmt.Fprintf(&b, "localPort = %d\n", c.Proxy.LocalPort)
	fmt.Fprintf(&b, "remotePort = %d\n", c.Proxy.RemotePort)
	return b.String()
}

// ServerTOML 生成 frps 的 TOML 配置文本。
func ServerTOML(c ServerConfig) string {
	// ServerTOML 生成 frps 的 TOML 配置文本。
	var b strings.Builder
	b.WriteString("[common]\n")
	fmt.Fprintf(&b, "bindAddr = %q\n", c.Common.BindAddr)
	fmt.Fprintf(&b, "bindPort = %d\n", c.Common.BindPort)
	fmt.Fprintf(&b, "auth.token = %q\n", c.Common.Token)
	return b.String()
}

// IsPortOpen 探测本机端口是否可监听，用于注册前自检。
func IsPortOpen(port int) bool {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

func defaultString(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
