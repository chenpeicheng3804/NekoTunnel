// Package exitstate 把 neko-tunnel 出口的"手动禁用"状态持久化到 Redis。
//
// 本包遵循 RULES C16/C17：Redis 集合 nekotunnel:tunnel:exits:disabled 是真相源，
// 面板禁用/启用出口时写入集合并 Pub/Sub 广播；其它实例订阅后重载，定时兜底丢消息。
// 与 internal/pool 的分工：pool 只维护内存中的 enabled 标志与选出口逻辑，
// 本包只负责状态的持久化与跨实例同步，不感知出口池数据结构。
package exitstate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"nekotunnel/internal/store"

	goredis "github.com/redis/go-redis/v9"
)

// RedisClient 是本包需要的最小 Redis 接口，便于测试桩实现。
type RedisClient interface {
	SAdd(ctx context.Context, key string, members ...any) *goredis.IntCmd
	SRem(ctx context.Context, key string, members ...any) *goredis.IntCmd
	SMembers(ctx context.Context, key string) *goredis.StringSliceCmd
	Publish(ctx context.Context, channel string, message any) *goredis.IntCmd
	Subscribe(ctx context.Context, channels ...string) *goredis.PubSub
}

// Store 是出口手动禁用状态的 Redis 持久化存储。
type Store struct {
	redis   RedisClient
	key     string
	channel string
}

// New 创建 Store；key/channel 为空时使用默认值。
func New(rc RedisClient, key, channel string) *Store {
	if key == "" {
		key = store.KeyDisabledExits
	}
	if channel == "" {
		channel = store.ChannelExitState
	}
	return &Store{redis: rc, key: key, channel: channel}
}

// Load 读取被手动禁用的出口 ID 列表；key 不存在时返回空列表。
func (s *Store) Load(ctx context.Context) ([]string, error) {
	ids, err := s.redis.SMembers(ctx, s.key).Result()
	if err != nil {
		if errors.Is(err, goredis.Nil) {
			return []string{}, nil
		}
		return nil, fmt.Errorf("load disabled exits: %w", err)
	}
	if ids == nil {
		ids = []string{}
	}
	return ids, nil
}

// Set 设置单个出口的禁用状态，并广播变更。广播失败不影响写入成功。
func (s *Store) Set(ctx context.Context, id string, disabled bool) error {
	var err error
	if disabled {
		err = s.redis.SAdd(ctx, s.key, id).Err()
	} else {
		err = s.redis.SRem(ctx, s.key, id).Err()
	}
	if err != nil {
		return fmt.Errorf("set exit %s disabled=%v: %w", id, disabled, err)
	}
	_ = s.redis.Publish(ctx, s.channel, time.Now().UnixNano()).Err()
	return nil
}

// Watch 订阅禁用状态变更，收到通知或每隔 interval 主动重载一次，调用 onChanged 应用。
func (s *Store) Watch(ctx context.Context, interval time.Duration, onChanged func([]string)) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	pubsub := s.redis.Subscribe(ctx, s.channel)
	ch := pubsub.Channel()
	reload := func() {
		if ids, err := s.Load(ctx); err == nil {
			onChanged(ids)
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
