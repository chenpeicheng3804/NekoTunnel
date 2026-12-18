// Package registry 实现节点注册、心跳、注销与 TTL 时间轮。
package registry

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Node 表示一个出口节点。
type Node struct {
	// Node 表示一个出口节点的完整状态。
	//
	// ID 由 Registry 在注册时生成（nd_ 前缀）；ExportIP 是出口公网 IP，用作幂等键。
	// Province/City 为 uint32 行政编码；RemotePort 是 frps 分配的远程端口。
	// LastBeat/ExpiresAt 构成 TTL 判定依据；Stats 来自客户端心跳上报。
	ID            string    `json:"node_id"`
	ExportIP      string    `json:"export_ip"`
	Province      uint32    `json:"province"`
	City          uint32    `json:"city"`
	Protocols     []string  `json:"protocols,omitempty"`
	RemotePort    int       `json:"remote_port"`
	FRPAddr       string    `json:"frp_addr"`
	FRPInstanceID string    `json:"frp_instance_id,omitempty"`
	FRPPortMin    int       `json:"frp_port_min,omitempty"`
	FRPPortMax    int       `json:"frp_port_max,omitempty"`
	LastBeat      time.Time `json:"last_beat"`
	ExpiresAt     time.Time `json:"expires_at"`
	Stats         NodeStats `json:"stats,omitempty"`
}

// NodeStats 是心跳上报的统计。
type NodeStats struct {
	ActiveConns uint64 `json:"active_conns"`
	BytesTx     uint64 `json:"bytes_tx"`
	BytesRx     uint64 `json:"bytes_rx"`
}

// PortRange 描述可分配端口范围。
type PortRange struct {
	Min int
	Max int
}

// Store 是 registry 依赖的存储接口，便于测试。
type Store interface {
	// Store 是 Registry 依赖的存储接口。
	//
	// 定义接口而非直接用 *redis.Client，便于测试用内存桩。
	// 生产实现由 store 包适配 Redis。SaveNode 需支持 TTL，
	// AllocatePort/ReleasePort 必须原子，否则多实例会分配重复端口。
	SaveNode(ctx context.Context, n Node, ttl time.Duration) error
	GetNode(ctx context.Context, id string) (Node, error)
	GetNodeByIP(ctx context.Context, ip string) (Node, error)
	DeleteNode(ctx context.Context, id string) error
	ListNodes(ctx context.Context) ([]Node, error)
	// AllocatePort 按节点所属 frps 实例分配端口：n.FRPInstanceID 决定端口池，
	// min/max 为候选范围；n 上的范围字段由调用方填好时可覆盖 min/max。
	AllocatePort(ctx context.Context, n Node, min, max int) (int, error)
	// ReleasePort 按节点所属 frps 实例归还端口。
	ReleasePort(ctx context.Context, n Node) error
	ResolveExportIP(ctx context.Context, ip string) (Node, error)
}

// Registry 管理节点生命周期。
type Registry struct {
	store    Store
	ttl      time.Duration
	pr       PortRange
	mu       sync.RWMutex
	nodes    map[string]Node
	wheel    *timeWheel
	stop     chan struct{}
	onExpire func(Node)
}

// New 创建 Registry。
func New(store Store, ttl time.Duration, pr PortRange) *Registry {
	// New 创建 Registry 实例并启动后台过期检测 goroutine。
	//
	// 参数：
	//   - store：节点与端口存储；
	//   - ttl：节点存活时间，<=0 时默认 60s；
	//   - pr：可分配端口范围。
	//
	// 调用方在退出时必须调用 Close 停止时间轮，否则 goroutine 泄漏。
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	r := &Registry{
		store: store, ttl: ttl, pr: pr,
		nodes: make(map[string]Node),
		wheel: newTimeWheel(1*time.Second, 3600),
		stop:  make(chan struct{}),
	}
	go r.expireLoop()
	return r
}

// OnExpire 注册过期回调。
func (r *Registry) OnExpire(fn func(Node)) {
	// OnExpire 注册节点过期回调函数。
	//
	// 回调在过期清理完成（删除节点、释放端口）后同步调用，
	// 参数是被清理的节点快照。回调中不要执行耗时操作，
	// 否则会阻塞过期检测循环；需要异步处理时自行起 goroutine。
	r.mu.Lock()
	r.onExpire = fn
	r.mu.Unlock()
}

// Register 注册节点。若同出口 IP 已注册则返回已存在节点（幂等）。
func (r *Registry) Register(ctx context.Context, n Node) (Node, bool, error) {
	// Register 注册出口节点，返回节点、是否重复、错误。
	//
	// 参数 n 至少要有 ExportIP，否则返回错误。
	// 幂等：同 ExportIP 已注册时返回已有节点（dup=true），不重复分配端口。
	// 新建时：分配端口 → 填 ID/LastBeat/ExpiresAt → 写 Store → 加入时间轮。
	// 写 Store 失败会释放已分配的端口，避免端口泄漏。
	if n.ExportIP == "" {
		return Node{}, false, errors.New("export ip required")
	}
	if existing, err := r.store.GetNodeByIP(ctx, n.ExportIP); err == nil && existing.ID != "" {
		return existing, true, nil
	}
	lo, hi := r.pr.Min, r.pr.Max
	if n.FRPPortMin > 0 && n.FRPPortMax >= n.FRPPortMin {
		lo, hi = n.FRPPortMin, n.FRPPortMax
	}
	port, err := r.store.AllocatePort(ctx, n, lo, hi)
	if err != nil {
		return Node{}, false, fmt.Errorf("allocate port: %w", err)
	}
	now := time.Now()
	n.RemotePort = port
	n.LastBeat = now
	n.ExpiresAt = now.Add(r.ttl)
	if n.ID == "" {
		n.ID = fmt.Sprintf("nd_%d", now.UnixNano())
	}
	if err := r.store.SaveNode(ctx, n, r.ttl); err != nil {
		_ = r.store.ReleasePort(ctx, n)
		return Node{}, false, fmt.Errorf("save node: %w", err)
	}
	r.mu.Lock()
	r.nodes[n.ID] = n
	r.mu.Unlock()
	r.wheel.Add(n.ID, r.ttl)
	return n, false, nil
}

// Heartbeat 处理心跳，续期 TTL。
func (r *Registry) Heartbeat(ctx context.Context, id string, stats NodeStats) error {
	// Heartbeat 处理节点心跳，续期 TTL 并更新统计。
	//
	// 参数 id 必须是已注册节点，否则返回错误（API 层映射为 2003）。
	// stats 来自客户端上报的活跃连接与流量计数，覆盖旧值而非累加。
	// 成功后 LastBeat/ExpiresAt 刷新，时间轮重新计时。
	// 注意：心跳是存活判定的唯一依据，不依赖端口探测。
	n, err := r.store.GetNode(ctx, id)
	if err != nil {
		return fmt.Errorf("get node: %w", err)
	}
	now := time.Now()
	n.LastBeat = now
	n.ExpiresAt = now.Add(r.ttl)
	n.Stats = stats
	if err := r.store.SaveNode(ctx, n, r.ttl); err != nil {
		return fmt.Errorf("renew node: %w", err)
	}
	r.mu.Lock()
	r.nodes[id] = n
	r.mu.Unlock()
	r.wheel.Add(id, r.ttl)
	return nil
}

// Deregister 注销节点并释放端口。
func (r *Registry) Deregister(ctx context.Context, id string) error {
	// Deregister 注销节点并释放其 frp 端口。
	//
	// 正常退出路径：先删 Store 记录，再释放端口，最后从内存与时间轮移除。
	// 节点不存在时返回 Store 的错误（API 层映射为 2003）。
	// 注销与超时清理走相同清理逻辑，保证端口不泄漏。
	n, err := r.store.GetNode(ctx, id)
	if err != nil {
		return err
	}
	if err := r.store.DeleteNode(ctx, id); err != nil {
		return err
	}
	_ = r.store.ReleasePort(ctx, n)
	r.mu.Lock()
	delete(r.nodes, id)
	r.mu.Unlock()
	r.wheel.Remove(id)
	return nil
}

// DeregisterByIP 按出口 IP 注销（兼容旧接口）。
func (r *Registry) DeregisterByIP(ctx context.Context, ip string) error {
	// DeregisterByIP 按出口 IP 注销，兼容旧版 DeleteClient 接口。
	//
	// 先通过 ResolveExportIP 反查节点 ID，再调用 Deregister。
	// 旧客户端只知道自己的出口 IP，不知道 node_id，因此保留此入口。
	n, err := r.store.ResolveExportIP(ctx, ip)
	if err != nil {
		return err
	}
	return r.Deregister(ctx, n.ID)
}

// List 返回当前节点列表。
func (r *Registry) List() []Node {
	// List 返回当前内存中的所有节点快照，按 ID 排序保证输出稳定。
	//
	// 只反映已注册且未过期的节点；过期节点由 expireLoop 异步清除。
	// 返回的 Node 是值拷贝，调用方修改不影响 Registry 内部状态。
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Node, 0, len(r.nodes))
	for _, n := range r.nodes {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Get 读取节点。
func (r *Registry) Get(id string) (Node, bool) {
	// Get 按 ID 查询节点，返回节点与是否存在。
	//
	// 只读内存 map，不上 Redis；适用于高频查询且允许短暂陈旧。
	r.mu.RLock()
	defer r.mu.RUnlock()
	n, ok := r.nodes[id]
	return n, ok
}

// IsAlive 判断节点是否在 TTL 内。
func (r *Registry) IsAlive(id string, now time.Time) bool {
	// IsAlive 判断节点在给定时刻是否仍在 TTL 内。
	//
	// 参数 now 便于测试注入固定时间。
	// 判定只看 ExpiresAt，不触发清理；清理由 expireLoop 负责。
	n, ok := r.Get(id)
	return ok && now.Before(n.ExpiresAt)
}

// Close 停止时间轮。
func (r *Registry) Close() {
	// Close 停止过期检测 goroutine，幂等。
	//
	// 服务关闭时必须调用，避免后台 ticker 持续运行。
	select {
	case <-r.stop:
		return
	default:
		close(r.stop)
	}
}

func (r *Registry) expireLoop() {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-t.C:
			for _, id := range r.wheel.Due(time.Now()) {
				r.expire(id)
			}
		}
	}
}

func (r *Registry) expire(id string) {
	r.mu.RLock()
	n, ok := r.nodes[id]
	cb := r.onExpire
	r.mu.RUnlock()
	if !ok || time.Now().Before(n.ExpiresAt) {
		return
	}
	ctx := context.Background()
	if stored, err := r.store.GetNode(ctx, id); err == nil && time.Now().Before(stored.ExpiresAt) {
		r.mu.Lock()
		r.nodes[id] = stored
		r.mu.Unlock()
		r.wheel.Add(id, time.Until(stored.ExpiresAt))
		return
	}
	_ = r.store.DeleteNode(ctx, id)
	_ = r.store.ReleasePort(ctx, n)
	r.mu.Lock()
	delete(r.nodes, id)
	r.mu.Unlock()
	if cb != nil {
		cb(n)
	}
}

// timeWheel 是按到期时间排序的简单时间轮（适用于中小规模节点）。
type timeWheel struct {
	mu    sync.Mutex
	items []wheelItem
}

type wheelItem struct {
	id      string
	expires time.Time
}

func newTimeWheel(interval time.Duration, slots int) *timeWheel {
	return &timeWheel{}
}

func (w *timeWheel) Add(id string, ttl time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i := range w.items {
		if w.items[i].id == id {
			w.items[i].expires = time.Now().Add(ttl)
			return
		}
	}
	w.items = append(w.items, wheelItem{id: id, expires: time.Now().Add(ttl)})
}

func (w *timeWheel) Remove(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.items[:0]
	for _, it := range w.items {
		if it.id != id {
			out = append(out, it)
		}
	}
	w.items = out
}

func (w *timeWheel) Due(now time.Time) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var due []string
	out := w.items[:0]
	for _, it := range w.items {
		if !now.Before(it.expires) {
			due = append(due, it.id)
			continue
		}
		out = append(out, it)
	}
	w.items = out
	return due
}
