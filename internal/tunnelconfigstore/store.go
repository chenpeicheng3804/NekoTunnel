// Package tunnelconfigstore 把网关代理运行配置持久化到 Redis。
//
// 与 internal/accessstore 的模式一致：
//   - 真相源在 Redis（nekotunnel:tunnel:proxy:config），无 TTL，重启不丢失；
//   - neko-tunnel 启动时从 Redis 加载配置覆盖构建注入初值；
//   - 面板热更新经 proxyConfigProvider 写回 Redis，并 Pub/Sub 广播其它实例重载；
//   - internal/tunnelconfig 只负责纯内存快照与原子替换，不依赖 Redis。
//
// 并发安全：Store 只持有 Redis 客户端与 key，无可变状态，可多 goroutine 共用。
package tunnelconfigstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"nekotunnel/internal/store"
	"nekotunnel/internal/tunnelconfig"

	goredis "github.com/redis/go-redis/v9"
)

// RedisClient 是本包需要的最小 Redis 接口，便于测试桩实现。
type RedisClient interface {
	Get(ctx context.Context, key string) *goredis.StringCmd
	Set(ctx context.Context, key string, value any, ttl time.Duration) *goredis.StatusCmd
	Publish(ctx context.Context, channel string, message any) *goredis.IntCmd
	Subscribe(ctx context.Context, channels ...string) *goredis.PubSub
}

// Store 是代理运行配置的 Redis 持久化存储。
type Store struct {
	redis   RedisClient
	key     string
	channel string
}

// New 创建 Store；key/channel 为空时使用默认值。
func New(rc RedisClient, key, channel string) *Store {
	if strings.TrimSpace(key) == "" {
		key = store.KeyProxyConfig
	}
	if strings.TrimSpace(channel) == "" {
		channel = store.ChannelProxyConfig
	}
	return &Store{redis: rc, key: key, channel: channel}
}

// Load 读取持久化配置。key 不存在返回 (零值, false, nil)；JSON 损坏返回错误。
func (s *Store) Load(ctx context.Context) (tunnelconfig.Config, bool, error) {
	raw, err := s.redis.Get(ctx, s.key).Result()
	if err != nil {
		if errors.Is(err, goredis.Nil) {
			return tunnelconfig.Config{}, false, nil
		}
		return tunnelconfig.Config{}, false, fmt.Errorf("get proxy config: %w", err)
	}
	var cfg tunnelconfig.Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return tunnelconfig.Config{}, false, fmt.Errorf("unmarshal proxy config: %w", err)
	}
	return cfg, true, nil
}

// Save 持久化配置并广播变更。无 TTL；广播失败不影响写入成功。
func (s *Store) Save(ctx context.Context, cfg tunnelconfig.Config) error {
	data, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal proxy config: %w", err)
	}
	if err := s.redis.Set(ctx, s.key, data, 0).Err(); err != nil {
		return fmt.Errorf("save proxy config: %w", err)
	}
	_ = s.redis.Publish(ctx, s.channel, time.Now().UnixNano()).Err()
	return nil
}

// Watch 订阅配置变更，收到通知或每隔 interval 主动重载一次，调用 onConfig 应用新配置。
// 定时重载是 Pub/Sub 丢消息时的兜底，避免多实例变更永久不一致。
func (s *Store) Watch(ctx context.Context, interval time.Duration, onConfig func(tunnelconfig.Config)) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	pubsub := s.redis.Subscribe(ctx, s.channel)
	ch := pubsub.Channel()
	reload := func() {
		cfg, ok, err := s.Load(ctx)
		if err == nil && ok {
			onConfig(cfg)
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
