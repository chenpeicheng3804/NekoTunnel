// Package sync 实现网关状态同步：API 增量拉取 + Redis Pub/Sub 轻量通知。
package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
type Syncer struct {
	// Syncer 将代理状态从 API 同步到出口池。
	//
	// 启动时全量同步，之后按 PollInterval 定时增量拉取；
	// 若配置 Notifier，收到版本号通知会立即触发一次增量。
	// API/Redis 不可用时保留本地池继续服务，不阻断数据面。
	client   Client
	notifier Notifier
	pool     *pool.Pool
	cfg      Config

	mu      sync.RWMutex
	version uint64
	proxies map[string]store.Proxy
	stop    chan struct{}
	done    chan struct{}
	wake    chan struct{}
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

// Start 启动同步循环，先冷启动全量同步，再增量。
func (s *Syncer) Start(ctx context.Context) error {
	// Start 先做全量同步，成功后启动后台循环。
	// 全量失败时返回错误，调用方应重试或降级。
	if err := s.fullSync(ctx); err != nil {
		return fmt.Errorf("initial sync: %w", err)
	}
	go s.loop(ctx)
	return nil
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

func (s *Syncer) loop(ctx context.Context) {
	defer close(s.done)
	t := time.NewTicker(s.cfg.PollInterval)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ctx.Done():
			return
		case <-t.C:
			_ = s.incrementalSync(ctx)
		case <-s.wake:
			_ = s.incrementalSync(ctx)
		case v := <-s.notifierChannel(ctx):
			_ = v
			_ = s.incrementalSync(ctx)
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
