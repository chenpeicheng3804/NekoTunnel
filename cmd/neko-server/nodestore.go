// 本文件实现 registry.Store 的 Redis 适配器，作为多实例部署下的节点真相源。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"nekotunnel/internal/registry"
	storepkg "nekotunnel/internal/store"

	goredis "github.com/redis/go-redis/v9"
)

// Redis 键前缀：节点主记录、出口 IP 反查、已分配端口集合。
//
// 节点主记录带 TTL，与 registry 的存活判定一致；IP 反查用于幂等注册与
// DeregisterByIP；端口集合用 Lua 脚本原子分配。每个 server/frps 实例按
// instanceID 隔离端口池与 IP 反查，不同 frps 可复用相同端口范围（RULES P6）。
//
// 端口集合本身没有 TTL，进程重启或过期事件丢失时可能残留脏成员。
// pending 键在分配端口时短暂存在，用于避免“刚 SADD 但节点记录尚未写入”
// 被 ReconcilePorts 误删。
const (
	nodeKeyPrefix  = storepkg.KeyExport + "node:" // 复用 export 命名空间便于统一扫描
	nodeIPPrefix   = storepkg.KeyExport + "nodeip:"
	portPendingTTL = 5 * time.Second
)

// allocatePortScript 原子地在 [min,max] 内分配一个未占用端口。
//
// 先取已用集合判断是否占用，再在脚本内 SADD 并写入短期 pending 键；
// 整个扫描+标记在 Redis 单线程内完成，多实例并发不会分配到同一端口。
var allocatePortScript = goredis.NewScript(`
local used = redis.call('SMEMBERS', KEYS[1])
local taken = {}
for _, v in ipairs(used) do taken[tonumber(v)] = true end
local lo = tonumber(ARGV[1])
local hi = tonumber(ARGV[2])
local ttl = tonumber(ARGV[3])
for p = lo, hi do
  if not taken[p] then
    redis.call('SADD', KEYS[1], p)
    redis.call('SET', KEYS[2] .. p, '1', 'EX', ttl)
    return p
  end
end
return -1
`)

// deleteEmptySetScript 仅在集合已空时删除端口池键，避免并发分配时误删刚写入的端口。
var deleteEmptySetScript = goredis.NewScript(`
if redis.call('SCARD', KEYS[1]) == 0 then
  return redis.call('DEL', KEYS[1])
end
return 0
`)

// redisNodeStore 用 Redis 实现 registry.Store。
//
// 每个 neko-server 对应一个独立 frps，端口池与 IP 反查按 instanceID 隔离，
// 因此不同 frps 可以重复使用同一 remote_port_range。
type redisNodeStore struct {
	client     *goredis.Client
	instanceID string
}

// newRedisNodeStore 创建 Redis 节点存储。
func newRedisNodeStore(client *goredis.Client, instanceID string) *redisNodeStore {
	if strings.TrimSpace(instanceID) == "" {
		instanceID = "default"
	}
	return &redisNodeStore{client: client, instanceID: instanceID}
}

// instanceFor 返回节点归属的 frps 实例；节点未显式指定时回退到存储实例的默认实例。
// 端口池按 frps 实例隔离，因此分配/归还都必须经过这里路由到正确的集合。
func (s *redisNodeStore) instanceFor(n registry.Node) string {
	if n.FRPInstanceID != "" {
		return n.FRPInstanceID
	}
	return s.instanceID
}

func (s *redisNodeStore) portSetKey(instanceID string) string {
	return storepkg.KeyPortPool + ":" + instanceID + ":nodes"
}

func (s *redisNodeStore) pendingPrefix(instanceID string) string {
	return storepkg.KeyPortPool + ":" + instanceID + ":pending:"
}

func (s *redisNodeStore) pendingKey(instanceID string, port int) string {
	return s.pendingPrefix(instanceID) + strconv.Itoa(port)
}

// ipKey 是全局出口 IP 反查键。单 API 入口部署下，任一 server 处理注册/注销
// 都要看到同一份幂等视图，因此反查不带实例隔离；只有端口池按实例隔离。
func (s *redisNodeStore) ipKey(ip string) string {
	return nodeIPPrefix + ip
}

// SaveNode 写入节点主记录与 IP 反查，均带 ttl 过期。
func (s *redisNodeStore) SaveNode(ctx context.Context, n registry.Node, ttl time.Duration) error {
	data, err := json.Marshal(n)
	if err != nil {
		return fmt.Errorf("marshal node: %w", err)
	}
	pipe := s.client.Pipeline()
	pipe.Set(ctx, nodeKeyPrefix+n.ID, data, ttl)
	if n.ExportIP != "" {
		pipe.Set(ctx, s.ipKey(n.ExportIP), n.ID, ttl)
	}
	if n.RemotePort > 0 {
		pipe.Del(ctx, s.pendingKey(s.instanceFor(n), n.RemotePort))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("save node: %w", err)
	}
	return nil
}

// GetNode 按 ID 读取节点；不存在返回错误。
func (s *redisNodeStore) GetNode(ctx context.Context, id string) (registry.Node, error) {
	raw, err := s.client.Get(ctx, nodeKeyPrefix+id).Result()
	if err != nil {
		return registry.Node{}, err
	}
	var n registry.Node
	if err := json.Unmarshal([]byte(raw), &n); err != nil {
		return registry.Node{}, fmt.Errorf("unmarshal node: %w", err)
	}
	return n, nil
}

// GetNodeByIP 按出口 IP 反查节点；无反查记录返回错误。
func (s *redisNodeStore) GetNodeByIP(ctx context.Context, ip string) (registry.Node, error) {
	id, err := s.client.Get(ctx, s.ipKey(ip)).Result()
	if err != nil {
		return registry.Node{}, err
	}
	return s.GetNode(ctx, id)
}

// ResolveExportIP 与 GetNodeByIP 等价，保留以完整实现 registry.Store 接口。
func (s *redisNodeStore) ResolveExportIP(ctx context.Context, ip string) (registry.Node, error) {
	return s.GetNodeByIP(ctx, ip)
}

// DeleteNode 删除节点主记录，并尽力清理 IP 反查（反查记录可能已过期）。
func (s *redisNodeStore) DeleteNode(ctx context.Context, id string) error {
	n, err := s.GetNode(ctx, id)
	if err == nil && n.ExportIP != "" {
		_ = s.client.Del(ctx, s.ipKey(n.ExportIP)).Err()
	}
	return s.client.Del(ctx, nodeKeyPrefix+id).Err()
}

// ListNodes 扫描所有节点主记录并返回。
func (s *redisNodeStore) ListNodes(ctx context.Context) ([]registry.Node, error) {
	var out []registry.Node
	var cursor uint64
	for {
		keys, next, err := s.client.Scan(ctx, cursor, nodeKeyPrefix+"*", 100).Result()
		if err != nil {
			return nil, fmt.Errorf("scan nodes: %w", err)
		}
		for _, k := range keys {
			raw, err := s.client.Get(ctx, k).Result()
			if err != nil {
				continue
			}
			var n registry.Node
			if json.Unmarshal([]byte(raw), &n) == nil {
				out = append(out, n)
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	return out, nil
}

// AllocatePort 用 Lua 在 [min,max] 内原子分配端口；范围耗尽返回错误。
// 端口池由 n.FRPInstanceID 决定，实现多 frps 实例端口隔离。
func (s *redisNodeStore) AllocatePort(ctx context.Context, n registry.Node, min, max int) (int, error) {
	if min <= 0 || max > 65535 || min > max {
		return 0, errors.New("invalid port range")
	}
	inst := s.instanceFor(n)
	v, err := allocatePortScript.Run(ctx, s.client,
		[]string{s.portSetKey(inst), s.pendingPrefix(inst)}, min, max, int(portPendingTTL.Seconds())).Int()
	if err != nil {
		return 0, fmt.Errorf("allocate port: %w", err)
	}
	if v < 0 {
		return 0, errors.New("port pool exhausted")
	}
	return v, nil
}

// ReleasePort 按节点所属 frps 实例归还端口，并清理可能残留的 pending 标记。
func (s *redisNodeStore) ReleasePort(ctx context.Context, n registry.Node) error {
	inst := s.instanceFor(n)
	pipe := s.client.Pipeline()
	pipe.SRem(ctx, s.portSetKey(inst), strconv.Itoa(n.RemotePort))
	pipe.Del(ctx, s.pendingKey(inst, n.RemotePort))
	_, err := pipe.Exec(ctx)
	return err
}

// portPoolSetPattern 匹配所有实例的端口池集合键，供全局对账扫描。
const portPoolSetPattern = storepkg.KeyPortPool + ":*:nodes"

// instanceFromPortSetKey 从端口池集合键解析实例 ID；格式不符时返回空串。
func instanceFromPortSetKey(key string) string {
	prefix := storepkg.KeyPortPool + ":"
	suffix := ":nodes"
	if !strings.HasPrefix(key, prefix) || !strings.HasSuffix(key, suffix) {
		return ""
	}
	return strings.TrimSuffix(strings.TrimPrefix(key, prefix), suffix)
}

// ReconcilePorts 清理所有实例中不再有存活节点使用的端口成员。
//
// 关键点：必须是全局对账，不能只清自己的 instanceID。单 API 入口 + 多 server
// 架构下，注册请求可由任意 server 处理并分配到别的 frps 实例，端口写入的是目标
// 实例的集合；若每个 server 只清自己那份，则已下线/无 server 承载的实例集合会
// 永久残留脏端口，占满端口池。所有 server 共享同一份 Redis 节点真相源，因此任意
// 一个在线实例都能安全对账全部集合（SRem 幂等，pending 防误删刚分配的端口）。
//
// 节点主记录带 TTL 会自动过期；按 FRPInstanceID 分组存活节点的端口作为保留集，
// 删除各实例集合中无对应存活节点且无 pending 标记的端口；集合清空后再删除键本身，
// 避免 `nekotunnel:portpool:<instance>:nodes` 永久残留空键。
func (s *redisNodeStore) ReconcilePorts(ctx context.Context) (int, int, error) {
	nodes, err := s.ListNodes(ctx)
	if err != nil {
		return 0, 0, err
	}
	// 按实例分组存活端口：live[instanceID][port] = true。
	// FRPInstanceID 为空的历史节点无法定位所属集合，其端口放入 globalKeep，
	// 在所有集合中一律保留——宁可暂时多占端口，也不误删仍在使用的分配。
	live := make(map[string]map[string]bool, len(nodes))
	globalKeep := make(map[string]bool)
	for _, n := range nodes {
		if n.RemotePort <= 0 {
			continue
		}
		port := strconv.Itoa(n.RemotePort)
		if n.FRPInstanceID == "" {
			globalKeep[port] = true
			continue
		}
		if live[n.FRPInstanceID] == nil {
			live[n.FRPInstanceID] = make(map[string]bool)
		}
		live[n.FRPInstanceID][port] = true
	}

	// 扫描所有实例的端口池集合键，而不是只看自己的实例。
	var keys []string
	var cursor uint64
	for {
		batch, next, err := s.client.Scan(ctx, cursor, portPoolSetPattern, 100).Result()
		if err != nil {
			return 0, 0, fmt.Errorf("scan port pools: %w", err)
		}
		keys = append(keys, batch...)
		cursor = next
		if cursor == 0 {
			break
		}
	}

	removed := 0
	deletedKeys := 0
	for _, key := range keys {
		inst := instanceFromPortSetKey(key)
		if inst == "" {
			continue
		}
		used, err := s.client.SMembers(ctx, key).Result()
		if err != nil {
			return removed, deletedKeys, fmt.Errorf("read port pool %s: %w", key, err)
		}
		for _, port := range used {
			if live[inst][port] || globalKeep[port] {
				continue
			}
			pending, err := s.client.Exists(ctx, s.pendingPrefix(inst)+port).Result()
			if err != nil {
				return removed, deletedKeys, fmt.Errorf("check pending port %s: %w", port, err)
			}
			if pending > 0 {
				continue
			}
			n, err := s.client.SRem(ctx, key, port).Result()
			if err != nil {
				return removed, deletedKeys, fmt.Errorf("release stale port %s: %w", port, err)
			}
			removed += int(n)
		}
		// 集合已空的实例键一并删除：空集合没有保留价值，下次分配会自动重建。
		n, err := deleteEmptySetScript.Run(ctx, s.client, []string{key}).Int()
		if err != nil {
			return removed, deletedKeys, fmt.Errorf("delete empty port pool %s: %w", key, err)
		}
		deletedKeys += int(n)
	}
	return removed, deletedKeys, nil
}
