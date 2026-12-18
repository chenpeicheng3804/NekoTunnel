// Package accessstore 把网关访问控制规则（白名单/黑名单/绕过名单）持久化到 Redis。
//
// 本包在系统中的位置：
//   - 真相源在 Redis（nekotunnel:tunnel:access:rules），无 TTL，重启不丢失；
//   - neko-tunnel 启动时从 Redis 加载规则覆盖构建注入的初值；
//   - 面板热更新经 accessProvider 写回 Redis，并通过 Pub/Sub 通知其它实例重载；
//   - 与 internal/access 的分工：access 负责纯内存规则判定与热替换，本包只负责持久化与广播。
//
// 为什么不放 internal/access：access 是纯逻辑包、被 client 与 tunnel 共用，
// 不应引入 Redis 依赖；把持久化拆到独立包可让 client 保持零 Redis 访问。
//
// 并发安全：Store 只持有 Redis 客户端与 key，无可变状态，可多 goroutine 共用。
package accessstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"nekotunnel/internal/access"
	storepkg "nekotunnel/internal/store"

	goredis "github.com/redis/go-redis/v9"
)

// RedisClient 是 accessstore 需要的最小 Redis 接口，便于测试桩实现。
type RedisClient interface {
	Get(ctx context.Context, key string) *goredis.StringCmd
	Set(ctx context.Context, key string, value any, ttl time.Duration) *goredis.StatusCmd
	Publish(ctx context.Context, channel string, message any) *goredis.IntCmd
	Subscribe(ctx context.Context, channels ...string) *goredis.PubSub
}

// Store 是访问控制规则的 Redis 持久化存储。
type Store struct {
	redis   RedisClient
	key     string
	channel string
}

// New 创建 Store。
//
// 参数 redis 为 Redis 客户端；key/channel 为空时用默认值。
// 返回的 Store 无本地缓存，每次 Load 直接读 Redis，保证多实例一致性。
func New(redis RedisClient, key, channel string) *Store {
	if strings.TrimSpace(key) == "" {
		key = storepkg.KeyAccessRules
	}
	if strings.TrimSpace(channel) == "" {
		channel = storepkg.ChannelAccess
	}
	return &Store{redis: redis, key: key, channel: channel}
}

// persisted 是 Redis 中保存的规则结构，字段名与面板 AccessRules 对齐（小写 JSON）。
type persisted struct {
	Whitelist []string `json:"whitelist"`
	Blacklist []string `json:"blacklist"`
	Bypass    []string `json:"bypass"`
}

// Load 读取持久化的规则。
//
// 返回 (规则, 是否存在, 错误)：key 不存在时返回 (零值, false, nil)，
// 调用方据此决定是否用构建初值写入；JSON 损坏返回包装错误，不静默降级。
func (s *Store) Load(ctx context.Context) (access.Rule, bool, error) {
	raw, err := s.redis.Get(ctx, s.key).Result()
	if err != nil {
		if errors.Is(err, goredis.Nil) {
			return access.Rule{}, false, nil
		}
		return access.Rule{}, false, fmt.Errorf("get access rules: %w", err)
	}
	var p persisted
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return access.Rule{}, false, fmt.Errorf("unmarshal access rules: %w", err)
	}
	return access.Rule{Whitelist: p.Whitelist, Blacklist: p.Blacklist, Bypass: p.Bypass}, true, nil
}

// Save 持久化规则并广播变更。
//
// 先 Set 写入（无 TTL，永久保留），再 Publish 版本号时间戳通知其它实例重载。
// 写成功但广播失败时返回 nil（广播是尽力而为，各实例还有定时重载兜底）。
func (s *Store) Save(ctx context.Context, rule access.Rule) error {
	p := persisted{
		Whitelist: nonNil(rule.Whitelist), Blacklist: nonNil(rule.Blacklist), Bypass: nonNil(rule.Bypass),
	}
	data, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal access rules: %w", err)
	}
	if err := s.redis.Set(ctx, s.key, data, 0).Err(); err != nil {
		return fmt.Errorf("save access rules: %w", err)
	}
	// 广播时间戳作为版本号；各实例收到后重新 Load，不依赖消息体内容。
	_ = s.redis.Publish(ctx, s.channel, time.Now().UnixNano()).Err()
	return nil
}

// Watch 订阅规则变更，收到通知或每隔 interval 主动重载一次，调用 onRule 应用新规则。
//
// 参数 onRule 由调用方提供（通常是 ctl.UpdateRule）；本方法阻塞直到 ctx 取消。
// 定时重载是 Pub/Sub 丢消息时的兜底，避免变更永久不一致。
func (s *Store) Watch(ctx context.Context, interval time.Duration, onRule func(access.Rule)) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	pubsub := s.redis.Subscribe(ctx, s.channel)
	ch := pubsub.Channel()
	reload := func() {
		rule, ok, err := s.Load(ctx)
		if err == nil && ok {
			onRule(rule)
		}
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	defer pubsub.Close()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ch:
			reload()
		case <-t.C:
			reload()
		}
	}
}

// nonNil 把 nil 切片转为空切片，保证 JSON 输出为 [] 而非 null，便于面板解析。
func nonNil(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
