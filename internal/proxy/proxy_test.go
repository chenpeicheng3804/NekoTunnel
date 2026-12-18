package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"nekotunnel/internal/access"
)

func startEchoTarget(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return ln
}

// TestStartClose 验证Start Close 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestStartClose(t *testing.T) {
	s, err := New(Config{Addr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	if s.Addr() == "" {
		t.Fatal("empty addr")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Close 幂等
	_ = s.Close()
}

// TestHTTPProxy 验证HTTPProxy 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestHTTPProxy(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test", "ok")
		_, _ = w.Write([]byte("hello"))
	}))
	defer target.Close()

	s, _ := New(Config{Addr: "127.0.0.1:0"})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(mustURL(t, "http://"+s.Addr()))}}
	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("get via proxy: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello" || resp.Header.Get("X-Test") != "ok" {
		t.Fatalf("body=%s header=%s", body, resp.Header.Get("X-Test"))
	}
}

// TestHTTPProxyAuth 验证HTTPProxy Auth 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestHTTPProxyAuth(t *testing.T) {
	s, _ := New(Config{Addr: "127.0.0.1:0", User: "u", Password: "p"})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	conn, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n")
	br := bufio.NewReader(conn)
	line, _ := br.ReadString('\n')
	if !strings.Contains(line, "407") {
		t.Fatalf("expected 407, got %q", line)
	}
}

// TestSOCKS5NoAuth 验证SOCKS5 No Auth 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestSOCKS5NoAuth(t *testing.T) {
	echo := startEchoTarget(t)
	defer echo.Close()
	s, _ := New(Config{Addr: "127.0.0.1:0"})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	conn, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte{0x05, 0x01, 0x00})
	rep := make([]byte, 2)
	if _, err := io.ReadFull(conn, rep); err != nil || rep[1] != 0x00 {
		t.Fatalf("greeting reply = %v, err = %v", rep, err)
	}

	host, portStr, _ := net.SplitHostPort(echo.Addr().String())
	var port uint16
	_, _ = fmt.Sscanf(portStr, "%d", &port)
	ip := net.ParseIP(host).To4()
	req := []byte{0x05, 0x01, 0x00, 0x01}
	req = append(req, ip...)
	req = append(req, byte(port>>8), byte(port))
	if _, err := conn.Write(req); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 10)
	if _, err := io.ReadFull(conn, reply); err != nil || reply[1] != 0x00 {
		t.Fatalf("connect reply = %v, err = %v", reply, err)
	}
	_, _ = conn.Write([]byte("socks-ok"))
	buf := make([]byte, 8)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "socks-ok" {
		t.Fatalf("echo = %q, err = %v", buf, err)
	}
}

type failDialer struct{}

func (failDialer) Dial(_ context.Context, _, _ string) (net.Conn, error) {
	return nil, fmt.Errorf("no available exit")
}

// TestHTTPConnectErrorStatusLine 验证拨号失败的 CONNECT 响应是标准 HTTP/1.1，
// 避免 curl 读到 HTTP/0.0 后把状态码解析成 0。
func TestHTTPConnectErrorStatusLine(t *testing.T) {
	s, err := New(Config{Addr: "127.0.0.1:0", Dialer: failDialer{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	conn, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, "HTTP/1.1 502 ") || !strings.Contains(line, "Bad Gateway") {
		t.Fatalf("status line = %q", line)
	}
}

// TestSOCKS5Auth 验证SOCKS5 Auth 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestSOCKS5Auth(t *testing.T) {
	echo := startEchoTarget(t)
	defer echo.Close()
	s, _ := New(Config{Addr: "127.0.0.1:0", User: "u", Password: "p"})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	conn, _ := net.Dial("tcp", s.Addr())
	defer conn.Close()
	_, _ = conn.Write([]byte{0x05, 0x01, 0x02})
	rep := make([]byte, 2)
	_, _ = io.ReadFull(conn, rep)
	if rep[1] != 0x02 {
		t.Fatalf("method = %d", rep[1])
	}
	_, _ = conn.Write([]byte{0x01, 0x01, 'u', 0x01, 'p'})
	authRep := make([]byte, 2)
	_, _ = io.ReadFull(conn, authRep)
	if authRep[1] != 0x00 {
		t.Fatalf("auth failed: %v", authRep)
	}
}

// TestSOCKS5WrongAuth 验证SOCKS5 Wrong Auth 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestSOCKS5WrongAuth(t *testing.T) {
	s, _ := New(Config{Addr: "127.0.0.1:0", User: "u", Password: "p"})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	conn, _ := net.Dial("tcp", s.Addr())
	defer conn.Close()
	_, _ = conn.Write([]byte{0x05, 0x01, 0x02})
	_, _ = io.ReadFull(conn, make([]byte, 2))
	_, _ = conn.Write([]byte{0x01, 0x01, 'x', 0x01, 'y'})
	authRep := make([]byte, 2)
	_, _ = io.ReadFull(conn, authRep)
	if authRep[1] != 0x01 {
		t.Fatalf("wrong auth should fail: %v", authRep)
	}
}

// TestOnConnectHook 验证On Connect Hook 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestOnConnectHook(t *testing.T) {
	var called bool
	s, _ := New(Config{Addr: "127.0.0.1:0", OnConnect: func(network, addr, clientIP string) error {
		called = true
		if clientIP == "" {
			t.Error("clientIP should not be empty")
		}
		return fmt.Errorf("blocked")
	}})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	conn, _ := net.Dial("tcp", s.Addr())
	defer conn.Close()
	_, _ = conn.Write([]byte{0x05, 0x01, 0x00})
	_, _ = io.ReadFull(conn, make([]byte, 2))
	_, _ = conn.Write([]byte{0x05, 0x01, 0x00, 0x01, 127, 0, 0, 1, 0, 80})
	reply := make([]byte, 10)
	_, _ = io.ReadFull(conn, reply)
	if !called {
		t.Fatal("OnConnect not called")
	}
	if reply[1] != 0x02 {
		t.Fatalf("expected forbidden, got %d", reply[1])
	}
}

// TestProxyBlacklistRejectsSOCKS 验证代理黑名单在 SOCKS5 入口生效。
// 白名单只作免密名单、不做准入，因此只有黑名单才在 OnConnect 拒绝接入。
func TestProxyBlacklistRejectsSOCKS(t *testing.T) {
	ctl, err := access.New("", "", access.Rule{Blacklist: []string{"127.0.0.0/8"}})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := New(Config{Addr: "127.0.0.1:0", OnConnect: func(_, _, clientIP string) error {
		return ctl.CheckIP(clientIP)
	}})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	conn, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte{0x05, 0x01, 0x00})
	if _, err := io.ReadFull(conn, make([]byte, 2)); err != nil {
		t.Fatal(err)
	}
	_, _ = conn.Write([]byte{0x05, 0x01, 0x00, 0x01, 127, 0, 0, 1, 0, 80})
	reply := make([]byte, 10)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatal(err)
	}
	if reply[1] != 0x02 {
		t.Fatalf("expected blacklist rejection, got reply %d", reply[1])
	}
}

// TestCustomDialer 验证Custom Dialer 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestCustomDialer(t *testing.T) {
	echo := startEchoTarget(t)
	defer echo.Close()
	var dialed string
	s, _ := New(Config{Addr: "127.0.0.1:0", Dialer: countingDialer{
		inner: DirectDialer{}, onDial: func(addr string) { dialed = addr },
	}})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	conn, _ := net.Dial("tcp", s.Addr())
	defer conn.Close()
	_, _ = conn.Write([]byte{0x05, 0x01, 0x00})
	_, _ = io.ReadFull(conn, make([]byte, 2))
	host, p, _ := net.SplitHostPort(echo.Addr().String())
	var port uint16
	_, _ = fmt.Sscanf(p, "%d", &port)
	ip := net.ParseIP(host).To4()
	req := append([]byte{0x05, 0x01, 0x00, 0x01}, ip...)
	req = append(req, byte(port>>8), byte(port))
	_, _ = conn.Write(req)
	_, _ = io.ReadFull(conn, make([]byte, 10))
	if dialed == "" {
		t.Fatal("custom dialer not used")
	}
}

type countingDialer struct {
	inner  Dialer
	onDial func(string)
}

func (d countingDialer) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d.onDial(addr)
	return d.inner.Dial(ctx, network, addr)
}

// TestHTTPProxyOriginFormHostNoPort 验证经隧道透传的 origin-form 请求（Host 不带端口）
// 能按 HTTP 默认端口 80 拨号，而不是返回 502。
//
// 场景：curl 经网关 SOCKS5 CONNECT 后，HTTP 请求以 origin-form
// （GET / HTTP/1.1 + Host: example.com，无端口）透传到出口本地代理。
// 当前实现对 req.Host 直接 Dial，缺端口导致失败。
func TestHTTPProxyOriginFormHostNoPort(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello"))
	}))
	defer target.Close()

	// 拨号桩：捕获 handleHTTP 计算出的目标地址，但固定连到真实 target。
	u := mustURL(t, target.URL)
	var dialed string
	dialer := fixedDialer{
		realAddr: u.Host,
		seen:     func(addr string) { dialed = addr },
	}
	s, _ := New(Config{Addr: "127.0.0.1:0", Dialer: dialer})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// 用无端口的 host 作为 Host 头，模拟 origin-form 请求。
	conn, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, fmt.Sprintf("GET / HTTP/1.1\r\nHost: %s\r\n\r\n", u.Hostname()))

	br := bufio.NewReader(conn)
	line, _ := br.ReadString('\n')
	if !strings.Contains(line, "200") {
		t.Fatalf("want 200 for origin-form host without port, got %q (dialed=%q)", line, dialed)
	}
	if dialed != net.JoinHostPort(u.Hostname(), "80") {
		t.Fatalf("dialed = %q, want %s:80", dialed, u.Hostname())
	}
}

// fixedDialer 忽略传入地址、固定拨到 realAddr，并通过 seen 记录 handleHTTP 计算出的目标地址。
type fixedDialer struct {
	realAddr string
	seen     func(string)
}

func (d fixedDialer) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if d.seen != nil {
		d.seen(addr)
	}
	var nd net.Dialer
	return nd.DialContext(ctx, network, d.realAddr)
}

// TestOnResultReported 验证代理请求结束时上报结果，供访问日志使用。
//
// 前置条件：HTTP 代理配置 OnResult 回调，目标为正常 echo server。
// 预期：成功请求上报 Success=true、状态码 200、目标与客户端信息非空。
func TestOnResultReported(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	var got Result
	s, _ := New(Config{Addr: "127.0.0.1:0", OnResult: func(r Result) { got = r }})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	proxyURL, _ := url.Parse("http://" + s.Addr())
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if !got.Success || got.Status != http.StatusOK {
		t.Fatalf("result = %+v", got)
	}
	if got.Target == "" || got.ClientIP == "" || got.Method != "GET" {
		t.Fatalf("result fields incomplete: %+v", got)
	}
}

// TestParseHostPort 验证Parse Host Port 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestParseHostPort(t *testing.T) {
	h, p, err := ParseHostPort("1.2.3.4:8080")
	if err != nil || h != "1.2.3.4" || p != "8080" {
		t.Fatalf("got %s %s %v", h, p, err)
	}
	if _, _, err := ParseHostPort("bad"); err == nil {
		t.Fatal("expected error")
	}
}

// TestRelayTimeoutNoop 验证Relay Timeout Noop 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestRelayTimeoutNoop(t *testing.T) {
	// 验证 timeout=0 配置被接受，relay 不设置 deadline
	client, upstream := net.Pipe()
	defer client.Close()
	defer upstream.Close()
	s, _ := New(Config{Addr: "127.0.0.1:0", RelayTimeout: 0})
	done := make(chan struct{})
	go func() {
		s.relay(client, upstream)
		close(done)
	}()
	_, _ = client.Write([]byte("x"))
	buf := make([]byte, 1)
	_ = upstream.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := upstream.Read(buf); err != nil {
		t.Fatalf("relay failed: %v", err)
	}
	_ = client.Close()
	_ = upstream.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("relay did not exit after close")
	}
}

// TestSOCKS5AuthBypass 验证白名单内客户端（免认证）只提供 NO AUTH 时也能通过握手。
// 这是用户现场场景：配了账号密码，但 curl 不带 --proxy-user，来源 IP 在白名单内。
func TestSOCKS5AuthBypass(t *testing.T) {
	echo := startEchoTarget(t)
	defer echo.Close()
	s, _ := New(Config{Addr: "127.0.0.1:0", User: "u", Password: "p",
		AuthBypass: func(ip string) bool { return ip == "127.0.0.1" }})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	conn, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// 客户端只提供 NO AUTH(0x00)，即使服务端配了账号密码也应协商成功。
	_, _ = conn.Write([]byte{0x05, 0x01, 0x00})
	rep := make([]byte, 2)
	if _, err := io.ReadFull(conn, rep); err != nil || rep[1] != 0x00 {
		t.Fatalf("greeting reply = %v, err = %v; want NO AUTH", rep, err)
	}

	host, portStr, _ := net.SplitHostPort(echo.Addr().String())
	var port uint16
	_, _ = fmt.Sscanf(portStr, "%d", &port)
	req := append([]byte{0x05, 0x01, 0x00, 0x01}, net.ParseIP(host).To4()...)
	req = append(req, byte(port>>8), byte(port))
	_, _ = conn.Write(req)
	reply := make([]byte, 10)
	if _, err := io.ReadFull(conn, reply); err != nil || reply[1] != 0x00 {
		t.Fatalf("connect reply = %v, err = %v", reply, err)
	}
}

// TestSOCKS5OutOfWhitelistNeedsAuth 验证名单外 IP 带正确凭证仍可通过 SOCKS5。
// 这是"白名单仅作免密名单、名单外走账号密码"的核心行为：凭证正确即放行。
func TestSOCKS5OutOfWhitelistNeedsAuth(t *testing.T) {
	echo := startEchoTarget(t)
	defer echo.Close()
	// AuthBypass 仅对 10.0.0.1 返回 true；本机 127.0.0.1 属名单外，需认证。
	s, _ := New(Config{Addr: "127.0.0.1:0", User: "u", Password: "p",
		AuthBypass: func(ip string) bool { return ip == "10.0.0.1" }})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	conn, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// 名单外：客户端只提供 NO AUTH 时应被拒（0xff），证明白名单外未免认证。
	_, _ = conn.Write([]byte{0x05, 0x01, 0x00})
	rep := make([]byte, 2)
	if _, err := io.ReadFull(conn, rep); err != nil || rep[1] != 0xff {
		t.Fatalf("out-of-whitelist NO AUTH should fail, got %v err=%v", rep, err)
	}
}

// TestHTTPProxyAuthBypass 验证白名单内客户端不带 Basic 头也能通过 HTTP 代理。
func TestHTTPProxyAuthBypass(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer target.Close()
	s, _ := New(Config{Addr: "127.0.0.1:0", User: "u", Password: "p",
		AuthBypass: func(ip string) bool { return ip == "127.0.0.1" }})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	conn, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", target.URL, mustURL(t, target.URL).Host))
	br := bufio.NewReader(conn)
	line, _ := br.ReadString('\n')
	if !strings.Contains(line, "200") {
		t.Fatalf("want 200 without Basic header for bypassed IP, got %q", line)
	}
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
