// 本文件实现 frps 运行参数的自动解析：token、对外地址与监听端口。
package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"nekotunnel/internal/config"
)

// frpTokenEnv 是 neko-server 运行时覆盖 frps token 的环境变量。
//
// 每个 server 有独立 frps，token 可各自不同；客户端注册到哪个 server，
// 就使用哪个 frps 的 token。未设置时才使用构建注入值或启动时随机生成。
const frpTokenEnv = "NEKO_FRP_TOKEN"

// frpPublicAddrEnv 是 neko-server 运行时覆盖 frps 对外地址的环境变量。
//
// 多节点部署可共用一个 server 二进制，每个节点启动时设置自己的公网 IP/域名；
// 未设置时才回退到构建注入值或网卡探测值。
const frpPublicAddrEnv = "NEKO_FRP_PUBLIC_ADDR"

// frpBindPortEnv 是 neko-server 运行时覆盖 frps 监听端口的环境变量。
//
// 端口必须能解析为 1-65535 的整数；未设置时使用构建注入的 frp_bind_port。
const frpBindPortEnv = "NEKO_FRP_BIND_PORT"

// frpRuntime 是服务端启动时确定的 frps 运行参数。
//
// Token 用于 frps 与客户端 frpc 的双向认证；PublicAddr 是注册时下发给
// 客户端的 frps 对外地址（不含端口）；BindPort 是 frps 监听端口，也是
// 下发给客户端的 server_port。
// Token 的优先级是运行时 NEKO_FRP_TOKEN、注入值、启动时随机生成；
// PublicAddr 的优先级是运行时 NEKO_FRP_PUBLIC_ADDR、注入值、网卡探测值；
// BindPort 的优先级是运行时 NEKO_FRP_BIND_PORT、注入值。
type frpRuntime struct {
	Token      string
	PublicAddr string
	BindPort   int
}

// detectLANIPv4 探测本机第一个可用的非回环 IPv4 地址。
//
// 遍历所有网络接口，跳过未启用（FlagUp 未置位）、回环、以及 169.254 链路本地地址；
// 取第一个全局单播 IPv4。多网卡场景取枚举顺序第一个，通常为主网卡。
// 没有任何可用地址时返回错误，服务端应终止启动而不是用 127.0.0.1 对外服务。
//
// 独立成可替换函数是为了测试注入虚拟地址，避免依赖测试机的真实网卡。
var detectLANIPv4 = func() (string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", fmt.Errorf("list interfaces: %w", err)
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			ip4 := ip.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || !ip4.IsGlobalUnicast() {
				continue
			}
			return ip4.String(), nil
		}
	}
	return "", errors.New("no usable non-loopback IPv4 address found")
}

// generateToken 生成 32 字节随机 token 的 hex 表示（64 字符）。
//
// 使用 crypto/rand 保证密码学强度；读取失败返回错误，服务端应终止启动
// 而不是降级到弱 token（RULES A4：禁止弱认证）。
func generateToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate frp token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// tokenSource 返回 token 来源描述，仅用于日志，不输出 token 明文（RULES C9）。
func tokenSource(cfg *config.Config) string {
	if strings.TrimSpace(os.Getenv(frpTokenEnv)) != "" {
		return "env"
	}
	if cfg.FRPToken != "" {
		return "configured"
	}
	return "generated"
}

// resolveFRPToken 解析 frps token。
//
// NEKO_FRP_TOKEN 为运行时覆盖项；空白字符串视为未设置。
// 未设置时依次使用构建注入值和启动时随机生成值。
func resolveFRPToken(cfg *config.Config) (string, error) {
	if token := strings.TrimSpace(os.Getenv(frpTokenEnv)); token != "" {
		return token, nil
	}
	if cfg.FRPToken != "" {
		return cfg.FRPToken, nil
	}
	return generateToken()
}

// publicAddrSource 返回 frp 对外地址来源描述，仅用于日志。
//
// 来源优先级与 resolveFRPRuntime 保持一致：env > configured > detected。
// 环境变量空白字符串视为未设置，避免 docker-compose 未注入时误判为显式配置。
func publicAddrSource(cfg *config.Config) string {
	if strings.TrimSpace(os.Getenv(frpPublicAddrEnv)) != "" {
		return "env"
	}
	if strings.TrimSpace(cfg.FRPPublicAddr) != "" {
		return "configured"
	}
	return "detected"
}

// bindPortSource 返回 frp 监听端口来源描述，仅用于日志。
//
// 来源优先级与 resolveFRPBindPort 保持一致：env > configured。
func bindPortSource() string {
	if strings.TrimSpace(os.Getenv(frpBindPortEnv)) != "" {
		return "env"
	}
	return "configured"
}

// resolveFRPBindPort 解析 frps 监听端口。
//
// NEKO_FRP_BIND_PORT 为运行时覆盖项，必须能解析为 1-65535 的整数；
// 空白字符串视为未设置。未设置时返回构建注入的 cfg.FRPBindPort。
func resolveFRPBindPort(cfg *config.Config) (int, error) {
	raw := strings.TrimSpace(os.Getenv(frpBindPortEnv))
	if raw == "" {
		return cfg.FRPBindPort, nil
	}
	port, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("parse %s %q: %w", frpBindPortEnv, raw, err)
	}
	if port <= 0 || port > 65535 {
		return 0, fmt.Errorf("%s must be between 1 and 65535, got %d", frpBindPortEnv, port)
	}
	return port, nil
}

// resolveFRPRuntime 解析 frps 的 token、对外地址与监听端口。
//
// 参数 cfg 是已加载的服务端配置：
//   - FRPToken 的优先级为：运行时 NEKO_FRP_TOKEN、构建注入值、启动时随机生成。
//     每个 frps 实例独立配置 token，客户端从注册响应中获取。
//   - FRPPublicAddr 的优先级为：运行时环境变量 NEKO_FRP_PUBLIC_ADDR、
//     构建注入的 FRPPublicAddr、detectLANIPv4 网卡探测值。
//     多节点部署可在每个 server 进程启动时设置各自的 NEKO_FRP_PUBLIC_ADDR，
//     无需为每个节点重新构建。
//     若最终地址带端口（host:port），剥掉端口只保留 host，避免客户端拼出 host:port:port。
//   - FRPBindPort 的优先级为：运行时环境变量 NEKO_FRP_BIND_PORT、构建注入值。
//
// 返回值用于构造 frpInfo（下发客户端）、frps 校验与 backend 的 Endpoint。
func resolveFRPRuntime(cfg *config.Config) (*frpRuntime, error) {
	bindPort, err := resolveFRPBindPort(cfg)
	if err != nil {
		return nil, err
	}
	token, err := resolveFRPToken(cfg)
	if err != nil {
		return nil, err
	}
	addr := strings.TrimSpace(os.Getenv(frpPublicAddrEnv))
	if addr == "" {
		addr = strings.TrimSpace(cfg.FRPPublicAddr)
	}
	if addr == "" {
		addr, err = detectLANIPv4()
		if err != nil {
			return nil, fmt.Errorf("detect frp public addr: %w", err)
		}
	} else if host, _, err := net.SplitHostPort(addr); err == nil {
		// 写成 host:port 时只取 host，端口由 bindPort 单独下发。
		addr = host
	}
	return &frpRuntime{Token: token, PublicAddr: addr, BindPort: bindPort}, nil
}
