// Package store 实现代理目录存储：Redis 为唯一真相源，内存缓存 + Pub/Sub 失效。
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// Proxy 是一条代理记录。
type Proxy struct {
	ID          string   `json:"id"`
	NodeID      string   `json:"node_id,omitempty"`
	ExportIP    string   `json:"export_ip,omitempty"`
	Endpoint    string   `json:"endpoint"`
	Province    uint32   `json:"province,omitempty"`
	City        uint32   `json:"city,omitempty"`
	Protocols   []string `json:"protocols,omitempty"`
	HealthScore int      `json:"health_score,omitempty"`
	ExpiresAt   int64    `json:"expires_at,omitempty"`
}

// Key 前缀。
const (
	KeyProxy           = "nekotunnel:proxy:"
	KeyExport          = "nekotunnel:export:"
	KeyCity            = "nekotunnel:city:"
	KeyProvince        = "nekotunnel:province:"
	KeyPortPool        = "nekotunnel:portpool"
	KeyFRPS            = "nekotunnel:frps:"
	KeyAccessRules     = "nekotunnel:tunnel:access:rules" // 网关访问控制规则（白名单/黑名单/绕过），Redis 为真相源，无 TTL
	ChannelAccess      = "nekotunnel:tunnel:access:changes"
	KeyProxyConfig     = "nekotunnel:tunnel:proxy:config" // 网关代理运行配置，Redis 为真相源，无 TTL
	ChannelProxyConfig = "nekotunnel:tunnel:proxy:changes"
	KeyDisabledExits   = "nekotunnel:tunnel:exits:disabled" // 面板手动禁用的出口 ID 集合，Redis 为真相源
	ChannelExitState   = "nekotunnel:tunnel:exits:changes"
	KeyVersion         = "nekotunnel:version"
)

// RedisClient 是 store 需要的最小 Redis 接口。
type RedisClient interface {
	Get(ctx context.Context, key string) *goredis.StringCmd
	Set(ctx context.Context, key string, value any, ttl time.Duration) *goredis.StatusCmd
	Del(ctx context.Context, keys ...string) *goredis.IntCmd
	SAdd(ctx context.Context, key string, members ...any) *goredis.IntCmd
	SRem(ctx context.Context, key string, members ...any) *goredis.IntCmd
	SMembers(ctx context.Context, key string) *goredis.StringSliceCmd
	Incr(ctx context.Context, key string) *goredis.IntCmd
	Publish(ctx context.Context, channel string, message any) *goredis.IntCmd
	Subscribe(ctx context.Context, channels ...string) *goredis.PubSub
	Scan(ctx context.Context, cursor uint64, match string, count int64) *goredis.ScanCmd
	Pipeline() goredis.Pipeliner
	Close() error
}

// Config 是 store 配置。
type Config struct {
	RedisAddr     string
	RedisPassword string
	RedisDB       int
	CacheTTL      time.Duration
	VersionKey    string
	PubSubChannel string
}

// Store 管理代理目录。
type Store struct {
	redis  RedisClient
	cfg    Config
	mu     sync.RWMutex
	cache  map[string]cacheEntry
	change chan uint64
}

type cacheEntry struct {
	value   []Proxy
	expires time.Time
}

// New 创建 Store。
func New(rc RedisClient, cfg Config) *Store {
	// New 创建 Store 实例。
	//
	// 参数 rc 是 Redis 客户端（生产用 NewRedisClient 返回的 *goredis.Client）；
	// cfg.CacheTTL<=0 时设为 5s；VersionKey/PubSubChannel 为空时用默认值。
	// 返回的 Store 持有内存缓存，写操作会使缓存失效并经 Pub/Sub 通知版本号。
	// 并发安全：cache 用 RWMutex 保护，可被多个 goroutine 同时使用。
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = 5 * time.Second
	}
	if cfg.VersionKey == "" {
		cfg.VersionKey = KeyVersion
	}
	if cfg.PubSubChannel == "" {
		cfg.PubSubChannel = "nekotunnel:changes"
	}
	return &Store{
		redis: rc, cfg: cfg,
		cache:  make(map[string]cacheEntry),
		change: make(chan uint64, 16),
	}
}

// NewRedisClient 创建 go-redis 客户端并 Ping。
func NewRedisClient(cfg Config) (*goredis.Client, error) {
	client := goredis.NewClient(&goredis.Options{
		Addr: cfg.RedisAddr, Password: cfg.RedisPassword, DB: cfg.RedisDB,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("redis ping: %w", err)
	}
	return client, nil
}

// Upsert 写入/更新代理，并维护索引与版本号。
func (s *Store) Upsert(ctx context.Context, p Proxy, ttl time.Duration) error {
	// Upsert 写入或更新一条代理记录，并维护城市/省份索引与全局版本号。
	//
	// 参数：
	//   - p：代理记录，ID 必填，否则返回错误；
	//   - ttl：Redis key 过期时间，由服务端 HeartbeatTimeout 决定。
	//
	// 流程：序列化 JSON → Pipeline 写 proxy/export key、加索引、INCR 版本 → Exec。
	// 写成功后清空本地缓存并 Publish 版本号到 Pub/Sub 频道。
	// 注意：ExportIP 为空时不写反查 key；Province/City 为 0 时不建索引。
	if strings.TrimSpace(p.ID) == "" {
		return errors.New("proxy id required")
	}
	data, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal proxy: %w", err)
	}
	pipe := s.redis.Pipeline()
	pipe.Set(ctx, KeyProxy+p.ID, data, ttl)
	if p.ExportIP != "" {
		pipe.Set(ctx, KeyExport+p.ExportIP, p.ID, ttl)
	}
	if p.City != 0 {
		pipe.SAdd(ctx, KeyCity+fmt.Sprint(p.City), p.ID)
	}
	if p.Province != 0 {
		pipe.SAdd(ctx, KeyProvince+fmt.Sprint(p.Province), p.ID)
	}
	ver := pipe.Incr(ctx, s.cfg.VersionKey)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("upsert: %w", err)
	}
	s.invalidate()
	s.notify(ctx, ver.Val())
	return nil
}

// Delete 删除代理与索引，递增版本号。
func (s *Store) Delete(ctx context.Context, id string) error {
	// Delete 删除代理及其索引，并递增版本号。
	//
	// 删除前先 Get 原记录以得知 ExportIP/City/Province，从而清理对应的反查 key
	// 与集合成员；若原记录不存在则只删 proxy key。
	// 与 Upsert 一样会清空缓存并发布变更通知。
	// 参数 id 为空返回错误；Redis 命令失败返回包装后的错误。
	if strings.TrimSpace(id) == "" {
		return errors.New("proxy id required")
	}
	raw, err := s.redis.Get(ctx, KeyProxy+id).Result()
	var p Proxy
	if err == nil {
		_ = json.Unmarshal([]byte(raw), &p)
	}
	pipe := s.redis.Pipeline()
	pipe.Del(ctx, KeyProxy+id)
	if p.ExportIP != "" {
		pipe.Del(ctx, KeyExport+p.ExportIP)
	}
	if p.City != 0 {
		pipe.SRem(ctx, KeyCity+fmt.Sprint(p.City), id)
	}
	if p.Province != 0 {
		pipe.SRem(ctx, KeyProvince+fmt.Sprint(p.Province), id)
	}
	ver := pipe.Incr(ctx, s.cfg.VersionKey)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("delete: %w", err)
	}
	s.invalidate()
	s.notify(ctx, ver.Val())
	return nil
}

// Get 读取单条代理。
func (s *Store) Get(ctx context.Context, id string) (Proxy, error) {
	// Get 读取单条代理记录。
	//
	// 直接读 Redis（不走缓存），因为单条查询本身很快且需要最新数据。
	// key 不存在时返回 goredis.Nil 错误，调用方用 errors.Is(err, goredis.Nil) 判断。
	// JSON 反序列化失败返回包装错误。
	raw, err := s.redis.Get(ctx, KeyProxy+id).Result()
	if err != nil {
		return Proxy{}, err
	}
	var p Proxy
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return Proxy{}, fmt.Errorf("unmarshal proxy: %w", err)
	}
	return p, nil
}

// ListByCity 按城市取代理。
func (s *Store) ListByCity(ctx context.Context, city uint32) ([]Proxy, error) {
	// ListByCity 按市编码取代理列表。
	//
	// 参数 city 是完整市编码（如 440100）；省级降级由 API 层负责。
	// 先查本地缓存（命中直接返回），未命中则 SMembers 取 ID 集合再逐条 Get。
	// 缓存有效期由 Config.CacheTTL 决定，写操作会主动失效缓存。
	return s.listByKey(ctx, KeyCity+fmt.Sprint(city))
}

// ListProvince 按省取代理。
func (s *Store) ListProvince(ctx context.Context, province uint32) ([]Proxy, error) {
	// ListProvince 按省编码取代理列表，逻辑与 ListByCity 相同。
	// province 为完整省编码（如 440000）。
	return s.listByKey(ctx, KeyProvince+fmt.Sprint(province))
}

func (s *Store) listByKey(ctx context.Context, key string) ([]Proxy, error) {
	if cached, ok := s.cacheGet(key); ok {
		return cached, nil
	}
	ids, err := s.redis.SMembers(ctx, key).Result()
	if err != nil {
		return nil, fmt.Errorf("smembers: %w", err)
	}
	list := make([]Proxy, 0, len(ids))
	for _, id := range ids {
		if p, err := s.Get(ctx, id); err == nil {
			list = append(list, p)
		}
	}
	s.cacheSet(key, list)
	return list, nil
}

// ListAll 返回全部代理（通过 SCAN 前缀匹配）。
func (s *Store) ListAll(ctx context.Context) ([]Proxy, error) {
	// ListAll 返回全部代理，使用 SCAN 前缀匹配而非 KEYS。
	//
	// KEYS 会阻塞 Redis，在代理数上千时不可接受；SCAN 分批游标遍历，
	// 每批 100 个 key，逐个 Get 详情。若 Redis 出错返回包装错误。
	var out []Proxy
	var cursor uint64
	for {
		keys, next, err := s.redis.Scan(ctx, cursor, KeyProxy+"*", 100).Result()
		if err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		for _, k := range keys {
			p, err := s.Get(ctx, strings.TrimPrefix(k, KeyProxy))
			if err == nil {
				out = append(out, p)
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	return out, nil
}

// Version 返回当前版本号。
func (s *Store) Version(ctx context.Context) (uint64, error) {
	// Version 返回当前全局版本号。
	//
	// 版本号由每次 Upsert/Delete 的 INCR 累加，网关用 since=version 做增量同步。
	// key 不存在（首次启动）返回 0, nil；负值视为异常也返回 0。
	v, err := s.redis.Get(ctx, s.cfg.VersionKey).Int64()
	if err != nil {
		if errors.Is(err, goredis.Nil) {
			return 0, nil
		}
		return 0, err
	}
	if v < 0 {
		return 0, nil
	}
	return uint64(v), nil
}

// Changes 返回版本号变更通知通道。
func (s *Store) Changes() <-chan uint64 { return s.change }

// Changes 返回版本号变更通知通道。
//
// 通道缓冲 16 个版本号；Subscribe 收到的版本号写入此通道。
// 调用方用 select 监听，配合轮询间隔做增量拉取。通道满时丢弃旧通知，
// 因为网关还有定时轮询兜底，丢失通知不会导致状态永久不一致。

// Subscribe 订阅版本变更。
func (s *Store) Subscribe(ctx context.Context) {
	// Subscribe 订阅 Redis Pub/Sub 频道并把版本号写入 Changes 通道。
	//
	// 订阅频道为 Config.PubSubChannel（默认 nekotunnel:changes），
	// 消息体只包含版本号数字，不含代理详情。
	// 当 ctx 取消时关闭 pubsub 连接并退出 goroutine。
	// 注意：调用方应保证 ctx 生命周期覆盖同步器运行期。
	pubsub := s.redis.Subscribe(ctx, s.cfg.PubSubChannel)
	ch := pubsub.Channel()
	go func() {
		defer pubsub.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				var v uint64
				if _, err := fmt.Sscan(msg.Payload, &v); err == nil {
					select {
					case s.change <- v:
					default:
					}
				}
			}
		}
	}()
}

func (s *Store) cacheGet(key string) ([]Proxy, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.cache[key]
	if !ok || time.Now().After(e.expires) {
		return nil, false
	}
	return e.value, true
}

func (s *Store) cacheSet(key string, v []Proxy) {
	s.mu.Lock()
	s.cache[key] = cacheEntry{value: v, expires: time.Now().Add(s.cfg.CacheTTL)}
	s.mu.Unlock()
}

func (s *Store) invalidate() {
	s.mu.Lock()
	s.cache = make(map[string]cacheEntry)
	s.mu.Unlock()
}

func (s *Store) notify(ctx context.Context, version int64) {
	_ = s.redis.Publish(ctx, s.cfg.PubSubChannel, version).Err()
}
