// Package tunnelconfig 管理 neko-tunnel 运行期可调的代理配置。
//
// 与 internal/config.Config 的分工：
//   - config.Config 是构建期注入的只读真值，改它必须重新构建并重启；
//   - tunnelconfig 是面板可热更新的运行参数，只影响选出口、检测与并发，
//     不触碰 API Key、凭证等会破坏现有连接的字段语义。
//
// 并发安全：Store 用 RWMutex 持有不可变快照，Get 返回副本，Update 校验后原子替换。
package tunnelconfig

import (
	"fmt"
	"strings"
	"sync"

	"nekotunnel/internal/config"
)

// 出口轮换模式。
const (
	ModeCycle       = "cycle"       // 就绪队列轮询
	ModeLoadBalance = "loadbalance" // 按健康分与负载加权
)

// masked 是面板读取凭证时的占位串；回写时遇到它保留旧值，避免明文下发。
const masked = "******"

// Config 是 tunnel 运行期可调配置，字段与面板「代理配置」四组一一对应。
type Config struct {
	// 来源设置（API 代理）
	APIURL        string `json:"api_url"`
	ProxyUser     string `json:"proxy_user"`
	ProxyPassword string `json:"proxy_password"`

	// 出口轮换
	SelectionMode    string          `json:"selection_mode"`     // cycle / loadbalance
	ExitLifetime     config.Duration `json:"exit_lifetime"`      // 出口最长存活时间，0 表示不按时间轮换
	ExitRequestLimit int             `json:"exit_request_limit"` // 单出口最多服务请求数，0 表示不限
	ExitWaitTimeout  config.Duration `json:"exit_wait_timeout"`  // 无可用出口时的排队等待，0 表示立即失败

	// 可用性检测
	CheckURL         string `json:"check_url"`         // 主动探测目标 URL，空表示不主动探测
	CheckOnUse       bool   `json:"check_on_use"`      // 取用前先校验出口可用性
	CheckConcurrency int    `json:"check_concurrency"` // 批量检测并发数

	// 性能与并发
	MaxConcurrent        int  `json:"max_concurrent"`          // 全局并发上限，0 表示不限
	MaxConcurrentPerExit int  `json:"max_concurrent_per_exit"` // 单出口并发上限，0 表示不限
	AutoExpand           bool `json:"auto_expand"`             // 并发顶到上限时允许突破单出口上限
}

// Default 返回带默认值的配置；base 提供来源设置的初值。
func Default(baseAPIURL, baseUser, basePassword string) Config {
	return Config{
		APIURL:           baseAPIURL,
		ProxyUser:        baseUser,
		ProxyPassword:    basePassword,
		SelectionMode:    ModeCycle,
		CheckConcurrency: 4,
	}
}

// Validate 校验配置取值，返回首个错误。
func (c Config) Validate() error {
	switch c.SelectionMode {
	case ModeCycle, ModeLoadBalance:
	default:
		return fmt.Errorf("selection_mode must be cycle or loadbalance")
	}
	if c.ExitRequestLimit < 0 {
		return fmt.Errorf("exit_request_limit must be >= 0")
	}
	if c.CheckConcurrency < 1 {
		return fmt.Errorf("check_concurrency must be >= 1")
	}
	if c.MaxConcurrent < 0 || c.MaxConcurrentPerExit < 0 {
		return fmt.Errorf("concurrency limits must be >= 0")
	}
	return nil
}

// Store 持有当前运行配置快照。
type Store struct {
	mu  sync.RWMutex
	cfg Config
}

// New 创建 Store，传入的配置必须已通过 Validate。
func New(cfg Config) *Store {
	return &Store{cfg: cfg}
}

// Get 返回当前配置副本，供运行逻辑读取。
func (s *Store) Get() Config {
	if s == nil {
		return Config{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// GetForPanel 返回面板展示用副本，凭证以占位串代替。
func (s *Store) GetForPanel() Config {
	c := s.Get()
	if c.ProxyPassword != "" {
		c.ProxyPassword = masked
	}
	return c
}

// Update 校验并原子替换配置。
func (s *Store) Update(cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
	return nil
}

// UpdateFromPanel 处理面板回写：凭证字段为占位串时保留旧值，避免明文被覆盖。
func (s *Store) UpdateFromPanel(cfg Config) error {
	old := s.Get()
	if strings.TrimSpace(cfg.ProxyPassword) == masked || cfg.ProxyPassword == "" {
		cfg.ProxyPassword = old.ProxyPassword
	}
	if strings.TrimSpace(cfg.ProxyUser) == masked {
		cfg.ProxyUser = old.ProxyUser
	}
	return s.Update(cfg)
}
