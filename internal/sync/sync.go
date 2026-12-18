// Package sync 实现网关状态同步：API 增量拉取 + Redis Pub/Sub 轻量通知。
package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"nekotunnel/internal/pool"
	"nekotunnel/internal/store"
)

// Client 是 API 客户端接口，便于测试。
type Client interface {
	Changes(ctx context.Context, since uint64) (uint64, []store.Proxy, bool, error)
	Snapshot(ctx context.Context) (uint64, []store.Proxy, error)
}

// HTTPClient 通过 HTTP 调用 NekoServer API。
type HTTPClient struct {
	// HTTPClient 通过 HTTP 调用 NekoServer API。
	// baseURL 为 API 基址（如 http://neko-server/api/v1），apiKey 置于 X-Neko-Key 头。
	baseURL string
	apiKey  string
	client  *http.Client
}

// NewHTTPClient 创建 API 客户端。
func NewHTTPClient(baseURL, apiKey string) *HTTPClient {
	// NewHTTPClient 创建 HTTPClient，HTTP 超时 10s。
	return &HTTPClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		client:  &http.Client{Timeout: 10 * time.Second},
	}
}

// Changes 拉取增量变更。
func (c *HTTPClient) Changes(ctx context.Context, since uint64) (uint64, []store.Proxy, bool, error) {
	// Changes 拉取自 since 之后的代理变更。
	//
	// 返回新版本号、upsert 的代理列表、是否有更多、错误。
	// 删除操作在响应中以 op=delete 表示，本实现只收集 upsert；
	// 删除由服务端版本号推进后网关全量校正处理。
	url := fmt.Sprintf("%s/pool/changes?since=%d", c.baseURL, since)
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Version uint64 `json:"version"`
			Changes []struct {
				Op    string      `json:"op"`
				Proxy store.Proxy `json:"proxy"`
			} `json:"changes"`
			HasMore bool `json:"has_more"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, url, &resp); err != nil {
		return 0, nil, false, err
	}
	if resp.Code != 0 {
		return 0, nil, false, fmt.Errorf("api code %d", resp.Code)
	}
	proxies := make([]store.Proxy, 0, len(resp.Data.Changes))
	for _, ch := range resp.Data.Changes {
		if ch.Op == "upsert" {
			proxies = append(proxies, ch.Proxy)
		}
	}
	return resp.Data.Version, proxies, resp.Data.HasMore, nil
}

// Snapshot 拉取全量快照。
func (c *HTTPClient) Snapshot(ctx context.Context) (uint64, []store.Proxy, error) {
	// Snapshot 拉取全量代理与当前版本号，用于冷启动。
	url := c.baseURL + "/pool/snapshot"
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Version uint64        `json:"version"`
			Items   []store.Proxy `json:"items"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, url, &resp); err != nil {
		return 0, nil, err
	}
	if resp.Code != 0 {
		return 0, nil, fmt.Errorf("api code %d", resp.Code)
	}
	return resp.Data.Version, resp.Data.Items, nil
}

func (c *HTTPClient) getJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Neko-Key", c.apiKey)
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http status %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Notifier 是版本变更通知接口。
type Notifier interface {
	Changes() <-chan uint64
}

// Config 是同步器配置。
type Config struct {
	PollInterval time.Duration
}

// Syncer 将代理状态同步到出口池。
//
// Start 不等待 neko-server：首次全量同步在后台进行，失败后按 PollInterval
// 自动重试；Notifier 或面板手动触发可立即重试。API 不可用时保留本地池，
// Connected() 反映最近一次同步是否成功。
type Syncer struct {
	client   Client
	notifier Notifier
	pool     *pool.Pool
	cfg      Config

	mu          sync.RWMutex
	version     uint64
	proxies     map[string]store.Proxy
	initialized bool
	connected   bool
	lastErr     string
	stop        chan struct{}
	done        chan struct{}
	wake        chan struct{}
}

// New 创建 Syncer。
func New(client Client, notifier Notifier, p *pool.Pool, cfg Config) *Syncer {
	// New 创建 Syncer。参数 client/notifier/pool/cfg 见类型说明。
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 5 * time.Second
	}
	return &Syncer{
		client: client, notifier: notifier, pool: p, cfg: cfg,
		proxies: make(map[string]store.Proxy),
		stop:    make(chan struct{}), done: make(chan struct{}), wake: make(chan struct{}, 1),
	}
}

// Start 启动后台同步循环，不等待首次同步完成。
func (s *Syncer) Start(ctx context.Context) {
	// 首次全量同步在 loop 内异步执行，避免 API 未就绪时阻塞 neko-tunnel 启动。
	go s.loop(ctx)
}

// Close 停止同步。
func (s *Syncer) Close() {
	// Close 停止同步循环，等待 goroutine 退出。
	select {
	case <-s.stop:
		return
	default:
		close(s.stop)
		<-s.done
	}
}

// Connected 返回最近一次同步是否成功。
func (s *Syncer) Connected() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.connected
}

// TriggerSync 手动触发一次同步，供控制台“重新连接”使用。
func (s *Syncer) TriggerSync() {
	s.Wake()
}

// Version 返回当前版本。
func (s *Syncer) Version() uint64 {
	// Version 返回当前同步到的版本号。
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.version
}

// Proxies 返回当前代理快照。
func (s *Syncer) Proxies() []store.Proxy {
	// Proxies 返回当前代理快照（值拷贝）。
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]store.Proxy, 0, len(s.proxies))
	for _, p := range s.proxies {
		out = append(out, p)
	}
	return out
}

func (s *Syncer) fullSync(ctx context.Context) error {
	v, items, err := s.client.Snapshot(ctx)
	if err != nil {
		return err
	}
	proxies := make(map[string]store.Proxy)
	for _, p := range items {
		proxies[p.ID] = p
	}
	s.mu.Lock()
	s.version = v
	s.proxies = proxies
	s.mu.Unlock()
	s.applyToPool(proxies)
	return nil
}

func (s *Syncer) syncOnce(ctx context.Context) error {
	s.mu.RLock()
	initialized := s.initialized
	s.mu.RUnlock()

	var err error
	if initialized {
		err = s.incrementalSync(ctx)
	} else {
		err = s.fullSync(ctx)
	}
	if err == nil {
		s.mu.Lock()
		s.initialized = true
		s.mu.Unlock()
	}
	s.recordSyncResult(err)
	return err
}

// recordSyncResult 只在连接状态或错误变化时打日志，避免每轮重试刷屏。
func (s *Syncer) recordSyncResult(err error) {
	s.mu.Lock()
	wasConnected := s.connected
	lastErr := s.lastErr
	if err == nil {
		s.connected = true
		s.lastErr = ""
	} else {
		s.connected = false
		s.lastErr = err.Error()
	}
	s.mu.Unlock()

	if err == nil {
		if !wasConnected {
			log.Printf("sync: connected to server API (version=%d)", s.Version())
		}
		return
	}
	if !wasConnected || s.lastErr != lastErr {
		log.Printf("sync: server API unavailable: %v (will retry)", err)
	}
}

func (s *Syncer) loop(ctx context.Context) {
	defer close(s.done)
	// 首次同步异步执行：neko-server 尚未启动时隧道与面板也能先起来。
	_ = s.syncOnce(ctx)
	t := time.NewTicker(s.cfg.PollInterval)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ctx.Done():
			return
		case <-t.C:
			_ = s.syncOnce(ctx)
		case <-s.wake:
			_ = s.syncOnce(ctx)
		case v := <-s.notifierChannel(ctx):
			_ = v
			_ = s.syncOnce(ctx)
		}
	}
}

func (s *Syncer) notifierChannel(ctx context.Context) <-chan uint64 {
	if s.notifier == nil {
		return make(chan uint64)
	}
	return s.notifier.Changes()
}

func (s *Syncer) incrementalSync(ctx context.Context) error {
	s.mu.RLock()
	since := s.version
	s.mu.RUnlock()
	v, items, _, err := s.client.Changes(ctx, since)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if v <= s.version && len(items) == 0 {
		s.mu.Unlock()
		return nil
	}
	for _, p := range items {
		s.proxies[p.ID] = p
	}
	s.version = v
	snapshot := make(map[string]store.Proxy, len(s.proxies))
	for k, p := range s.proxies {
		snapshot[k] = p
	}
	s.mu.Unlock()
	s.applyToPool(snapshot)
	return nil
}

func (s *Syncer) applyToPool(proxies map[string]store.Proxy) {
	for _, p := range proxies {
		_ = s.pool.Add(pool.Exit{
			ID: p.ID, Endpoint: p.Endpoint, Protocols: p.Protocols,
			City: p.City, Province: p.Province,
		})
	}
}

// Wake 手动触发一次增量同步。
func (s *Syncer) Wake() {
	// Wake 手动触发一次增量同步，用于测试或外部事件驱动。
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// ParseVersion 从字符串解析版本号，供通知处理使用。
func ParseVersion(s string) (uint64, error) {
	// ParseVersion 从字符串解析无符号版本号，供通知处理使用。
	v, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0, errors.New("invalid version")
	}
	return v, nil
}
