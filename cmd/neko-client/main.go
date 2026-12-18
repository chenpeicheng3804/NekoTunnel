// Package main 实现出口节点进程 neko-client。
//
// 出口节点负责三件事：
//  1. 启动本地 HTTP/SOCKS5 代理（internal/proxy），接收经 frp 隧道转发来的请求并出网；
//  2. 通过 SM2 信封向 neko-server 一步注册，取得 frps 地址与远程端口并生成 frpc 配置；
//  3. 按配置间隔（默认 20s）持续发送心跳续期；心跳失败后自动重新注册并更新
//     node_id 与 frpc 配置，绝不因单次失败停止（RULES H1/H8）。
//
// 客户端只持有 SM2 公钥，私钥仅在服务端与构建环境（RULES A1）。所有配置由
// nekotool 编译期注入，运行时不读配置文件（RULES C1）。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"nekotunnel/internal/config"
	"nekotunnel/internal/crypto"
	"nekotunnel/internal/frp"
	"nekotunnel/internal/proxy"
)

// httpTimeout 是控制面单次请求超时；注册与心跳都是短请求，超时后由调用方退避重试。
const httpTimeout = 10 * time.Second

// registerPayload 是注册请求的业务体，经 SM2 加密后放入 Envelope.Msg。
//
// 字段与 api.registerReq 对齐：export_ip 为出口公网 IP，province/city 为行政编码，
// protocols 为支持的协议，timestamp 用于防重放（校验窗口 30s）。
type registerPayload struct {
	ExportIP  string   `json:"export_ip"`
	Province  uint32   `json:"province"`
	City      uint32   `json:"city"`
	Protocols []string `json:"protocols"`
	Timestamp int64    `json:"timestamp"`
}

// registerResult 是注册响应 data 中客户端关心的最小子集。
//
// node_id 用于后续心跳路径；frps 地址、token、remote_port 用于生成 frpc 配置。
type registerResult struct {
	NodeID     string `json:"node_id"`
	RemotePort int    `json:"remote_port"`
	ServerAddr string `json:"server_addr"`
	ServerPort int    `json:"server_port"`
	Token      string `json:"token"`
	PublicAddr string `json:"frp_public_addr"`
}

// apiResponse 匹配统一响应结构 {code,message,data,request_id}。
type apiResponse struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// detector 探测出口公网 IP 并返回；独立成接口便于测试注入。
type detector func(ctx context.Context) (string, error)

// detectExportIP 通过 GET /api/v1/system/myip 探测出口公网 IP。
//
// 响应形如 {"code":0,"data":{"ip":"1.2.3.4"}}；也兼容纯文本 IP 的旧响应。
// 探测失败返回错误，注册仍会以空 IP 继续（服务端按来源 IP 兜底）。
func detectExportIP(ctx context.Context, client *http.Client, baseURL string) (string, error) {
	url := strings.TrimRight(baseURL, "/") + "/api/v1/system/myip"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("myip request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", fmt.Errorf("read myip: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("myip status %d", resp.StatusCode)
	}
	var ar apiResponse
	if json.Unmarshal(body, &ar) == nil && len(ar.Data) > 0 {
		var d struct {
			IP string `json:"ip"`
		}
		if json.Unmarshal(ar.Data, &d) == nil && d.IP != "" {
			return d.IP, nil
		}
	}
	ip := strings.TrimSpace(string(body))
	if ip == "" || strings.Contains(ip, "{") || strings.Contains(ip, "<") {
		return "", fmt.Errorf("invalid myip response: %q", ip)
	}
	return ip, nil
}

// sealRequest 把业务体用公钥加密为 SM2 信封并序列化为 JSON 字节。
//
// 参数 pub 是 base64(DER) 公钥；解析失败（公钥非法）返回错误，调用方应终止。
func sealRequest(pub string, payload any) ([]byte, error) {
	pubKey, err := crypto.ParsePublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("parse sm2 public key: %w", err)
	}
	env, err := crypto.Seal(pubKey, payload)
	if err != nil {
		return nil, fmt.Errorf("seal payload: %w", err)
	}
	return json.Marshal(env)
}

// register 发起一步注册（POST /api/v1/nodes/register），返回 node_id 与 frp 信息。
//
// 流程：Seal registerPayload → POST → 解析统一响应 data。
// 业务码 0 与 2001（已注册）都视为成功；其余返回错误，调用方退避重试。
func register(ctx context.Context, client *http.Client, baseURL, pub, ip string) (*registerResult, error) {
	payload := registerPayload{
		ExportIP:  ip,
		Protocols: []string{"http", "socks5"},
		Timestamp: time.Now().Unix(),
	}
	body, err := sealRequest(pub, payload)
	if err != nil {
		return nil, err
	}
	url := strings.TrimRight(baseURL, "/") + "/api/v1/nodes/register"
	raw, err := post(ctx, client, url, body)
	if err != nil {
		return nil, err
	}
	var ar apiResponse
	if err := json.Unmarshal(raw, &ar); err != nil {
		return nil, fmt.Errorf("parse register response: %w", err)
	}
	if ar.Code != 0 && ar.Code != 2001 {
		return nil, fmt.Errorf("register code %d: %s", ar.Code, ar.Message)
	}
	var result registerResult
	if err := json.Unmarshal(ar.Data, &result); err != nil {
		return nil, fmt.Errorf("parse register data: %w", err)
	}
	if result.NodeID == "" {
		return nil, errors.New("register response missing node_id")
	}
	return &result, nil
}

// heartbeat 发送一次心跳（POST /api/v1/nodes/{id}/heartbeat）。
//
// 心跳请求同样用 SM2 信封，业务体带 export_ip 与 timestamp。
// 返回错误仅表示本次失败，调用方必须继续按间隔重试，不得停止（RULES H1）。
func heartbeat(ctx context.Context, client *http.Client, baseURL, pub, nodeID, ip string) error {
	if nodeID == "" {
		return errors.New("empty node id")
	}
	body, err := sealRequest(pub, map[string]any{"export_ip": ip, "timestamp": time.Now().Unix()})
	if err != nil {
		return err
	}
	url := fmt.Sprintf("%s/api/v1/nodes/%s/heartbeat", strings.TrimRight(baseURL, "/"), nodeID)
	if _, err := post(ctx, client, url, body); err != nil {
		return err
	}
	return nil
}

// post 发送 JSON POST 并返回原始响应体，非 200 返回错误。
func post(ctx context.Context, client *http.Client, url string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("post %s: %w", url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("post %s: http %d: %s", url, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

// frpcTOML 根据注册结果生成 frpc TOML 配置文本并校验。
//
// 隧道把本地代理端口映射到服务端分配的远程端口；serverAddr 优先用下发的
// frp_public_addr，保证客户端直连 frps 而不经 nginx（RULES N5）。
// 配置非法返回错误，调用方应报错退出而不是启动一条无效隧道。
func frpcTOML(result *registerResult, localPort int) (string, error) {
	serverAddr := result.ServerAddr
	if result.PublicAddr != "" {
		serverAddr = result.PublicAddr
	}
	cfg := frp.ClientConfig{
		Common: frp.CommonConfig{
			ServerAddr: serverAddr,
			ServerPort: result.ServerPort,
			Token:      result.Token,
			TLS:        true,
			Protocol:   "tcp",
		},
		Proxy: frp.TCPProxy{
			Name:       strconv.Itoa(result.RemotePort),
			LocalIP:    "127.0.0.1",
			LocalPort:  localPort,
			RemotePort: result.RemotePort,
		},
	}
	if err := frp.ValidateClient(cfg); err != nil {
		return "", fmt.Errorf("validate frpc config: %w", err)
	}
	return frp.ClientTOML(cfg), nil
}

// backoff 返回第 attempt 次重试的退避时长（1s,2s,4s,8s,16s,30s 封顶）。
func backoff(attempt int) time.Duration {
	if attempt > 5 {
		return 30 * time.Second
	}
	return time.Duration(1<<attempt) * time.Second
}

// registerWithRetry 注册直到成功或 ctx 取消，每次失败按 backoff 退避。
//
// 启动与心跳失败后的重连共用该函数，避免两处重试策略漂移。
func registerWithRetry(ctx context.Context, client *http.Client, baseURL, pub, ip string, logf func(string, ...any)) (*registerResult, error) {
	for attempt := 0; ; attempt++ {
		result, err := register(ctx, client, baseURL, pub, ip)
		if err == nil {
			return result, nil
		}
		if logf != nil {
			logf("register attempt %d failed: %v", attempt+1, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff(attempt)):
		}
	}
}

// applyRegistration 应用一次成功注册：记录日志、生成 frpc 配置并通知回调。
//
// 心跳失败重连会再次调用，因此回调可能被多次触发，调用方应按新 node_id 处理。
func applyRegistration(result *registerResult, localPort int, onRegistered func(*registerResult)) {
	log.Printf("registered node=%s remote_port=%d frps=%s", result.NodeID, result.RemotePort, result.ServerAddr)
	toml, err := frpcTOML(result, localPort)
	if err == nil {
		log.Printf("frpc config generated:\n%s", toml)
	} else {
		log.Printf("frpc config invalid: %v", err)
	}
	if onRegistered != nil {
		onRegistered(result)
	}
}

// reconnect 在心跳失败后重新探测出口 IP 并重新注册。
//
// 重新探测失败时保留上一次 IP，避免服务端临时不可达时丢掉已知出口地址。
func reconnect(ctx context.Context, client *http.Client, baseURL, pub, ip string, findIP detector, localPort int, onRegistered func(*registerResult)) (*registerResult, string, error) {
	if findIP != nil {
		if nextIP, err := findIP(ctx); err == nil {
			ip = nextIP
		} else {
			log.Printf("re-detect export ip: %v", err)
		}
	}
	result, err := registerWithRetry(ctx, client, baseURL, pub, ip, log.Printf)
	if err != nil {
		return nil, ip, err
	}
	applyRegistration(result, localPort, onRegistered)
	return result, ip, nil
}

// waitForSignal 阻塞直到收到 SIGINT/SIGTERM 或 ctx 取消，用于优雅关闭。
func waitForSignal(ctx context.Context) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)
	select {
	case <-ctx.Done():
	case <-sig:
	}
}

// localProxyConfig 构造出口节点的本地代理配置。
//
// 关键：本地代理刻意不设置 User/Password（即免认证）。它在 frp 隧道末端，
// 只接受来自 frpc 的本机回环连接（local_addr 默认 127.0.0.1），不对公网暴露，
// 因此不需要再要一层用户凭证。真正的用户认证在网关 neko-tunnel 入口完成：
// curl 的 --proxy-user 只在 SOCKS5/HTTP 握手阶段发往网关；隧道内的 HTTP 请求
// 不会携带 Proxy-Authorization，若本地代理也要求 Basic 认证就会返回 407，
// 造成"网关认证已通过却被出口代理拒绝"的双重认证故障（RULES N7 补充）。
func localProxyConfig(cfg *config.Config) proxy.Config {
	return proxy.Config{
		Addr:   localProxyAddr(cfg),
		Dialer: proxy.DirectDialer{},
	}
}

// localProxyAddr 计算本地代理监听地址：地址 + port_range 起始端口。
//
// port_range 为空时用端口 0，让内核分配随机端口（测试中常用）。
func localProxyAddr(cfg *config.Config) string {
	return cfg.LocalAddr + ":" + strconv.Itoa(localProxyPort(cfg))
}

// localProxyPort 解析 port_range 的起始端口作为本地代理端口。
//
// port_range 为空时返回 0，由内核分配随机端口；格式形如 "20000-20100"。
func localProxyPort(cfg *config.Config) int {
	port := 0
	if cfg.PortRange != "" {
		parts := strings.SplitN(cfg.PortRange, "-", 2)
		_, _ = fmt.Sscanf(parts[0], "%d", &port)
	}
	return port
}

// listeningPort 从 net.Listener 的地址中提取实际端口。
//
// 用于 frpc 配置：即使监听时端口为 0（随机），Start 后也能拿到内核分配的真实端口。
func listeningPort(addr string) int {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(port)
	return n
}

// frpcSession 是一次内嵌 frpc 会话的句柄。
//
// cancel 用于停止旧会话（心跳重连或 frps 不可达重建时）；unreachable 在 frps 连续
// 会话失败时收到信号，调用方应重新注册获取新 frps 信息并重建会话。
type frpcSession struct {
	cancel      context.CancelFunc
	unreachable <-chan error
}

// startEmbeddedFrpc 启动注册结果对应的内嵌 frpc 会话。
//
// 会话用注册下发的 frps 地址/端口/token/remote_port 建立；当 frps 连续失败时，
// TunnelClient.Run 返回 ErrFRPSUnreachable，经 unreachable 通道上报，由主循环重新注册。
func startEmbeddedFrpc(ctx context.Context, result *registerResult, localIP string, localPort int, maxFailures int) *frpcSession {
	if localIP == "" {
		localIP = "127.0.0.1"
	}
	client, err := frp.NewTunnelClient(frp.ClientConfig{
		Common: frp.CommonConfig{
			ServerAddr: result.ServerAddr,
			ServerPort: result.ServerPort,
			Token:      result.Token,
			TLS:        true,
			Protocol:   "tcp",
		},
		Proxy: frp.TCPProxy{
			Name:       result.NodeID,
			LocalIP:    localIP,
			LocalPort:  localPort,
			RemotePort: result.RemotePort,
		},
		MaxSessionFailures: maxFailures,
	})
	if err != nil {
		log.Printf("create embedded frpc: %v", err)
		return &frpcSession{cancel: func() {}}
	}
	frpcCtx, cancel := context.WithCancel(ctx)
	// 缓冲 1：主循环可能正在处理心跳，失败信号不阻塞发送方。
	unreachable := make(chan error, 1)
	go func() {
		err := client.Run(frpcCtx)
		if err != nil && !errors.Is(err, context.Canceled) {
			if errors.Is(err, frp.ErrFRPSUnreachable) {
				select {
				case unreachable <- err:
				default:
				}
				return
			}
			log.Printf("embedded frpc stopped: %v", err)
		}
	}()
	log.Printf("embedded frpc connecting to %s:%d remote_port=%d -> %s:%d",
		result.ServerAddr, result.ServerPort, result.RemotePort, localIP, localPort)
	return &frpcSession{cancel: cancel, unreachable: unreachable}
}

// run 是 client 的可测试入口：加载配置 → 本地代理 → 注册 → 心跳循环 → 优雅关闭。
//
// 参数：
//   - cfgJSON：注入的客户端配置 JSON；
//   - findIP：出口 IP 探测函数，nil 时用 detectExportIP；
//   - onRegistered：注册成功回调（用于测试观察结果），可为 nil。
//
// 注册失败按退避重试；心跳失败触发重新注册并更新 node_id/frpc 配置，
// 注册成功前持续退避，符合 RULES H1/H8。
func run(cfgJSON string, findIP detector, onRegistered func(*registerResult)) error {
	cfg, err := config.LoadWithBuildInfo(cfgJSON, BuildVersion, BuildTime, config.RoleClient)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	server, err := proxy.New(localProxyConfig(cfg))
	if err != nil {
		return fmt.Errorf("create local proxy: %w", err)
	}
	if err := server.Start(); err != nil {
		return fmt.Errorf("start local proxy: %w", err)
	}
	defer server.Close()
	log.Printf("local proxy listening on %s", server.Addr())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go waitForSignal(ctx)

	httpClient := &http.Client{Timeout: httpTimeout}
	if findIP == nil {
		findIP = func(c context.Context) (string, error) {
			return detectExportIP(c, httpClient, cfg.APIDomain)
		}
	}
	ip, err := findIP(ctx)
	if err != nil {
		log.Printf("detect export ip: %v", err)
	}

	localPort := listeningPort(server.Addr())
	var session *frpcSession
	defer func() {
		if session != nil {
			session.cancel()
		}
	}()
	result, err := registerWithRetry(ctx, httpClient, cfg.APIDomain, cfg.SM2PublicKey, ip, log.Printf)
	if err != nil {
		return nil
	}
	applyRegistration(result, localPort, onRegistered)
	session = startEmbeddedFrpc(ctx, result, cfg.LocalAddr, localPort, 0)

	// reregister 统一处理"需要换 frps"的两条路径：心跳失败、frps 会话连续不可达。
	// 重新注册取得负载均衡选出的新 frps 信息，停旧会话后按新信息重建。
	reregister := func(reason string) bool {
		log.Printf("%s; re-registering for a new frps endpoint", reason)
		newResult, newIP, regErr := reconnect(ctx, httpClient, cfg.APIDomain, cfg.SM2PublicKey, ip, findIP, localPort, onRegistered)
		if regErr != nil {
			return false // ctx 取消，退出
		}
		ip = newIP
		if session != nil {
			session.cancel()
		}
		result = newResult
		session = startEmbeddedFrpc(ctx, result, cfg.LocalAddr, localPort, 0)
		return true
	}

	ticker := time.NewTicker(cfg.HeartbeatInterval.Duration())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := heartbeat(ctx, httpClient, cfg.APIDomain, cfg.SM2PublicKey, result.NodeID, ip); err != nil {
				log.Printf("heartbeat failed: %v", err)
				if !reregister("heartbeat failed") {
					return nil
				}
			}
		case err := <-session.unreachable:
			// frps 连续会话失败（节点下线/连接被拒）：不能死守旧地址，
			// 必须重新注册获取新的 frps 信息再连（用户现场场景）。
			if !reregister(fmt.Sprintf("frps unreachable: %v", err)) {
				return nil
			}
		}
	}
}

// main 是进程入口：注入配置 → run → 失败以非零码退出。
func main() {
	if err := run(BuildConfigJSON, nil, nil); err != nil {
		log.Fatalf("neko-client: %v", err)
	}
}
