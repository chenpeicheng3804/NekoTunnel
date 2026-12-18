// Package config 负责解析并校验编译期注入的 BuildConfigJSON。
//
// 本包是三个运行时服务（client / server / tunnel）共享的配置入口：
//   - 配置来源唯一：nekotool 将 nekotool.yaml 序列化为 JSON 后经 -ldflags -X 注入；
//   - 运行时不读配置文件；除 neko-server 的 NEKO_FRP_TOKEN / NEKO_FRP_PUBLIC_ADDR / NEKO_FRP_BIND_PORT 外，不接受环境变量覆盖；
//   - Load 按角色校验必填项，校验失败直接返回错误，调用方应终止启动。
//
// Config 用单个结构体容纳三个角色的全部字段，这是为了让 nekotool 只需一种
// JSON 格式；每个角色只校验自己关心的字段，忽略其他角色的配置。
package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Role 标识使用配置的程序角色，决定 Load 校验哪些必填字段。
type Role string

// 三个合法角色值，与 nekotool.yaml 的 services 下的键名一致。
const (
	RoleClient Role = "client" // 出口节点：校验 API 域名、SM2 公钥、代理凭证、心跳间隔
	RoleServer Role = "server" // 中心节点：校验 SM2 密钥对、frp、Redis、鉴权、实例信息
	RoleTunnel Role = "tunnel" // 网关：校验 API 地址与 Key、代理凭证、出口池来源
)

// Duration 包装 time.Duration，使 JSON 既能用 "20s" 字符串也能用纳秒数字。
//
// 构建注入的 JSON 里人类可读的字符串（如 5m、60s）更易维护，
// 数字形式用于兼容程序内部序列化。零值表示未设置，由 applyDefaults 填默认值。
type Duration time.Duration

// UnmarshalJSON 解析 JSON 中的时长值。
//
// 参数 b 是 JSON 字段的原始字节：
//   - 字符串：用 time.ParseDuration 解析，如 "20s"、"1m30s"；
//   - 数字：按纳秒解释，直接转为 Duration。
//
// 返回错误时说明格式非法，Load 会将其包装为配置解析失败。
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		var n int64
		if err2 := json.Unmarshal(b, &n); err2 == nil {
			*d = Duration(n)
			return nil
		}
		return fmt.Errorf("duration must be string or number: %s", b)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

// MarshalJSON 将时长序列化为 "1m0s" 形式的可读字符串。
//
// 与 UnmarshalJSON 对称，便于 nekotool 输出配置摘要时可读。
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// Duration 返回底层 time.Duration 值，供 time 相关 API 直接使用。
func (d Duration) Duration() time.Duration { return time.Duration(d) }

// Config 是三个程序共用的完整配置结构。
//
// 字段按角色分组，但物理上共享一个结构体，原因见包注释。
// 所有字段由 BuildConfigJSON 一次性注入；BuildVersion / BuildTime 单独注入，
// 标记 json:"-" 因为它们是构建元数据而非业务配置。
//
// 并发安全：Config 在 Load 返回后应视为只读，不做运行时修改。
type Config struct {
	// 通用配置：三个角色都会用到
	LogLevel string `json:"log_level,omitempty"` // 日志级别：debug/info/warn/error，默认 info

	// 客户端（RoleClient）相关配置
	APIDomain         string   `json:"api_domain,omitempty"`         // NekoServer API 基址，必须是合法 http(s) URL
	SM2PublicKey      string   `json:"sm2_public_key,omitempty"`     // SM2 公钥的 base64(DER)，客户端仅持有公钥
	ProxyUser         string   `json:"proxy_user,omitempty"`         // 网关代理认证用户名；client 本地代理不使用（免认证）
	ProxyPassword     string   `json:"proxy_password,omitempty"`     // 网关代理认证密码；client 本地代理不使用
	LocalAddr         string   `json:"local_addr,omitempty"`         // 本地代理监听地址，默认 127.0.0.1（仅本机可见）
	PortRange         string   `json:"port_range,omitempty"`         // 本地代理端口范围，如 20000-20100；空则随机端口
	HeartbeatInterval Duration `json:"heartbeat_interval,omitempty"` // 心跳间隔，必须小于 HeartbeatTimeout，默认 20s
	RegisterRetries   int      `json:"register_retries,omitempty"`   // 注册失败后的退避重试次数，默认 3

	// 服务端（RoleServer）相关配置
	SM2PrivateKey    string   `json:"sm2_private_key,omitempty"`   // SM2 私钥的 base64(DER)，用于解密客户端请求
	FRPBindAddr      string   `json:"frp_bind_addr,omitempty"`     // frps 监听地址，默认 0.0.0.0
	FRPBindPort      int      `json:"frp_bind_port,omitempty"`     // frps 监听端口，默认 7000，运行时 NEKO_FRP_BIND_PORT 可覆盖
	FRPToken         string   `json:"frp_token,omitempty"`         // frp token：可选，运行时 NEKO_FRP_TOKEN 可覆盖，为空时服务端自动生成
	FRPPublicAddr    string   `json:"frp_public_addr,omitempty"`   // frps 对外地址：可选，运行时 NEKO_FRP_PUBLIC_ADDR 可覆盖，为空时探测网卡 IP
	RemotePortRange  string   `json:"remote_port_range,omitempty"` // 可分配的 frp 远程端口范围，默认 18000-19000
	RedisAddr        string   `json:"redis_addr,omitempty"`        // Redis 地址 host:port，代理目录的唯一真相源
	RedisPassword    string   `json:"redis_password,omitempty"`    // Redis 密码，空表示无密码
	RedisDB          int      `json:"redis_db,omitempty"`          // Redis 库编号，默认 0
	HeartbeatTimeout Duration `json:"heartbeat_timeout,omitempty"` // 心跳超时：超过此时间未收到心跳即判定失联，默认 60s
	ProxyTTL         Duration `json:"proxy_ttl,omitempty"`         // 代理记录 TTL，与 HeartbeatTimeout 一致，每次心跳续期
	TimestampSkew    Duration `json:"timestamp_skew,omitempty"`    // SM2 请求时间戳允许的最大偏差，默认 30s，防重放
	AdminToken       string   `json:"admin_token,omitempty"`       // 管理 API 的 Bearer Token
	MaxExits         int      `json:"max_exits,omitempty"`         // 最大出口数，注册容量上限，默认 1000
	Blacklist        []string `json:"blacklist,omitempty"`         // 拒绝注册的出口 IP 列表
	InstanceID       string   `json:"instance_id,omitempty"`       // frps 实例标识，可留空由运行时按端点派生；NEKO_INSTANCE_ID 优先覆盖
	TrustedProxies   string   `json:"trusted_proxies,omitempty"`   // 信任的 nginx CIDR，只有来自此网段的 X-Real-IP 才采信
	CacheTTL         Duration `json:"cache_ttl,omitempty"`         // 内存缓存有效期，Pub/Sub 失效的兜底，默认 5s
	PubSubChannel    string   `json:"pubsub_channel,omitempty"`    // Redis 变更通知频道，只传版本号，默认 nekotunnel:changes
	HealthPath       string   `json:"health_path,omitempty"`       // 健康检查路径，默认 /healthz

	// 网关（RoleTunnel）相关配置
	LogDir              string   `json:"log_dir,omitempty"`               // 运行日志目录，写 access/proxy/register.log，默认 logs
	ListenAddr          string   `json:"listen_addr,omitempty"`           // 代理监听地址，HTTP/SOCKS5 共用，默认 :1080
	PoolSource          string   `json:"pool_source,omitempty"`           // 出口来源：local / api / pool，整合后默认 api
	APIURL              string   `json:"api_url,omitempty"`               // NekoServer API 基址，如 http://neko-server/api/v1
	APIKey              string   `json:"api_key,omitempty"`               // 网关 API Key：server 校验、tunnel 通过 X-Neko-Key 发送，两端必须一致
	Whitelist           []string `json:"whitelist,omitempty"`             // 允许接入的客户端 IP/CIDR；非空时只允许名单内
	BlacklistCIDR       []string `json:"blacklist_cidr,omitempty"`        // 拒绝接入的客户端 IP/CIDR，优先级高于白名单
	Bypass              []string `json:"bypass,omitempty"`                // 绕过代理直连的目标域名/IP，如 localhost
	PanelAddr           string   `json:"panel_addr,omitempty"`            // Web 面板监听地址，默认 :8081
	Language            string   `json:"language,omitempty"`              // 面板语言 zh / en，默认 zh
	Theme               string   `json:"theme,omitempty"`                 // 面板主题 light / dark / auto，默认 auto
	PollInterval        Duration `json:"poll_interval,omitempty"`         // 出口池增量拉取间隔，默认 5s
	PubSubEnabled       bool     `json:"pubsub_enabled,omitempty"`        // 是否订阅 Pub/Sub 版本号通知以触发即时拉取
	RedisUsername       string   `json:"redis_username,omitempty"`        // Pub/Sub 订阅专用只读账号用户名（tunnel_sub）
	AccessRedisUsername string   `json:"access_redis_username,omitempty"` // 访问控制规则持久化专用可写账号；留空时用 default 用户
	AccessRedisPassword string   `json:"access_redis_password,omitempty"` // 访问控制规则持久化专用可写账号密码

	// 构建元数据：由 -ldflags -X 单独注入，不参与 JSON 反序列化
	BuildVersion string `json:"-"` // 构建版本号，来自 git describe
	BuildTime    string `json:"-"` // 构建时间，UTC RFC3339
}

// Load 解析 BuildConfigJSON 并按指定角色校验。
//
// 参数：
//   - raw：注入的 JSON 字符串；空白视为未注入，直接报错；
//   - role：调用方角色，决定 validate 检查哪些必填字段。
//
// 流程：解析 JSON → applyDefaults 填默认值 → validate 按角色校验。
// 任一环节失败都返回错误，调用方应打印错误并立即退出（配置不可降级）。
//
// 返回的 Config 已填好默认值，调用方不应再修改。
func Load(raw string, role Role) (*Config, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("empty injected config")
	}
	var cfg Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	applyDefaults(&cfg)
	if err := validate(&cfg, role); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// LoadWithBuildInfo 在 Load 基础上附带构建版本与时间。
//
// version / buildTime 由 nekotool 通过 -X 注入到各程序的包级变量，
// 本函数把它们写入 Config 供 /api/v1/system/info 与启动日志使用。
// 这两个字段不参与业务校验，为空也不影响配置合法性。
func LoadWithBuildInfo(raw, version, buildTime string, role Role) (*Config, error) {
	cfg, err := Load(raw, role)
	if err != nil {
		return nil, err
	}
	cfg.BuildVersion = version
	cfg.BuildTime = buildTime
	return cfg, nil
}

// applyDefaults 为未设置的可选字段填充默认值。
//
// 默认值与 RULES.md / 04-配置参考.md 保持一致，集中在此处避免各处重复。
// 注意：必填字段（如 APIDomain、RedisAddr）不在此处填默认值，
// 它们必须由 nekotool 显式注入，否则 validate 会拒绝启动。
func applyDefaults(c *Config) {
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	if c.LocalAddr == "" {
		c.LocalAddr = "127.0.0.1"
	}
	if c.HeartbeatInterval == 0 {
		c.HeartbeatInterval = Duration(20 * time.Second)
	}
	if c.RegisterRetries == 0 {
		c.RegisterRetries = 3
	}
	if c.FRPBindAddr == "" {
		c.FRPBindAddr = "0.0.0.0"
	}
	if c.FRPBindPort == 0 {
		c.FRPBindPort = 7000
	}
	if c.RemotePortRange == "" {
		c.RemotePortRange = "18000-19000"
	}
	if c.HeartbeatTimeout == 0 {
		c.HeartbeatTimeout = Duration(60 * time.Second)
	}
	if c.ProxyTTL == 0 {
		c.ProxyTTL = Duration(60 * time.Second)
	}
	if c.TimestampSkew == 0 {
		c.TimestampSkew = Duration(30 * time.Second)
	}
	if c.MaxExits == 0 {
		c.MaxExits = 1000
	}
	if c.CacheTTL == 0 {
		c.CacheTTL = Duration(5 * time.Second)
	}
	if c.PubSubChannel == "" {
		c.PubSubChannel = "nekotunnel:changes"
	}
	if c.HealthPath == "" {
		c.HealthPath = "/healthz"
	}
	if c.ListenAddr == "" {
		c.ListenAddr = ":1080"
	}
	if c.LogDir == "" {
		c.LogDir = "logs"
	}
	if c.PoolSource == "" {
		c.PoolSource = "api"
	}
	if c.PanelAddr == "" {
		c.PanelAddr = ":8081"
	}
	if c.Language == "" {
		c.Language = "zh"
	}
	if c.Theme == "" {
		c.Theme = "auto"
	}
	if c.PollInterval == 0 {
		c.PollInterval = Duration(5 * time.Second)
	}
}

// validate 按角色校验配置的必填项与取值约束。
//
// 之所以按角色分别校验，是因为 Config 共用结构体，
// 若统一校验会导致客户端因缺少 Redis 配置而无法启动。
//
// 关键约束：
//   - client：心跳间隔必须小于服务端 60s 超时，否则会被误判失联；
//   - tunnel：pool_source 只能是 local/api/pool 三种来源；
//   - 未知角色直接拒绝，避免拼写错误导致静默跳过校验。
func validate(c *Config, role Role) error {
	if c.RedisDB < 0 {
		return fmt.Errorf("redis_db must be >= 0")
	}
	switch role {
	case RoleClient:
		if c.APIDomain == "" {
			return fmt.Errorf("client: api_domain is required")
		}
		if u, err := url.Parse(c.APIDomain); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("client: api_domain must be a valid http(s) URL")
		}
		if c.SM2PublicKey == "" {
			return fmt.Errorf("client: sm2_public_key is required")
		}
		// 出口本地代理免认证：它只接受 frpc 的本机回环连接，用户认证在网关入口统一完成。
		// 保留 proxy_user/password 字段仅为兼容旧构建配置，client 不再强制要求（RULES N7）。
		if time.Duration(c.HeartbeatInterval) >= time.Duration(c.HeartbeatTimeout) {
			return fmt.Errorf("client: heartbeat_interval must be less than server timeout (60s)")
		}
	case RoleServer:
		if c.SM2PrivateKey == "" || c.SM2PublicKey == "" {
			return fmt.Errorf("server: sm2_private_key and sm2_public_key are required")
		}
		// frp_token 与 frp_public_addr 允许为空：neko-server 启动时自动生成/探测；
		// NEKO_FRP_TOKEN / NEKO_FRP_PUBLIC_ADDR 可在运行时覆盖（见 cmd/neko-server）。
		if c.RedisAddr == "" {
			return fmt.Errorf("server: redis_addr is required")
		}
		if c.ProxyUser == "" || c.ProxyPassword == "" {
			return fmt.Errorf("server: proxy_user and proxy_password are required")
		}
		if c.AdminToken == "" {
			return fmt.Errorf("server: admin_token is required")
		}
		if c.APIKey == "" {
			return fmt.Errorf("server: api_key is required for gateway endpoints")
		}
		// instance_id 允许留空：neko-server 运行时按 (frps 地址, 端口) 派生
		// 稳定且唯一的实例 ID，避免多实例共用模板占位值时争用端口池。
		if c.TrustedProxies == "" {
			return fmt.Errorf("server: trusted_proxies is required")
		}
	case RoleTunnel:
		if c.APIURL == "" {
			return fmt.Errorf("tunnel: api_url is required")
		}
		if c.APIKey == "" {
			return fmt.Errorf("tunnel: api_key is required")
		}
		if c.ProxyUser == "" || c.ProxyPassword == "" {
			return fmt.Errorf("tunnel: proxy_user and proxy_password are required")
		}
		switch c.PoolSource {
		case "local", "api", "pool":
		default:
			return fmt.Errorf("tunnel: pool_source must be local/api/pool")
		}
	default:
		return fmt.Errorf("unknown role: %s", role)
	}
	return nil
}
