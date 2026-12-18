// 本文件把 registry（节点生命周期）与 store（代理目录）组合成 api.Backend。
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"sync"
	"time"

	"nekotunnel/internal/registry"
	"nekotunnel/internal/runtimelog"
	"nekotunnel/internal/store"
)

// backend 实现 api.Backend 接口。
//
// 节点真相源在 Redis（经 redisNodeStore），registry 负责 TTL 时间轮与端口回收；
// store 负责代理目录的版本号与 Pub/Sub。两者通过本适配器协作：注册/心跳成功后
// 同步一条 Proxy 到 store，过期回调再删除，保证网关增量同步看到一致视图。
type backend struct {
	reg         *registry.Registry
	nodes       registry.Store
	instanceID  string
	store       *store.Store
	proxyTTL    time.Duration
	frpInfo     map[string]any
	pubAddr     string
	frps        *frpsStore
	defaultFRPS FRPSNode
	logger      *runtimelog.Logger
	mu          sync.Mutex
	cleanSeq    uint64
}

// newBackend 创建 Backend。
//
// 参数：
//   - reg：节点生命周期管理器；
//   - nodes：Redis 节点存储，多实例共享的真相源；
//   - st：代理目录（Redis 真相源）；
//   - proxyTTL：代理记录 TTL，与 HeartbeatTimeout 一致；
//   - frpInfo：本地 frps 连接信息，作为注册表不可用时的兜底；
//   - pubAddr：本地 frps 对外地址，用于拼接代理 Endpoint 兜底；
//   - frps：frps 节点注册表，注册时按负载选择可用 frps；
//   - defaultFRPS：本地 frps 节点信息，注册表为空时作为唯一候选。
func newBackend(reg *registry.Registry, nodes registry.Store, instanceID string, st *store.Store, proxyTTL time.Duration, frpInfo map[string]any, pubAddr string, frps *frpsStore, defaultFRPS FRPSNode) *backend {
	return &backend{
		reg: reg, nodes: nodes, instanceID: instanceID, store: st,
		proxyTTL: proxyTTL, frpInfo: frpInfo, pubAddr: pubAddr,
		frps: frps, defaultFRPS: defaultFRPS,
	}
}

// setLogger 注入注册日志器，由 main 在构造 backend 后调用。
// 用 setter 而非构造函数参数，避免测试桩因日志依赖而改动构造签名。
func (b *backend) setLogger(l *runtimelog.Logger) {
	b.logger = l
}

// logRegister 写一条节点生命周期日志；logger 为 nil 时空操作。
func (b *backend) logRegister(level, nodeID, event, detail string, success bool) {
	if b.logger == nil {
		return
	}
	b.logger.Register(runtimelog.RegisterEvent{
		Level: level, NodeID: nodeID, Event: event, Detail: detail, Success: success,
	})
}

// Register 注册节点并同步一条代理记录到 store。
//
// 单 API 入口下，注册请求可能由任意 server 处理：先从 Redis 的 frps 注册表
// 选出负载最低的在线 frps，把节点的实例/地址/端口范围指向它，再交给 registry
// 分配该实例端口池中的端口。端口池耗尽时自动尝试下一个候选，全部失败才返回错误。
// 幂等语义仍由 registry 保证（同出口 IP 复用已有节点及其 frps）。
func (b *backend) Register(ctx context.Context, n registry.Node) (registry.Node, bool, error) {
	candidates := b.frpsCandidates(ctx)
	var lastErr error
	for _, c := range candidates {
		trial := n
		trial.FRPInstanceID = c.InstanceID
		trial.FRPAddr = c.PublicAddr
		trial.FRPPortMin, trial.FRPPortMax = c.PortMin, c.PortMax
		got, dup, err := b.reg.Register(ctx, trial)
		if err != nil {
			lastErr = err
			continue
		}
		if err := b.syncProxy(ctx, got); err != nil {
			_ = b.reg.Deregister(ctx, got.ID)
			b.logRegister("ERROR", got.ID, "注册", fmt.Sprintf("同步代理失败: %v", err), false)
			return registry.Node{}, false, fmt.Errorf("sync proxy: %w", err)
		}
		detail := fmt.Sprintf("出口IP=%s frps=%s remote=%d", got.ExportIP, got.FRPInstanceID, got.RemotePort)
		if dup {
			b.logRegister("INFO", got.ID, "复用注册", detail, true)
		} else {
			b.logRegister("INFO", got.ID, "注册", detail, true)
		}
		return got, dup, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no frps available")
	}
	b.logRegister("ERROR", n.ID, "注册", fmt.Sprintf("出口IP=%s 失败: %v", n.ExportIP, lastErr), false)
	return registry.Node{}, false, lastErr
}

// frpsCandidates 返回按负载从低到高排序的可用 frps。
// 负载以当前挂在该实例下的节点数衡量；注册表为空或读取失败时回退到本地 frps，
// 保证单节点部署与 Redis 短暂异常时注册仍可完成。
func (b *backend) frpsCandidates(ctx context.Context) []FRPSNode {
	list, err := b.frps.List(ctx)
	if err != nil || len(list) == 0 {
		return []FRPSNode{b.defaultFRPS}
	}
	counts := make(map[string]int)
	if nodes, err := b.nodes.ListNodes(ctx); err == nil {
		for _, n := range nodes {
			counts[n.FRPInstanceID]++
		}
	}
	sort.SliceStable(list, func(i, j int) bool {
		ci, cj := counts[list[i].InstanceID], counts[list[j].InstanceID]
		if ci != cj {
			return ci < cj
		}
		return list[i].InstanceID < list[j].InstanceID
	})
	return list
}

// Heartbeat 续期节点并刷新代理记录 TTL（对应 RULES H4）。
func (b *backend) Heartbeat(ctx context.Context, id string, stats registry.NodeStats) error {
	if err := b.reg.Heartbeat(ctx, id, stats); err != nil {
		b.logRegister("WARNING", id, "心跳", "续期失败: "+err.Error(), false)
		return err
	}
	n, ok := b.reg.Get(id)
	if !ok {
		b.logRegister("WARNING", id, "心跳", "续期后节点不存在", false)
		return errors.New("node not found after heartbeat")
	}
	if err := b.syncProxy(ctx, n); err != nil {
		b.logRegister("ERROR", id, "心跳", "同步代理失败: "+err.Error(), false)
		return err
	}
	// 成功心跳不记日志：每 20s × 出口数会产生海量流水，淹没注册/注销等关键事件；
	// 只在心跳异常时记录，符合"注册日志聚焦生命周期事件"的定位。
	return nil
}

// Deregister 注销节点并删除代理记录；注销与超时清理走同一路径（RULES H5）。
func (b *backend) Deregister(ctx context.Context, id string) error {
	if err := b.reg.Deregister(ctx, id); err != nil {
		b.logRegister("WARNING", id, "注销", "失败: "+err.Error(), false)
		return err
	}
	if err := b.store.Delete(ctx, id); err != nil {
		b.logRegister("ERROR", id, "注销", "删除代理失败: "+err.Error(), false)
		return err
	}
	b.logRegister("INFO", id, "注销", "", true)
	return nil
}

// DeregisterByIP 按出口 IP 注销：从 Redis 反查节点 ID，再走同一注销逻辑。
func (b *backend) DeregisterByIP(ctx context.Context, ip string) error {
	n, err := b.nodes.GetNodeByIP(ctx, ip)
	if err != nil {
		return fmt.Errorf("node with ip %q: %w", ip, err)
	}
	return b.Deregister(ctx, n.ID)
}

// NodeByID 按 ID 查询节点，从 Redis 读取，确保任意 server 实例均可处理。
func (b *backend) NodeByID(ctx context.Context, id string) (registry.Node, error) {
	return b.nodes.GetNode(ctx, id)
}

// ListNodes 返回所有存活节点，真相源在 Redis，不依赖当前实例的本地时间轮。
func (b *backend) ListNodes(ctx context.Context) ([]registry.Node, error) {
	nodes, err := b.nodes.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	return nodes, nil
}

// ListProxies 按省/市编码与协议过滤代理列表。
//
// city/province 为 0 表示不限；protocol 为空表示不限；
// 过滤在内存中完成，数据量由注册上限 max_exits 约束。
func (b *backend) ListProxies(ctx context.Context, city, province uint32, protocol string) ([]store.Proxy, error) {
	all, err := b.store.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]store.Proxy, 0, len(all))
	for _, p := range all {
		if city != 0 && p.City != city {
			continue
		}
		if province != 0 && p.Province != province {
			continue
		}
		if protocol != "" && !hasProtocol(p.Protocols, protocol) {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

// ProxyByID 按 ID 查询代理。
func (b *backend) ProxyByID(ctx context.Context, id string) (store.Proxy, error) {
	return b.store.Get(ctx, id)
}

// Version 返回代理目录版本号。
func (b *backend) Version(ctx context.Context) (uint64, error) {
	return b.store.Version(ctx)
}

// Feedback 记录一次出口使用反馈，更新健康分。
//
// result 为 "success"/"fail"；成功 +5、失败 -5，分数钳制在 0-100。
// 不合法的结果值返回错误，由 API 层映射为参数错误。
func (b *backend) Feedback(ctx context.Context, id string, result, reason string) error {
	if result != "success" && result != "fail" {
		return fmt.Errorf("invalid feedback result %q", result)
	}
	p, err := b.store.Get(ctx, id)
	if err != nil {
		return err
	}
	delta := -5
	if result == "success" {
		delta = 5
	}
	p.HealthScore += delta
	if p.HealthScore < 0 {
		p.HealthScore = 0
	}
	if p.HealthScore > 100 {
		p.HealthScore = 100
	}
	return b.store.Upsert(ctx, p, b.proxyTTL)
}

// Cleanup 触发一次异步清理任务，返回任务 ID。
//
// 实际过期清理由 registry 时间轮持续进行；此接口仅返回任务句柄占位，
// 供管理 API 观测，不执行阻塞式全量扫描。
func (b *backend) Cleanup(ctx context.Context) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cleanSeq++
	return "cleanup-" + strconv.FormatUint(b.cleanSeq, 10), nil
}

// FRPInfo 返回本地 frps 连接信息（返回副本，防止调用方篡改），兼容旧接口。
func (b *backend) FRPInfo() map[string]any {
	out := make(map[string]any, len(b.frpInfo))
	for k, v := range b.frpInfo {
		out[k] = v
	}
	return out
}

// FRPInfoFor 返回某节点实际归属 frps 的连接信息。
// 注册响应必须下发节点真正连接的那套 frps（可能是别的 server 上的），
// 不能固定用当前 server 的本地信息。节点记录的 frps 若已过期，
// 用节点快照中的地址 + 本地默认信息兜底，保证地址正确可观测。
func (b *backend) FRPInfoFor(ctx context.Context, n registry.Node) (map[string]any, error) {
	inst := n.FRPInstanceID
	if inst == "" {
		inst = b.instanceID
	}
	if node, err := b.frps.Get(ctx, inst); err == nil {
		return node.info(), nil
	}
	info := b.defaultFRPS.info()
	if n.FRPAddr != "" {
		info["server_addr"] = n.FRPAddr
		info["frp_public_addr"] = n.FRPAddr
	}
	info["instance_id"] = inst
	return info, nil
}

// syncProxy 把节点状态投影为代理记录写入 store。
//
// Endpoint 用节点实际归属 frps 的对外地址 + 远程端口；ExportIP 作为出口 IP 反查键。
// 地址可能已含端口，先 SplitHostPort 去掉端口再与远程端口重拼。
func (b *backend) syncProxy(ctx context.Context, n registry.Node) error {
	host := n.FRPAddr
	if host == "" {
		host = b.pubAddr
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	p := store.Proxy{
		ID:          n.ID,
		NodeID:      n.ID,
		ExportIP:    n.ExportIP,
		Endpoint:    net.JoinHostPort(host, strconv.Itoa(n.RemotePort)),
		Province:    n.Province,
		City:        n.City,
		Protocols:   n.Protocols,
		HealthScore: 100,
		ExpiresAt:   n.ExpiresAt.Unix(),
	}
	return b.store.Upsert(ctx, p, b.proxyTTL)
}

// hasProtocol 判断协议列表是否包含指定协议。
func hasProtocol(list []string, want string) bool {
	for _, p := range list {
		if p == want {
			return true
		}
	}
	return false
}
