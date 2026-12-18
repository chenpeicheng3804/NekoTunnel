// 本文件实现内嵌 frp 数据面：server 监听 bind_port 并为注册的 remote_port
// 开放监听；client 连接 server 后把 remote_port 流量转发到本地代理端口。
//
// 这是为 NekoTunnel 设计的最小 TCP 反向隧道，不兼容完整 frp 协议；
// 配置字段沿用 frp_*，便于注册响应与现有校验复用。
package frp

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	tunnelMagic = "NEKOFRP1"

	frameData  byte = 0x01
	frameNew   byte = 0x02
	frameClose byte = 0x03

	respOK       byte = 0x00
	respBadToken byte = 0x01
	respPortBusy byte = 0x02

	maxFrameSize  = 1 << 20
	maxTokenBytes = 4096
	frameBufSize  = 32 * 1024
)

// TunnelServer 是内嵌 frps：接受 frpc 控制连接并开放远程端口。
type TunnelServer struct {
	cfg      ServerConfig
	ln       net.Listener
	nextID   atomic.Uint64
	mu       sync.Mutex
	sessions map[int]*serverSession
	closed   bool
	wg       sync.WaitGroup
}

// NewTunnelServer 创建内嵌 frps。
func NewTunnelServer(cfg ServerConfig) (*TunnelServer, error) {
	if err := ValidateServer(cfg); err != nil {
		return nil, fmt.Errorf("validate frps config: %w", err)
	}
	if cfg.Common.BindAddr == "" {
		cfg.Common.BindAddr = "0.0.0.0"
	}
	return &TunnelServer{cfg: cfg, sessions: make(map[int]*serverSession)}, nil
}

// Start 开始监听 frps 控制端口。
func (s *TunnelServer) Start() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("tunnel server closed")
	}
	addr := addrOf(s.cfg.Common.BindAddr, s.cfg.Common.BindPort)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("listen frps %s: %w", addr, err)
	}
	s.ln = ln
	s.mu.Unlock()

	s.wg.Add(1)
	go s.acceptLoop()
	return nil
}

// Addr 返回实际监听地址，BindPort=0 时用于测试获取随机端口。
func (s *TunnelServer) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// Close 关闭 frps 及所有会话，幂等。
func (s *TunnelServer) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ln := s.ln
	sessions := make([]*serverSession, 0, len(s.sessions))
	for _, sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.mu.Unlock()

	var err error
	if ln != nil {
		err = ln.Close()
	}
	for _, sess := range sessions {
		sess.close()
	}
	s.wg.Wait()
	return err
}

func (s *TunnelServer) acceptLoop() {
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
			s.handleControl(conn)
		}()
	}
}

func (s *TunnelServer) handleControl(conn net.Conn) {
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	token, remotePort, err := readHandshake(conn)
	if err != nil || token == "" || remotePort <= 0 || remotePort > 65535 {
		_ = conn.Close()
		return
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(s.cfg.Common.Token)) != 1 {
		_, _ = conn.Write([]byte{respBadToken})
		_ = conn.Close()
		return
	}
	remoteLn, err := net.Listen("tcp", addrOf(s.cfg.Common.BindAddr, remotePort))
	if err != nil {
		_, _ = conn.Write([]byte{respPortBusy})
		_ = conn.Close()
		return
	}
	_ = conn.SetDeadline(time.Time{})

	sess := &serverSession{server: s, remotePort: remotePort, remoteLn: remoteLn, ctrl: conn, conns: make(map[uint64]net.Conn)}
	s.mu.Lock()
	old := s.sessions[remotePort]
	s.sessions[remotePort] = sess
	s.mu.Unlock()
	if old != nil {
		old.close()
	}
	if _, err := conn.Write([]byte{respOK}); err != nil {
		sess.close()
		return
	}

	sess.wg.Add(2)
	go func() {
		defer sess.wg.Done()
		sess.acceptRemote()
	}()
	go func() {
		defer sess.wg.Done()
		sess.readControl()
		s.finishSession(sess)
	}()
}

func (s *TunnelServer) finishSession(sess *serverSession) {
	sess.close()
	s.mu.Lock()
	if s.sessions[sess.remotePort] == sess {
		delete(s.sessions, sess.remotePort)
	}
	s.mu.Unlock()
}

type serverSession struct {
	server     *TunnelServer
	remotePort int
	remoteLn   net.Listener
	ctrl       net.Conn
	writeMu    sync.Mutex
	mu         sync.Mutex
	conns      map[uint64]net.Conn
	closeOnce  sync.Once
	wg         sync.WaitGroup
}

func (ss *serverSession) close() {
	ss.closeOnce.Do(func() {
		_ = ss.remoteLn.Close()
		_ = ss.ctrl.Close()
		ss.mu.Lock()
		for _, c := range ss.conns {
			_ = c.Close()
		}
		ss.conns = make(map[uint64]net.Conn)
		ss.mu.Unlock()
	})
}

func (ss *serverSession) writeCtrl(typ byte, payload []byte) error {
	frame := make([]byte, 5+len(payload))
	frame[0] = typ
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(payload)))
	copy(frame[5:], payload)
	ss.writeMu.Lock()
	defer ss.writeMu.Unlock()
	return writeAll(ss.ctrl, frame)
}

func (ss *serverSession) acceptRemote() {
	for {
		c, err := ss.remoteLn.Accept()
		if err != nil {
			ss.close()
			return
		}
		id := ss.server.nextID.Add(1)
		ss.mu.Lock()
		ss.conns[id] = c
		ss.mu.Unlock()
		if err := ss.writeCtrl(frameNew, idBytes(id)); err != nil {
			_ = c.Close()
			ss.close()
			return
		}
		ss.wg.Add(1)
		go func(id uint64, c net.Conn) {
			defer ss.wg.Done()
			ss.pumpRemote(id, c)
		}(id, c)
	}
}

func (ss *serverSession) pumpRemote(id uint64, c net.Conn) {
	buf := make([]byte, frameBufSize)
	for {
		n, err := c.Read(buf)
		if n > 0 {
			payload := make([]byte, 8+n)
			binary.BigEndian.PutUint64(payload[:8], id)
			copy(payload[8:], buf[:n])
			if werr := ss.writeCtrl(frameData, payload); werr != nil {
				ss.close()
				return
			}
		}
		if err != nil {
			ss.removeConn(id)
			_ = ss.writeCtrl(frameClose, idBytes(id))
			return
		}
	}
}

func (ss *serverSession) readControl() {
	br := bufio.NewReader(ss.ctrl)
	for {
		typ, payload, err := readFrame(br)
		if err != nil {
			return
		}
		if len(payload) < 8 {
			continue
		}
		id := binary.BigEndian.Uint64(payload[:8])
		switch typ {
		case frameData:
			ss.mu.Lock()
			c := ss.conns[id]
			ss.mu.Unlock()
			if c != nil {
				_ = writeAll(c, payload[8:])
			}
		case frameClose:
			if c := ss.removeConn(id); c != nil {
				_ = c.Close()
			}
		}
	}
}

func (ss *serverSession) removeConn(id uint64) net.Conn {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	c := ss.conns[id]
	delete(ss.conns, id)
	return c
}

// ErrFRPSUnreachable 表示 frps 连续多次会话失败（如节点下线、连接被拒），
// 调用方应重新注册以获取新的 frps 连接信息，而不是继续死守旧地址。
var ErrFRPSUnreachable = errors.New("frps unreachable after consecutive failures")

// defaultMaxSessionFailures 是连续会话失败的默认上限。
const defaultMaxSessionFailures = 3

// TunnelClient 是内嵌 frpc：连接 frps 并把远程端口流量转发到本地服务。
type TunnelClient struct {
	cfg         ClientConfig
	localAddr   string
	maxFailures int
}

// NewTunnelClient 创建内嵌 frpc。
func NewTunnelClient(cfg ClientConfig) (*TunnelClient, error) {
	if err := ValidateClient(cfg); err != nil {
		return nil, fmt.Errorf("validate frpc config: %w", err)
	}
	if cfg.Common.Protocol == "" {
		cfg.Common.Protocol = "tcp"
	}
	maxFailures := cfg.MaxSessionFailures
	if maxFailures <= 0 {
		maxFailures = defaultMaxSessionFailures
	}
	return &TunnelClient{
		cfg:         cfg,
		localAddr:   net.JoinHostPort(cfg.Proxy.LocalIP, strconv.Itoa(cfg.Proxy.LocalPort)),
		maxFailures: maxFailures,
	}, nil
}

// Run 持续保持 frpc 会话，直到 ctx 取消；短暂故障按退避重连。
//
// 连续会话失败达到 maxFailures 时返回 ErrFRPSUnreachable：典型场景是所注册的
// frps 节点已下线（connection refused / handshake 被拒），此时继续重连旧地址无意义，
// 调用方（neko-client）应据此重新注册，取得负载均衡选出的新 frps 信息再重连。
// 只要有一次会话成功建立，失败计数即清零，避免偶发抖动触发不必要的重新注册。
func (c *TunnelClient) Run(ctx context.Context) error {
	delay := time.Second
	consecutive := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := c.runOnce(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			consecutive++
			log.Printf("frpc session failed (%d/%d): %v", consecutive, c.maxFailures, err)
			if consecutive >= c.maxFailures {
				return fmt.Errorf("%w: %d consecutive failures, last: %v",
					ErrFRPSUnreachable, consecutive, err)
			}
		} else {
			// 会话曾成功建立，重置连续失败计数与退避。
			consecutive = 0
			delay = time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		if delay < 30*time.Second {
			delay *= 2
		}
	}
}

func (c *TunnelClient) runOnce(ctx context.Context) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addrOf(c.cfg.Common.ServerAddr, c.cfg.Common.ServerPort))
	if err != nil {
		return fmt.Errorf("dial frps: %w", err)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := writeHandshake(conn, c.cfg.Common.Token, c.cfg.Proxy.RemotePort); err != nil {
		_ = conn.Close()
		return fmt.Errorf("handshake: %w", err)
	}
	resp := make([]byte, 1)
	if _, err := io.ReadFull(conn, resp); err != nil {
		_ = conn.Close()
		return fmt.Errorf("read handshake response: %w", err)
	}
	if resp[0] != respOK {
		_ = conn.Close()
		return fmt.Errorf("frps rejected: code %d", resp[0])
	}
	_ = conn.SetDeadline(time.Time{})

	sess := &clientSession{
		ctrl: conn, localAddr: c.localAddr,
		conns: make(map[uint64]net.Conn), pending: make(map[uint64][]byte),
	}
	defer sess.close()
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			sess.close()
		case <-done:
		}
	}()
	defer close(done)
	return sess.readControl()
}

type clientSession struct {
	ctrl      net.Conn
	localAddr string
	writeMu   sync.Mutex
	mu        sync.Mutex
	conns     map[uint64]net.Conn
	pending   map[uint64][]byte
	closeOnce sync.Once
	wg        sync.WaitGroup
}

func (cs *clientSession) close() {
	cs.closeOnce.Do(func() {
		_ = cs.ctrl.Close()
		cs.mu.Lock()
		for _, c := range cs.conns {
			_ = c.Close()
		}
		cs.conns = make(map[uint64]net.Conn)
		cs.mu.Unlock()
		cs.wg.Wait()
	})
}

func (cs *clientSession) writeCtrl(typ byte, payload []byte) error {
	frame := make([]byte, 5+len(payload))
	frame[0] = typ
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(payload)))
	copy(frame[5:], payload)
	cs.writeMu.Lock()
	defer cs.writeMu.Unlock()
	return writeAll(cs.ctrl, frame)
}

func (cs *clientSession) readControl() error {
	br := bufio.NewReader(cs.ctrl)
	for {
		typ, payload, err := readFrame(br)
		if err != nil {
			return err
		}
		if len(payload) < 8 {
			continue
		}
		id := binary.BigEndian.Uint64(payload[:8])
		switch typ {
		case frameNew:
			cs.wg.Add(1)
			go func(id uint64) {
				defer cs.wg.Done()
				cs.connectLocal(id)
			}(id)
		case frameData:
			cs.mu.Lock()
			c := cs.conns[id]
			if c == nil {
				pending := append(cs.pending[id], payload[8:]...)
				if len(pending) > maxFrameSize {
					delete(cs.pending, id)
					cs.mu.Unlock()
					_ = cs.writeCtrl(frameClose, idBytes(id))
					continue
				}
				cs.pending[id] = pending
			}
			cs.mu.Unlock()
			if c != nil {
				_ = writeAll(c, payload[8:])
			}
		case frameClose:
			cs.mu.Lock()
			delete(cs.pending, id)
			cs.mu.Unlock()
			if c := cs.removeConn(id); c != nil {
				_ = c.Close()
			}
		}
	}
}

func (cs *clientSession) connectLocal(id uint64) {
	var d net.Dialer
	c, err := d.DialContext(context.Background(), "tcp", cs.localAddr)
	if err != nil {
		_ = cs.writeCtrl(frameClose, idBytes(id))
		return
	}
	cs.mu.Lock()
	cs.conns[id] = c
	pending := cs.pending[id]
	delete(cs.pending, id)
	cs.mu.Unlock()
	if len(pending) > 0 {
		if err := writeAll(c, pending); err != nil {
			_ = c.Close()
			return
		}
	}

	buf := make([]byte, frameBufSize)
	for {
		n, err := c.Read(buf)
		if n > 0 {
			payload := make([]byte, 8+n)
			binary.BigEndian.PutUint64(payload[:8], id)
			copy(payload[8:], buf[:n])
			if werr := cs.writeCtrl(frameData, payload); werr != nil {
				_ = c.Close()
				return
			}
		}
		if err != nil {
			cs.removeConn(id)
			_ = cs.writeCtrl(frameClose, idBytes(id))
			return
		}
	}
}

func (cs *clientSession) removeConn(id uint64) net.Conn {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	c := cs.conns[id]
	delete(cs.conns, id)
	return c
}

func writeHandshake(w io.Writer, token string, remotePort int) error {
	if len(token) > maxTokenBytes {
		return errors.New("token too long")
	}
	frame := make([]byte, 0, len(tunnelMagic)+2+len(token)+4)
	frame = append(frame, tunnelMagic...)
	frame = append(frame, byte(len(token)>>8), byte(len(token)))
	frame = append(frame, token...)
	var portBuf [4]byte
	binary.BigEndian.PutUint32(portBuf[:], uint32(remotePort))
	frame = append(frame, portBuf[:]...)
	return writeAll(w, frame)
}

func readHandshake(r io.Reader) (string, int, error) {
	magic := make([]byte, len(tunnelMagic))
	if _, err := io.ReadFull(r, magic); err != nil {
		return "", 0, err
	}
	if string(magic) != tunnelMagic {
		return "", 0, errors.New("invalid handshake magic")
	}
	var lenBuf [2]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return "", 0, err
	}
	n := int(binary.BigEndian.Uint16(lenBuf[:]))
	if n > maxTokenBytes {
		return "", 0, errors.New("token too long")
	}
	token := make([]byte, n)
	if _, err := io.ReadFull(r, token); err != nil {
		return "", 0, err
	}
	var portBuf [4]byte
	if _, err := io.ReadFull(r, portBuf[:]); err != nil {
		return "", 0, err
	}
	return string(token), int(binary.BigEndian.Uint32(portBuf[:])), nil
}

func readFrame(r io.Reader) (byte, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	n := int(binary.BigEndian.Uint32(head[1:]))
	if n > maxFrameSize {
		return 0, nil, errors.New("frame too large")
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return head[0], payload, nil
}

func idBytes(id uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], id)
	return b[:]
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func addrOf(host string, port int) string {
	if host == "" {
		host = "0.0.0.0"
	}
	if _, _, err := net.SplitHostPort(host); err == nil {
		return host
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}
