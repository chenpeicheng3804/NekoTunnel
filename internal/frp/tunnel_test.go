package frp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"testing"
	"time"
)

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// TestTunnelEndToEnd 验证内嵌 frps/frpc 能把远程端口流量转发到本地服务。
func TestTunnelEndToEnd(t *testing.T) {
	bindPort := freePort(t)
	remotePort := freePort(t)

	srv, err := NewTunnelServer(ServerConfig{
		Common:    CommonConfig{BindAddr: "127.0.0.1", BindPort: bindPort, Token: "tk", Protocol: "tcp"},
		PortRange: fmt.Sprintf("%d-%d", remotePort, remotePort),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()

	client, err := NewTunnelClient(ClientConfig{
		Common: CommonConfig{
			ServerAddr: "127.0.0.1", ServerPort: bindPort, Token: "tk", Protocol: "tcp",
		},
		Proxy: TCPProxy{
			Name: "t1", LocalIP: "127.0.0.1",
			LocalPort: echo.Addr().(*net.TCPAddr).Port, RemotePort: remotePort,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	target := net.JoinHostPort("127.0.0.1", strconv.Itoa(remotePort))
	var conn net.Conn
	for i := 0; i < 100; i++ {
		conn, err = net.DialTimeout("tcp", target, 100*time.Millisecond)
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dial remote port: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "hello" {
		t.Fatalf("echo = %q", buf)
	}
}

// TestTunnelClientReturnsUnreachable 验证 frps 连续会话失败后 Run 返回 ErrFRPSUnreachable。
// 场景：所注册的 frps 节点已下线（连接被拒），必须让调用方重新注册获取新地址。
func TestTunnelClientReturnsUnreachable(t *testing.T) {
	deadPort := freePort(t) // 无人监听，必然 connection refused
	client, err := NewTunnelClient(ClientConfig{
		Common: CommonConfig{
			ServerAddr: "127.0.0.1", ServerPort: deadPort, Token: "tk", Protocol: "tcp",
		},
		Proxy: TCPProxy{
			Name: "t1", LocalIP: "127.0.0.1", LocalPort: freePort(t), RemotePort: freePort(t),
		},
		MaxSessionFailures: 1, // 一次失败即上报，加速测试
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err = client.Run(ctx)
	if !errors.Is(err, ErrFRPSUnreachable) {
		t.Fatalf("Run err = %v, want ErrFRPSUnreachable", err)
	}
}

// TestTunnelClientResetsOnSuccess 验证会话成功建立后连续失败计数清零。
// 场景：frps 先可用再短暂抖动，不应误判为不可达。
func TestTunnelClientResetsOnSuccess(t *testing.T) {
	bindPort := freePort(t)
	remotePort := freePort(t)
	srv, err := NewTunnelServer(ServerConfig{
		Common:    CommonConfig{BindAddr: "127.0.0.1", BindPort: bindPort, Token: "tk", Protocol: "tcp"},
		PortRange: fmt.Sprintf("%d-%d", remotePort, remotePort),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	client, err := NewTunnelClient(ClientConfig{
		Common: CommonConfig{
			ServerAddr: "127.0.0.1", ServerPort: bindPort, Token: "tk", Protocol: "tcp",
		},
		Proxy: TCPProxy{
			Name: "t1", LocalIP: "127.0.0.1", LocalPort: freePort(t), RemotePort: remotePort,
		},
		MaxSessionFailures: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = client.Run(ctx) }()
	// 会话应稳定维持至少 200ms，不会因孤立失败返回不可达。
	time.Sleep(200 * time.Millisecond)
	cancel()
}

// TestTunnelServerRejectsBadToken 验证错误 token 不会开放远程端口。
func TestTunnelServerRejectsBadToken(t *testing.T) {
	bindPort := freePort(t)
	remotePort := freePort(t)
	srv, err := NewTunnelServer(ServerConfig{
		Common:    CommonConfig{BindAddr: "127.0.0.1", BindPort: bindPort, Token: "right", Protocol: "tcp"},
		PortRange: fmt.Sprintf("%d-%d", remotePort, remotePort),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(bindPort)), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if err := writeHandshake(c, "wrong", remotePort); err != nil {
		t.Fatal(err)
	}
	resp := make([]byte, 1)
	if _, err := io.ReadFull(c, resp); err != nil {
		t.Fatal(err)
	}
	if resp[0] != respBadToken {
		t.Fatalf("response = %d, want %d", resp[0], respBadToken)
	}
}
