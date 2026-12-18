// Package proxy 实现代理监听与中继：客户端本地 HTTP / 网关双协议单端口。
package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Dialer 决定如何连接目标，网关可返回经 frp 的出口连接。
type Dialer interface {
	// Dialer 抽象目标连接的建立方式。
	//
	// 客户端用 DirectDialer 直连目标；网关可注入经 frp 隧道的 Dialer，
	// 从而让代理层不感知后端出口拓扑。
	Dial(ctx context.Context, network, addr string) (net.Conn, error)
}

// DirectDialer 直连目标。
type DirectDialer struct{}

// DirectDialer 直接向目标地址发起 TCP 连接，客户端默认使用。

// Dial 实现 Dialer。
func (DirectDialer) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

// Result 是一次代理请求的结果，供上层记录访问/代理日志。
//
// 由 proxy 在请求收口时上报，字段语义：
//   - ClientIP：客户端 TCP 对端 IP；
//   - Target：业务目标 host:port；
//   - Upstream：本次选中的上游出口地址（由 Dialer 经 UpstreamFromContext 写入），未知为空；
//   - Method：HTTP 方法或 SOCKS5 CONNECT；
//   - Duration：从接收到请求到收口的耗时；
//   - Success：目标连接建立且正常转发为 true；
//   - Status：HTTP 响应状态码，隧道模式为 0；
//   - Reason：失败原因（认证/名单/拨号/中继等），成功时为空。
type Result struct {
	ClientIP string
	Target   string
	Upstream string
	Method   string
	Duration time.Duration
	Success  bool
	Status   int
	Reason   string
}

// upstreamKey 是 context 中存放出口记录器的私有键类型，避免与外部键冲突。
type upstreamKey struct{}

// upstreamRecorder 是每次请求独立的出口地址容器，用 mutex 保护并发读写。
// proxy 在请求开始时创建并放入 ctx，Dialer 选中出口后写入，收口时读取。
type upstreamRecorder struct {
	mu   sync.Mutex
	addr string
}

func (r *upstreamRecorder) set(addr string) {
	r.mu.Lock()
	r.addr = addr
	r.mu.Unlock()
}

func (r *upstreamRecorder) get() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.addr
}

// UpstreamFromContext 从 Dial 的 context 中取出出口记录器并写入选中的上游地址。
//
// 供网关的 exitDialer 在成功选中出口时调用；普通客户端 Dialer 无需关心。
// ctx 中无记录器时是空操作（如客户端直连场景）。
func UpstreamFromContext(ctx context.Context, addr string) {
	if r, ok := ctx.Value(upstreamKey{}).(*upstreamRecorder); ok && r != nil {
		r.set(addr)
	}
}

// Config 是代理配置。
type Config struct {
	Addr         string
	User         string
	Password     string
	Dialer       Dialer
	OnConnect    func(network, addr, clientIP string) error // 可选：接入名单与目标检查
	OnResult     func(Result)                               // 可选：请求结果上报，用于访问日志
	AuthBypass   func(clientIP string) bool                 // 可选：返回 true 时该客户端免代理认证（信任的名单 IP）
	RelayTimeout time.Duration
	Concurrency  func() int // 可选：返回全局并发上限，<=0 表示不限；每次接入时读取
}

// Server 是代理服务器。
type Server struct {
	cfg      Config
	ln       net.Listener
	mu       sync.Mutex
	closed   bool
	wg       sync.WaitGroup
	inFlight atomic.Int64
}

// New 创建 Server。
func New(cfg Config) (*Server, error) {
	// New 创建 Server 并填默认配置（Addr=:1080、DirectDialer）。
	// 参数见 Config。
	if cfg.Addr == "" {
		cfg.Addr = ":1080"
	}
	if cfg.Dialer == nil {
		cfg.Dialer = DirectDialer{}
	}
	if cfg.RelayTimeout <= 0 {
		cfg.RelayTimeout = 0
	}
	return &Server{cfg: cfg}, nil
}

// Addr 返回监听地址（Start 后可用）。
func (s *Server) Addr() string {
	// Addr 返回实际监听地址。
	// Start 前返回空串；Addr=":0" 时用于测试获取随机端口。
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// Start 开始监听。
func (s *Server) Start() error {
	// Start 开始监听并启动接受连接的 goroutine。
	//
	// 若已关闭或端口被占用返回错误。返回后可通过 Addr 获取实际地址。
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("server closed")
	}
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("listen: %w", err)
	}
	s.ln = ln
	s.mu.Unlock()

	s.wg.Add(1)
	go s.acceptLoop()
	return nil
}

// Close 关闭服务器。
func (s *Server) Close() error {
	// Close 关闭监听并等待所有连接结束，幂等。
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ln := s.ln
	s.mu.Unlock()
	var err error
	if ln != nil {
		err = ln.Close()
	}
	s.wg.Wait()
	return err
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return
			}
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleConn(conn)
		}()
	}
}

// acquire 获取一个并发槽位；达到上限时最多等待 2 秒，超时关闭连接。
func (s *Server) acquire() bool {
	limit := 0
	if s.cfg.Concurrency != nil {
		limit = s.cfg.Concurrency()
	}
	if limit <= 0 {
		s.inFlight.Add(1)
		return true
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		cur := s.inFlight.Load()
		if cur < int64(limit) && s.inFlight.CompareAndSwap(cur, cur+1) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (s *Server) handleConn(conn net.Conn) {
	if !s.acquire() {
		_ = conn.Close()
		return
	}
	defer s.inFlight.Add(-1)
	defer conn.Close()
	br := bufio.NewReader(conn)
	first, err := br.Peek(1)
	if err != nil {
		return
	}
	if first[0] == 0x05 {
		s.handleSOCKS5(conn, br)
		return
	}
	s.handleHTTP(conn, br)
}

// report 上报一次请求结果；OnResult 为 nil 时是空操作。
// 用独立方法集中判空，避免在每个收口点重复 if。
// rec 为本次请求独立的出口记录器，用于填充 Upstream 字段。
func writeHTTPStatus(conn net.Conn, code int, header http.Header) {
	resp := &http.Response{
		StatusCode: code,
		Status:     strconv.Itoa(code) + " " + http.StatusText(code),
		Proto:      "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: header, Body: http.NoBody,
	}
	_ = resp.Write(conn)
}

func (s *Server) report(rec *upstreamRecorder, clientIP, target, method string, start time.Time, success bool, status int, reason string) {
	if s.cfg.OnResult == nil {
		return
	}
	upstream := ""
	if rec != nil {
		upstream = rec.get()
	}
	s.cfg.OnResult(Result{
		ClientIP: clientIP, Target: target, Upstream: upstream, Method: method,
		Duration: time.Since(start), Success: success, Status: status, Reason: reason,
	})
}

func (s *Server) handleHTTP(conn net.Conn, br *bufio.Reader) {
	start := time.Now()
	upRec := &upstreamRecorder{}
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	clientIP := peerIP(conn)
	targetLabel := req.URL.Host
	if targetLabel == "" {
		targetLabel = req.Host
	}
	method := req.Method
	if !s.checkAuthHTTP(req, clientIP) {
		s.report(upRec, clientIP, targetLabel, method, start, false, http.StatusProxyAuthRequired, "auth failed")
		writeHTTPStatus(conn, http.StatusProxyAuthRequired, http.Header{"Proxy-Authenticate": []string{`Basic realm="NekoTunnel"`}})
		return
	}
	ctx := context.WithValue(context.Background(), upstreamKey{}, upRec)
	if req.Method == http.MethodConnect {
		addr := req.URL.Host
		if _, _, err := net.SplitHostPort(addr); err != nil {
			addr = net.JoinHostPort(addr, "443")
		}
		if s.cfg.OnConnect != nil {
			if err := s.cfg.OnConnect("tcp", addr, clientIP); err != nil {
				s.report(upRec, clientIP, addr, method, start, false, http.StatusForbidden, "access denied: "+err.Error())
				writeHTTPStatus(conn, http.StatusForbidden, http.Header{})
				return
			}
		}
		target, err := s.cfg.Dialer.Dial(ctx, "tcp", addr)
		if err != nil {
			s.report(upRec, clientIP, addr, method, start, false, http.StatusBadGateway, "dial failed: "+err.Error())
			writeHTTPStatus(conn, http.StatusBadGateway, http.Header{})
			return
		}
		defer target.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		s.relay(conn, target)
		s.report(upRec, clientIP, addr, method, start, true, http.StatusOK, "")
		return
	}
	// 普通 HTTP 代理请求：用 HTTP 客户端读取响应并写回
	//
	// req.Host 可能不带端口：经网关 SOCKS5 CONNECT 隧道透传来的请求是
	// origin-form（GET / HTTP/1.1 + Host: host），curl 视代理为传输层而不补端口；
	// 直接 net.Dial("tcp", "host") 会因缺端口失败并返回 502。HTTP 默认端口是 80，
	// 这里补齐后再交给 Dialer（CONNECT 分支同理补 443）。
	targetAddr := req.Host
	if _, _, err := net.SplitHostPort(targetAddr); err != nil {
		targetAddr = net.JoinHostPort(targetAddr, "80")
	}
	if s.cfg.OnConnect != nil {
		if err := s.cfg.OnConnect("tcp", targetAddr, clientIP); err != nil {
			s.report(upRec, clientIP, targetAddr, method, start, false, http.StatusForbidden, "access denied: "+err.Error())
			writeHTTPStatus(conn, http.StatusForbidden, http.Header{})
			return
		}
	}
	target, err := s.cfg.Dialer.Dial(ctx, "tcp", targetAddr)
	if err != nil {
		s.report(upRec, clientIP, targetAddr, method, start, false, http.StatusBadGateway, "dial failed: "+err.Error())
		writeHTTPStatus(conn, http.StatusBadGateway, http.Header{})
		return
	}
	defer target.Close()
	req.Header.Del("Proxy-Authorization")
	req.RequestURI = ""
	if err := req.Write(target); err != nil {
		s.report(upRec, clientIP, targetAddr, method, start, false, 0, "write request: "+err.Error())
		return
	}
	resp, err := http.ReadResponse(bufio.NewReader(target), req)
	if err != nil {
		s.report(upRec, clientIP, targetAddr, method, start, false, 0, "read response: "+err.Error())
		return
	}
	defer resp.Body.Close()
	_ = resp.Write(conn)
	s.report(upRec, clientIP, targetAddr, method, start, true, resp.StatusCode, "")
}

// peerIP 从 TCP 对端地址提取纯 IP，不含端口。
func peerIP(conn net.Conn) string {
	addr := conn.RemoteAddr()
	if addr == nil {
		return ""
	}
	if host, _, err := net.SplitHostPort(addr.String()); err == nil {
		return host
	}
	return strings.TrimSpace(addr.String())
}

// authBypassed 判断客户端 IP 是否被配置为免认证（如白名单内的可信内网入口）。
func (s *Server) authBypassed(clientIP string) bool {
	return s.cfg.AuthBypass != nil && s.cfg.AuthBypass(clientIP)
}

func (s *Server) checkAuthHTTP(req *http.Request, clientIP string) bool {
	if s.cfg.User == "" && s.cfg.Password == "" {
		return true
	}
	if s.authBypassed(clientIP) {
		return true
	}
	u, p, ok := req.BasicAuth()
	return ok && u == s.cfg.User && p == s.cfg.Password
}

func (s *Server) handleSOCKS5(conn net.Conn, br *bufio.Reader) {
	start := time.Now()
	clientIP := peerIP(conn)
	upRec := &upstreamRecorder{}
	// 握手：VER NMETHODS METHODS
	header := make([]byte, 2)
	if _, err := io.ReadFull(br, header); err != nil || header[0] != 0x05 {
		return
	}
	methods := make([]byte, int(header[1]))
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	// 免认证条件：未配置凭证，或客户端 IP 命中免认证名单（如白名单内可信入口）。
	// 免认证时优先协商 NO AUTH(0x00)；若客户端只提供 0x02（强制带凭证的客户端），
	// 仍回退到用户名密码认证以兼容，凭证校验逻辑不变。
	wantAuth := !(s.cfg.User == "" && s.cfg.Password == "") && !s.authBypassed(clientIP)
	method := byte(0xff)
	if !wantAuth {
		for _, m := range methods {
			if m == 0x00 {
				method = 0x00
				break
			}
		}
	}
	if method == 0xff {
		for _, m := range methods {
			if m == 0x02 {
				method = 0x02
				break
			}
		}
	}
	if _, err := conn.Write([]byte{0x05, method}); err != nil {
		return
	}
	if method == 0xff {
		return
	}
	if method == 0x02 && !s.socks5Auth(br, conn) {
		return
	}
	// 请求：VER CMD RSV ATYP ...
	reqHead := make([]byte, 4)
	if _, err := io.ReadFull(br, reqHead); err != nil || reqHead[0] != 0x05 || reqHead[1] != 0x01 {
		s.writeSOCKS5Reply(conn, 0x07)
		return
	}
	host, port, err := readSOCKS5Addr(br, reqHead[3])
	if err != nil {
		s.writeSOCKS5Reply(conn, 0x08)
		return
	}
	addr := net.JoinHostPort(host, fmt.Sprint(port))
	methodLabel := "CONNECT"
	if s.cfg.OnConnect != nil {
		if err := s.cfg.OnConnect("tcp", addr, clientIP); err != nil {
			s.report(upRec, clientIP, addr, methodLabel, start, false, 0, "access denied: "+err.Error())
			s.writeSOCKS5Reply(conn, 0x02)
			return
		}
	}
	dialCtx := context.WithValue(context.Background(), upstreamKey{}, upRec)
	target, err := s.cfg.Dialer.Dial(dialCtx, "tcp", addr)
	if err != nil {
		s.report(upRec, clientIP, addr, methodLabel, start, false, 0, "dial failed: "+err.Error())
		s.writeSOCKS5Reply(conn, 0x05)
		return
	}
	defer target.Close()
	s.writeSOCKS5Reply(conn, 0x00)
	s.relay(conn, target)
	s.report(upRec, clientIP, addr, methodLabel, start, true, 0, "")
}

func (s *Server) socks5Auth(br *bufio.Reader, conn net.Conn) bool {
	ver, err := br.ReadByte()
	if err != nil || ver != 0x01 {
		return false
	}
	ulen, err := br.ReadByte()
	if err != nil {
		return false
	}
	user := make([]byte, int(ulen))
	if _, err := io.ReadFull(br, user); err != nil {
		return false
	}
	plen, err := br.ReadByte()
	if err != nil {
		return false
	}
	pass := make([]byte, int(plen))
	if _, err := io.ReadFull(br, pass); err != nil {
		return false
	}
	ok := string(user) == s.cfg.User && string(pass) == s.cfg.Password
	if ok {
		_, _ = conn.Write([]byte{0x01, 0x00})
	} else {
		_, _ = conn.Write([]byte{0x01, 0x01})
	}
	return ok
}

func readSOCKS5Addr(br *bufio.Reader, atyp byte) (string, uint16, error) {
	switch atyp {
	case 0x01: // IPv4
		ip := make([]byte, 4)
		if _, err := io.ReadFull(br, ip); err != nil {
			return "", 0, err
		}
		port, err := readSOCKS5Port(br)
		return net.IP(ip).String(), port, err
	case 0x03: // domain
		lenBuf := make([]byte, 1)
		if _, err := io.ReadFull(br, lenBuf); err != nil {
			return "", 0, err
		}
		host := make([]byte, int(lenBuf[0]))
		if _, err := io.ReadFull(br, host); err != nil {
			return "", 0, err
		}
		port, err := readSOCKS5Port(br)
		return string(host), port, err
	case 0x04: // IPv6
		ip := make([]byte, 16)
		if _, err := io.ReadFull(br, ip); err != nil {
			return "", 0, err
		}
		port, err := readSOCKS5Port(br)
		return net.IP(ip).String(), port, err
	default:
		return "", 0, errors.New("unsupported address type")
	}
}

func readSOCKS5Port(br *bufio.Reader) (uint16, error) {
	b := make([]byte, 2)
	if _, err := io.ReadFull(br, b); err != nil {
		return 0, err
	}
	return uint16(b[0])<<8 | uint16(b[1]), nil
}

func (s *Server) writeSOCKS5Reply(conn net.Conn, rep byte) {
	_, _ = conn.Write([]byte{0x05, rep, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
}

func (s *Server) relay(client, target net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		copyConn(target, client, s.cfg.RelayTimeout)
		if c, ok := target.(interface{ CloseWrite() error }); ok {
			_ = c.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		copyConn(client, target, s.cfg.RelayTimeout)
		if c, ok := client.(interface{ CloseWrite() error }); ok {
			_ = c.CloseWrite()
		}
	}()
	wg.Wait()
}

func copyConn(dst, src net.Conn, timeout time.Duration) {
	buf := make([]byte, 32*1024)
	for {
		if timeout > 0 {
			_ = src.SetReadDeadline(time.Now().Add(timeout))
		}
		n, err := src.Read(buf)
		if n > 0 {
			_, werr := dst.Write(buf[:n])
			if werr != nil {
				return
			}
		}
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
	}
}

// ParseHostPort 解析 host:port，供测试与调用方使用。
func ParseHostPort(addr string) (string, string, error) {
	// ParseHostPort 解析 host:port 字符串。
	// 参数 addr 必须包含端口；返回 host 与 port 字符串，格式非法返回错误。
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return "", "", fmt.Errorf("invalid address %q: %w", addr, err)
	}
	if strings.TrimSpace(h) == "" || p == "" {
		return "", "", errors.New("empty host or port")
	}
	return h, p, nil
}
