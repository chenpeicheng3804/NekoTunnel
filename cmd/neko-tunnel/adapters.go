// 本文件实现 panel 所需的三个 Provider 适配器与出口 Dialer。
package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"time"

	"nekotunnel/internal/access"
	"nekotunnel/internal/accessstore"
	"nekotunnel/internal/exitstate"
	"nekotunnel/internal/panel"
	"nekotunnel/internal/pool"
	"nekotunnel/internal/proxy"
	"nekotunnel/internal/runtimelog"
	"nekotunnel/internal/stats"
	"nekotunnel/internal/sync"
	"nekotunnel/internal/tunnelconfig"
	"nekotunnel/internal/tunnelconfigstore"
)

// accessProvider 把 access.Controller 适配为 panel.AccessProvider。
//
// 适配器放在 main 包而非 access 包，避免 access 依赖 panel，保持两个内部包解耦。
// 读返回规则快照，写同时更新内存与 Redis（真相源），实现不重启热更新且持久。
type accessProvider struct {
	ctl   *access.Controller
	store *accessstore.Store
}

// GetAccessRules 返回当前名单快照，供面板展示。
func (a *accessProvider) GetAccessRules() panel.AccessRules {
	r := a.ctl.Rules()
	return panel.AccessRules{
		Whitelist: r.Whitelist, Blacklist: r.Blacklist, Bypass: r.Bypass,
	}
}

// UpdateAccessRules 校验并原子替换名单，然后写回 Redis 真相源。
//
// 流程：保存旧快照 → UpdateRule（校验并替换内存）→ Save（持久化并广播）。
// 若持久化失败则回滚内存到旧规则，避免"内存已改、Redis 未改"导致下次重载丢失更新；
// 格式非法由 UpdateRule 拒绝，不会污染 Redis。store 为 nil 时退化为纯内存更新。
func (a *accessProvider) UpdateAccessRules(rules panel.AccessRules) error {
	rule := access.Rule{
		Whitelist: rules.Whitelist, Blacklist: rules.Blacklist, Bypass: rules.Bypass,
	}
	prev := a.ctl.Rules()
	if err := a.ctl.UpdateRule(rule); err != nil {
		return err
	}
	if a.store != nil {
		if err := a.store.Save(context.Background(), rule); err != nil {
			_ = a.ctl.UpdateRule(prev) // 回滚内存，保持与 Redis 一致
			return fmt.Errorf("persist access rules: %w", err)
		}
	}
	return nil
}

// logProvider 把 runtimelog.Logger 适配为 panel.LogProvider，只暴露只读查询。
type logProvider struct{ logger *runtimelog.Logger }

// Query 按面板参数查询运行日志，并转换为面板 DTO。
func (l *logProvider) Query(category, level, keyword string, limit int) []panel.LogEntry {
	if l == nil || l.logger == nil {
		return []panel.LogEntry{}
	}
	entries := l.logger.Query(runtimelog.LogQuery{
		Category: runtimelog.Category(category),
		Level:    level, Keyword: keyword, Limit: limit,
	})
	out := make([]panel.LogEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, panel.LogEntry{
			Time: e.Time, Category: string(e.Category), Level: e.Level, Message: e.Message,
		})
	}
	return out
}

// Counts 返回并转换各分类日志条数。
func (l *logProvider) Counts() map[string]int {
	if l == nil || l.logger == nil {
		return map[string]int{}
	}
	src := l.logger.Counts()
	out := make(map[string]int, len(src))
	for k, v := range src {
		out[string(k)] = v
	}
	return out
}

// proxyConfigProvider 把 tunnelconfig.Store 适配为 panel.ProxyConfigProvider。
type proxyConfigProvider struct {
	store      *tunnelconfig.Store
	persistent *tunnelconfigstore.Store
}

func (p *proxyConfigProvider) GetProxyConfig() tunnelconfig.Config {
	if p == nil || p.store == nil {
		return tunnelconfig.Config{}
	}
	return p.store.GetForPanel()
}

// UpdateProxyConfig 更新内存快照，并把带真实凭证的配置写回 Redis 真相源；
// 持久化失败时回滚内存，避免下次重载丢失更新。
func (p *proxyConfigProvider) UpdateProxyConfig(cfg tunnelconfig.Config) error {
	if p == nil || p.store == nil {
		return fmt.Errorf("proxy config store not ready")
	}
	prev := p.store.Get()
	if err := p.store.UpdateFromPanel(cfg); err != nil {
		return err
	}
	if p.persistent != nil {
		final := p.store.Get()
		if err := p.persistent.Save(context.Background(), final); err != nil {
			_ = p.store.Update(prev)
			return fmt.Errorf("persist proxy config: %w", err)
		}
	}
	return nil
}

// exitControlProvider 把出口池的手动启停接到面板，并持久化到 Redis 真相源。
type exitControlProvider struct {
	pool  *pool.Pool
	state *exitstate.Store
}

// SetExitEnabled 先改内存可用状态，再写 Redis；持久化失败回滚内存，
// 避免下次重载时手动启停状态丢失。
func (p *exitControlProvider) SetExitEnabled(id string, enabled bool) error {
	if err := p.pool.SetEnabled(id, enabled); err != nil {
		return err
	}
	if p.state != nil {
		if err := p.state.Set(context.Background(), id, !enabled); err != nil {
			_ = p.pool.SetEnabled(id, !enabled)
			return fmt.Errorf("persist exit state: %w", err)
		}
	}
	return nil
}

// exitProvider 把 pool.Pool 适配为 panel.ExitsProvider。
//
// 出口信息取 pool 的快照，并按 Score/Enabled 补充健康状态与分数。
type exitProvider struct {
	pool *pool.Pool
}

// List 返回面板展示的出口列表。
func (e *exitProvider) List() []panel.ExitInfo {
	exits := e.pool.List()
	out := make([]panel.ExitInfo, 0, len(exits))
	for _, x := range exits {
		out = append(out, panel.ExitInfo{
			ID:       x.ID,
			Endpoint: x.Endpoint,
			City:     x.City,
			Province: x.Province,
			Score:    e.pool.Score(x.ID),
			Enabled:  e.pool.Enabled(x.ID),
		})
	}
	return out
}

// statsProvider 把 stats.Collector 适配为 panel.StatsProvider。
type statsProvider struct {
	collector *stats.Collector
}

// Snapshot 返回总体统计与域名维度统计。
//
// Totals 返回 (请求数, 失败数, 活跃连接)；DomainSnapshot 的字节数汇总到域名计数，
// 面板只需展示请求热度，故用 Requests 作为每个域名的数值。
func (s *statsProvider) Snapshot() panel.Stats {
	req, fail, active := s.collector.Totals()
	domains := make(map[string]uint64)
	for host, d := range s.collector.DomainSnapshot() {
		domains[host] = d.Requests
	}
	return panel.Stats{
		Requests: req, Failures: fail, Active: active, Domains: domains,
	}
}

// statusProvider 把 sync.Syncer 适配为 panel.StatusProvider。
//
// Connected 由外部原子布尔提供：Syncer 首次全量同步成功后置 true。
type statusProvider struct {
	syncer    *sync.Syncer
	connected *atomicBool
}

// Version 返回当前同步到的出口版本号。
func (s *statusProvider) Version() uint64 { return s.syncer.Version() }

// Connected 返回与服务端 API 的连接状态。
func (s *statusProvider) Connected() bool { return s.connected.Load() }

// atomicBool 是轻量的原子布尔，避免为单一标志引入额外依赖。
type atomicBool struct{ v chan bool }

// newAtomicBool 创建初始值为 false 的 atomicBool。
func newAtomicBool() *atomicBool {
	ch := make(chan bool, 1)
	ch <- false
	return &atomicBool{v: ch}
}

// Load 读取当前值（取出后再放回，保持通道中始终有一个值）。
func (b *atomicBool) Load() bool {
	v := <-b.v
	b.v <- v
	return v
}

// Store 写入新值。
func (b *atomicBool) Store(v bool) {
	<-b.v
	b.v <- v
}

// exitConnectTimeout 是与出口本地代理完成 CONNECT 握手的最长等待时间。
const exitConnectTimeout = 10 * time.Second

// bufferedConn 让后续读取复用 CONNECT 响应阶段的 bufio.Reader，
// 避免 Reader 预读的隧道数据（如紧随其后的 TLS ClientHello）被丢弃。
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// CloseWrite 转发到底层 TCP 连接，使 relay 在客户端断开后能结束上行读取。
// bufferedConn 只嵌入 net.Conn 接口，不会自动暴露动态类型的 CloseWrite 方法。
func (c *bufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// dialExitTunnel 连接出口 Endpoint，并通过出口末端的本地 HTTP 代理发起 CONNECT，
// 返回的连接已是到 addr 的透明 TCP 隧道，可直接中继 TLS ClientHello 等任意字节。
//
// 为什么必须 CONNECT：出口 Endpoint 是 frp TCP 映射，落到 client 的
// internal/proxy.Server（HTTP/SOCKS5 代理）。若把 SOCKS5 CONNECT 收到的 TLS
// 裸字节直接转发过去，本地代理会按 HTTP 请求解析并断开，表现为
// SSL_ERROR_SYSCALL / unexpected eof；HTTP 请求恰好能被解析，所以只有 HTTPS 异常。
// 本地代理按 RULES N10 免认证，因此不携带 Proxy-Authorization。
func dialExitTunnel(ctx context.Context, network, endpoint, addr string) (net.Conn, error) {
	var nd net.Dialer
	conn, err := nd.DialContext(ctx, network, endpoint)
	if err != nil {
		return nil, err
	}
	fail := func(e error) (net.Conn, error) {
		_ = conn.Close()
		return nil, e
	}
	_ = conn.SetDeadline(time.Now().Add(exitConnectTimeout))
	request := "CONNECT " + addr + " HTTP/1.1\r\nHost: " + addr + "\r\n\r\n"
	if _, err := io.WriteString(conn, request); err != nil {
		return fail(fmt.Errorf("exit CONNECT write: %w", err))
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return fail(fmt.Errorf("exit CONNECT response: %w", err))
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fail(fmt.Errorf("exit CONNECT rejected: %s", resp.Status))
	}
	_ = conn.SetDeadline(time.Time{})
	return &bufferedConn{Conn: conn, reader: br}, nil
}

// exitDialer 从出口池选择一个出口建立连接，作为代理的 Dialer。
//
// 每次拨号：pool.Get 取出口（O(1)）→ 经出口本地代理 CONNECT 建立到目标的隧道 →
// 成功 Report(success)，失败 Report(fail) 并换下一个出口；连接建立后 Release 归还。
// OnConnect 钩子用于名单/绕过检查，由 access.Controller 提供。
type exitDialer struct {
	pool      *pool.Pool
	access    *access.Controller
	collector *stats.Collector
	logger    *runtimelog.Logger
	maxRetry  int
}

// Dial 实现 proxy.Dialer：选择一个出口并连接到 addr。
//
// 参数 addr 是业务目标地址；绕过时直连目标，否则经出口本地代理 CONNECT 建隧道。
// 重试上限为 maxRetry（<=0 时用 3）；全部失败返回最后一个错误。
func (d *exitDialer) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err == nil && d.access != nil && d.access.ShouldBypass(host) {
		var nd net.Dialer
		return nd.DialContext(ctx, network, addr)
	}
	retry := d.maxRetry
	if retry <= 0 {
		retry = 3
	}
	var lastErr error
	for i := 0; i < retry; i++ {
		exit, err := d.pool.Get()
		if err != nil {
			lastErr = err
			continue
		}
		start := nowFunc()
		conn, err := dialExitTunnel(ctx, network, exit.Endpoint, addr)
		d.pool.Report(exit.ID, err == nil, nowFunc().Sub(start))
		if err == nil {
			d.pool.Release(exit.ID)
			// 把本次选中的出口写回请求上下文，供访问日志的"上游"字段使用。
			proxy.UpstreamFromContext(ctx, exit.Endpoint)
			if d.logger != nil {
				d.logger.Proxy(runtimelog.ProxyEvent{
					Level: "INFO",
					Message: fmt.Sprintf("[出口选择] 客户端拨号 %s 命中出口 %s(%s) 健康分 %d",
						addr, exit.ID, exit.Endpoint, d.pool.Score(exit.ID)),
				})
			}
			if d.collector != nil {
				d.collector.Add(stats.Record{Host: addr, Protocol: "exit", Success: true})
			}
			return conn, nil
		}
		if d.logger != nil {
			d.logger.Proxy(runtimelog.ProxyEvent{
				Level:   "WARNING",
				Message: fmt.Sprintf("[出口失败] 出口 %s(%s) 拨号 %s 失败: %v", exit.ID, exit.Endpoint, addr, err),
			})
		}
		d.pool.Release(exit.ID)
		lastErr = err
	}
	if d.collector != nil {
		d.collector.Add(stats.Record{Host: addr, Protocol: "exit", Success: false, FailReason: "no exit"})
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no available exit")
	}
	log.Printf("exit dial failed for %s: %v", addr, lastErr)
	return nil, lastErr
}

// nowFunc 是可替换的时钟函数，便于测试衡量延迟上报。
var nowFunc = func() time.Time { return time.Now() }
