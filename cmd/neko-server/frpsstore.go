// 本文件实现 frps 节点注册表：每个 neko-server 自带 frps，启动后把自身连接
// 信息写入 Redis 并周期续期；单 API 入口从注册表选择可用 frps 分担压力。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	storepkg "nekotunnel/internal/store"

	goredis "github.com/redis/go-redis/v9"
)

// frpsNodeKeyPrefix 是 frps 节点记录键前缀，记录带 TTL，进程退出后自动过期。
const frpsNodeKeyPrefix = storepkg.KeyFRPS + "node:"

// FRPSNode 是一个在线 frps 节点的注册信息。
//
// InstanceID 唯一标识一个 frps（与 registry.Node.FRPInstanceID 对应）；
// ServerAddr/ServerPort/Token/PublicAddr 为客户端连接该 frps 所需信息；
// PortMin/PortMax 为该 frps 可分配的远程端口范围，注册节点时按此范围隔离分配。
// RegisteredAt 记录首次注册时间，用于观测节点存活时长。
type FRPSNode struct {
	InstanceID   string `json:"instance_id"`
	ServerAddr   string `json:"server_addr"`
	ServerPort   int    `json:"server_port"`
	Token        string `json:"token"`
	PublicAddr   string `json:"frp_public_addr"`
	TLS          bool   `json:"tls"`
	Protocol     string `json:"protocol"`
	PortMin      int    `json:"port_min"`
	PortMax      int    `json:"port_max"`
	RegisteredAt int64  `json:"registered_at"`
}

// info 返回与客户端 registerResult 字段对齐的下发信息。
// instance_id 额外下发，便于客户端日志定位实际连接的 frps；老客户端忽略即可。
func (n FRPSNode) info() map[string]any {
	return map[string]any{
		"server_addr":     n.ServerAddr,
		"server_port":     n.ServerPort,
		"token":           n.Token,
		"frp_public_addr": n.PublicAddr,
		"instance_id":     n.InstanceID,
		"tls":             n.TLS,
		"protocol":        n.Protocol,
	}
}

// frpsStore 是 frps 节点注册表的 Redis 实现，所有 server 实例共享同一份注册表。
type frpsStore struct {
	client *goredis.Client
}

func newFRPSStore(client *goredis.Client) *frpsStore {
	return &frpsStore{client: client}
}

func (s *frpsStore) key(instanceID string) string { return frpsNodeKeyPrefix + instanceID }

// Register 写入或续期一个 frps 节点记录，ttl 决定其在线判定窗口。
func (s *frpsStore) Register(ctx context.Context, node FRPSNode, ttl time.Duration) error {
	if node.InstanceID == "" {
		return errors.New("frps instance id required")
	}
	data, err := json.Marshal(node)
	if err != nil {
		return fmt.Errorf("marshal frps node: %w", err)
	}
	return s.client.Set(ctx, s.key(node.InstanceID), data, ttl).Err()
}

// Get 读取指定 frps 节点；不存在时返回 Redis nil 错误。
func (s *frpsStore) Get(ctx context.Context, instanceID string) (FRPSNode, error) {
	raw, err := s.client.Get(ctx, s.key(instanceID)).Result()
	if err != nil {
		return FRPSNode{}, err
	}
	var node FRPSNode
	if err := json.Unmarshal([]byte(raw), &node); err != nil {
		return FRPSNode{}, fmt.Errorf("unmarshal frps node: %w", err)
	}
	return node, nil
}

// List 扫描当前所有在线 frps 节点（TTL 过期的键不会返回）。
func (s *frpsStore) List(ctx context.Context) ([]FRPSNode, error) {
	var out []FRPSNode
	var cursor uint64
	for {
		keys, next, err := s.client.Scan(ctx, cursor, frpsNodeKeyPrefix+"*", 100).Result()
		if err != nil {
			return nil, fmt.Errorf("scan frps nodes: %w", err)
		}
		for _, k := range keys {
			raw, err := s.client.Get(ctx, k).Result()
			if err != nil {
				continue
			}
			var node FRPSNode
			if json.Unmarshal([]byte(raw), &node) == nil {
				out = append(out, node)
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	// 固定顺序，保证选择策略在无负载差异时可预测。
	sort.Slice(out, func(i, j int) bool { return out[i].InstanceID < out[j].InstanceID })
	return out, nil
}

// Delete 主动注销一个 frps 节点（优雅退出时调用；不调用也会因 TTL 过期）。
func (s *frpsStore) Delete(ctx context.Context, instanceID string) error {
	return s.client.Del(ctx, s.key(instanceID)).Err()
}
