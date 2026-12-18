// Package pool 实现出口池：就绪队列、健康评分、失败归因与自动扩容。
package pool

import (
	"errors"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"nekotunnel/internal/tunnelconfig"
)

// Exit 表示一个可用出口。
type Exit struct {
	// Exit 是一个可转发流量的出口节点。
	//
	// Endpoint 为 frps 暴露的 address:port；Protocols 表示支持的入站协议。
	// City/Province 用 uint32 存完整行政编码。AuthUser/AuthPassword 是连接该出口的凭证。
	ID           string
	Endpoint     string
	Protocols    []string
	City         uint32
	Province     uint32
	AuthUser     string
	AuthPassword string
}

// exitState 是出口的内部状态。
type exitState struct {
	exit        Exit
	score       atomic.Int64 // 0-100
	load        atomic.Int64
	failures    atomic.Uint64
	successes   atomic.Uint64
	lastFail    atomic.Int64
	enabled      atomic.Bool
	manualOff    atomic.Bool // 面板手动禁用，自动冷却恢复不得覆盖
	cooldownEnd  atomic.Int64
	assignedAt  atomic.Int64  // 上次被取用的时间，用于按时间轮换
	used        atomic.Uint64 // 被取用次数，用于按次数轮换
}

// Config 是出口池配置。
type Config struct {
	MinReady        int           // 就绪队列最小数量，触发扩容
	MaxExits        int           // 最大出口数
	FailureWindow   time.Duration // 失败归因窗口
	Cooldown        time.Duration // 坏出口冷却时间
	ExpandThreshold float64       // 失败占比阈值触发扩容
}

// Pool 管理出口池。
type Pool struct {
	// Pool 管理出口池，提供轮询/加权取用与健康评分。
	//
	// exits map 保存全部出口状态；ready channel 仅作为取用提示，
	// 队列为空或包含失效项时会回扫 exits，避免候选令牌丢失导致误报无出口。
	// 并发安全：map 用 RWMutex，分数/负载用 atomic。
	cfg            Config
	mu             sync.RWMutex
	exits          map[string]*exitState
	ready          chan *exitState
	cursor         atomic.Uint64
	stop           chan struct{}
	closed         atomic.Bool
	runtime        *tunnelconfig.Store // 可选：面板热更新的运行配置
	manualDisabled map[string]bool     // 面板手动禁用的出口 ID，来自 Redis 真相源
}

// New 创建 Pool。
func New(cfg Config) *Pool {
	// New 创建 Pool 并填默认配置。
	// 参数见 Config；返回后可调用 Add 添加出口，Close 释放资源。
	if cfg.MinReady <= 0 {
		cfg.MinReady = 1
	}
	if cfg.MaxExits <= 0 {
		cfg.MaxExits = 1000
	}
	if cfg.FailureWindow <= 0 {
		cfg.FailureWindow = 30 * time.Second
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = 30 * time.Second
	}
	if cfg.ExpandThreshold <= 0 || cfg.ExpandThreshold > 1 {
		cfg.ExpandThreshold = 0.5
	}
	p := &Pool{
		cfg:            cfg,
		exits:          make(map[string]*exitState),
		ready:          make(chan *exitState, cfg.MaxExits),
		stop:           make(chan struct{}),
		manualDisabled: make(map[string]bool),
	}
	return p
}

// Add 添加出口。
func (p *Pool) Add(e Exit) error {
	// Add 添加或更新出口。
	//
	// 参数 e 的 ID 与 Endpoint 必填。已存在 ID 时只更新 Exit 信息，
	// 不重置健康分与负载；新出口初始分数 100，若该 ID 在手动禁用集合中
	// 则保持禁用且不入就绪队列，否则启用并入队。
	if e.ID == "" || e.Endpoint == "" {
		return errors.New("exit id and endpoint required")
	}
	p.mu.Lock()
	st, exists := p.exits[e.ID]
	if exists {
		st.exit = e
		p.mu.Unlock()
		return nil
	}
	if len(p.exits) >= p.cfg.MaxExits {
		p.mu.Unlock()
		return errors.New("exit pool full")
	}
	st = &exitState{exit: e}
	st.score.Store(100)
	disabled := p.manualDisabled[e.ID]
	st.enabled.Store(!disabled)
	st.manualOff.Store(disabled)
	p.exits[e.ID] = st
	p.mu.Unlock()
	if !disabled {
		p.pushReady(st)
	}
	return nil
}

// Remove 移除出口。
func (p *Pool) Remove(id string) {
	// Remove 从池中移除出口。
	// 不负责关闭已有连接，调用方需保证不再使用该出口。
	p.mu.Lock()
	delete(p.exits, id)
	p.mu.Unlock()
}

// SetRuntimeConfig 注入面板可热更新的运行配置，供选出口策略读取。
func (p *Pool) SetRuntimeConfig(s *tunnelconfig.Store) {
	p.runtime = s
}

// SetEnabled 手动启用或禁用出口，只改变内存中的可用状态；
// 持久化由调用方在成功后写入 Redis（RULES C17）。
func (p *Pool) SetEnabled(id string, enabled bool) error {
	p.mu.Lock()
	st, ok := p.exits[id]
	if !ok {
		p.mu.Unlock()
		return errors.New("exit not found: " + id)
	}
	if enabled {
		delete(p.manualDisabled, id)
	} else {
		p.manualDisabled[id] = true
	}
	p.mu.Unlock()
	st.manualOff.Store(!enabled)
	if enabled {
		st.failures.Store(0)
		st.cooldownEnd.Store(0)
		st.score.Store(80)
		st.enabled.Store(true)
		p.pushReady(st)
	} else {
		st.enabled.Store(false)
	}
	return nil
}

// ApplyDisabled 批量应用从 Redis 加载的手动禁用集合，用于启动加载与多实例广播。
// 只处理状态发生变化的出口，避免反复入队；未变化的自动冷却状态保持原样。
func (p *Pool) ApplyDisabled(ids []string) {
	next := make(map[string]bool, len(ids))
	for _, id := range ids {
		next[id] = true
	}
	p.mu.Lock()
	prev := p.manualDisabled
	p.manualDisabled = next
	type change struct {
		st  *exitState
		now bool
	}
	var changes []change
	for id, st := range p.exits {
		was, now := prev[id], next[id]
		if was != now {
			changes = append(changes, change{st: st, now: now})
		}
	}
	p.mu.Unlock()
	for _, c := range changes {
		c.st.manualOff.Store(c.now)
		if c.now {
			c.st.enabled.Store(false)
			continue
		}
		c.st.failures.Store(0)
		c.st.cooldownEnd.Store(0)
		c.st.score.Store(80)
		c.st.enabled.Store(true)
		p.pushReady(c.st)
	}
}

// ManuallyDisabled 返回当前手动禁用的出口 ID 列表。
func (p *Pool) ManuallyDisabled() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, len(p.manualDisabled))
	for id := range p.manualDisabled {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// Get 取一个出口。按运行配置选择轮询或加权模式，并应用寿命、单出口并发与排队等待。
func (p *Pool) Get() (Exit, error) {
	if p.closed.Load() {
		return Exit{}, errors.New("pool closed")
	}
	cfg := tunnelconfig.Config{}
	if p.runtime != nil {
		cfg = p.runtime.Get()
	}
	if cfg.SelectionMode == tunnelconfig.ModeLoadBalance {
		return p.weightedGet(cfg)
	}
	deadline := time.Time{}
	if cfg.ExitWaitTimeout > 0 {
		deadline = time.Now().Add(cfg.ExitWaitTimeout.Duration())
	}
	seen := make(map[string]bool)
	maxAttempts := 2*p.exitCount() + 2
	attempts := 0
	for {
		// ready 只是取用提示：令牌丢失、过期或指向已禁用出口时回扫全量出口。
		st := p.popReady(seen)
		if st == nil {
			st = p.findCandidate(seen, cfg)
		}
		if st == nil && len(seen) > 0 {
			// 已跳过的出口可能因寿命重置重新可用，本轮允许复用一次。
			st = p.findCandidate(nil, cfg)
		}
		if st != nil {
			attempts++
			if e, ok := p.take(st, cfg); ok {
				return e, nil
			}
			seen[st.exit.ID] = true
			if attempts >= maxAttempts {
				break
			}
			continue
		}
		if deadline.IsZero() {
			return Exit{}, errors.New("no available exit")
		}
		if time.Now().After(deadline) {
			return Exit{}, errors.New("no available exit after wait")
		}
		timer := time.NewTimer(20 * time.Millisecond)
		select {
		case <-timer.C:
		case <-p.stop:
			timer.Stop()
			return Exit{}, errors.New("pool closed")
		}
	}
	return Exit{}, errors.New("no available exit")
}

// popReady 从就绪队列取一个本轮未尝试过的出口，丢弃重复令牌。
func (p *Pool) popReady(seen map[string]bool) *exitState {
	for {
		select {
		case st := <-p.ready:
			if st == nil || seen[st.exit.ID] {
				continue
			}
			return st
		default:
			return nil
		}
	}
}

// findCandidate 从全量出口中按轮询起点选一个当前可用的候选。
func (p *Pool) findCandidate(seen map[string]bool, cfg tunnelconfig.Config) *exitState {
	p.mu.RLock()
	states := make([]*exitState, 0, len(p.exits))
	for _, st := range p.exits {
		states = append(states, st)
	}
	p.mu.RUnlock()
	if len(states) == 0 {
		return nil
	}
	sort.Slice(states, func(i, j int) bool { return states[i].exit.ID < states[j].exit.ID })
	start := int((p.cursor.Add(1) - 1) % uint64(len(states)))
	for i := 0; i < len(states); i++ {
		st := states[(start+i)%len(states)]
		if seen[st.exit.ID] || !p.isAvailable(st) || p.lifetimeExpired(st, cfg) {
			continue
		}
		if cfg.CheckOnUse && st.score.Load() < 30 {
			continue
		}
		if cfg.MaxConcurrentPerExit > 0 && !cfg.AutoExpand && st.load.Load() >= int64(cfg.MaxConcurrentPerExit) {
			continue
		}
		return st
	}
	return nil
}

func (p *Pool) exitCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.exits)
}

// take 检查出口是否可分配，通过则占用并累计取用次数。
func (p *Pool) take(st *exitState, cfg tunnelconfig.Config) (Exit, bool) {
	if st == nil {
		return Exit{}, false
	}
	p.mu.RLock()
	_, exists := p.exits[st.exit.ID]
	p.mu.RUnlock()
	if !exists || !p.isAvailable(st) {
		return Exit{}, false
	}
	// 取用前校验：健康分过低的出口本轮跳过，由失败归因与冷却机制恢复。
	if cfg.CheckOnUse && st.score.Load() < 30 {
		p.pushReady(st)
		return Exit{}, false
	}
	if p.lifetimeExpired(st, cfg) ||
		(cfg.MaxConcurrentPerExit > 0 && !cfg.AutoExpand && st.load.Load() >= int64(cfg.MaxConcurrentPerExit)) {
		p.pushReady(st)
		return Exit{}, false
	}
	p.markTaken(st)
	return st.exit, true
}

// lifetimeExpired 判断出口是否达到时间/次数寿命；达到时重置计数让本轮跳过。
func (p *Pool) lifetimeExpired(st *exitState, cfg tunnelconfig.Config) bool {
	expired := false
	if cfg.ExitLifetime > 0 {
		if at := st.assignedAt.Load(); at > 0 && time.Since(time.Unix(0, at)) >= cfg.ExitLifetime.Duration() {
			expired = true
		}
	}
	if cfg.ExitRequestLimit > 0 && st.used.Load() >= uint64(cfg.ExitRequestLimit) {
		expired = true
	}
	if expired {
		st.used.Store(0)
		st.assignedAt.Store(0)
	}
	return expired
}

func (p *Pool) markTaken(st *exitState) {
	st.load.Add(1)
	st.used.Add(1)
	st.assignedAt.Store(time.Now().UnixNano())
}

// weightedGet 按健康分加权选择，同时应用寿命与单出口并发限制。
func (p *Pool) weightedGet(cfg tunnelconfig.Config) (Exit, error) {
	p.mu.RLock()
	states := make([]*exitState, 0, len(p.exits))
	for _, st := range p.exits {
		if !p.isAvailable(st) || p.lifetimeExpired(st, cfg) {
			continue
		}
		if cfg.CheckOnUse && st.score.Load() < 30 {
			continue
		}
		if cfg.MaxConcurrentPerExit > 0 && !cfg.AutoExpand && st.load.Load() >= int64(cfg.MaxConcurrentPerExit) {
			continue
		}
		states = append(states, st)
	}
	p.mu.RUnlock()
	if len(states) == 0 {
		return Exit{}, errors.New("no available exit")
	}
	total := 0
	for _, st := range states {
		total += int(st.score.Load())
	}
	if total <= 0 {
		st := states[time.Now().UnixNano()%int64(len(states))]
		p.markTaken(st)
		return st.exit, nil
	}
	target := int(math.Mod(float64(time.Now().UnixNano()), float64(total)))
	for _, st := range states {
		target -= int(st.score.Load())
		if target < 0 {
			p.markTaken(st)
			return st.exit, nil
		}
	}
	st := states[len(states)-1]
	p.markTaken(st)
	return st.exit, nil
}

// Release 归还出口（降低负载并重新入队）。
func (p *Pool) Release(id string) {
	// Release 归还出口并降低负载，随后重新推入就绪队列。
	// 负载不会低于 0；已移除的出口归还无效。
	p.mu.RLock()
	st, ok := p.exits[id]
	p.mu.RUnlock()
	if ok {
		if st.load.Add(-1) < 0 {
			st.load.Store(0)
		}
		p.pushReady(st)
	}
}

// Report 报告一次调用结果，更新健康分与失败归因。
func (p *Pool) Report(id string, success bool, latency time.Duration) {
	// Report 上报一次调用结果，更新健康分与失败归因。
	//
	// 成功：失败计数清零、冷却解除、分数 +1（高延迟不加分）。
	// 失败：失败计数 +1、分数 -10；失败占比超阈值则禁用并进入冷却。
	// 分数用 CAS 更新，限制在 0-100。
	p.mu.RLock()
	st, ok := p.exits[id]
	p.mu.RUnlock()
	if !ok {
		return
	}
	if success {
		st.successes.Add(1)
		st.failures.Store(0)
		st.cooldownEnd.Store(0)
		if !st.manualOff.Load() {
			st.enabled.Store(true)
		}
		delta := int64(1)
		if latency > 500*time.Millisecond {
			delta = 0
		}
		p.adjustScore(st, delta)
		return
	}

	st.failures.Add(1)
	st.lastFail.Store(time.Now().UnixNano())
	p.adjustScore(st, -10)
	ratio := p.failureRatio(st)
	if ratio >= p.cfg.ExpandThreshold {
		st.enabled.Store(false)
		st.cooldownEnd.Store(time.Now().Add(p.cfg.Cooldown).UnixNano())
	}
}

// Score 返回出口健康分。
func (p *Pool) Score(id string) int {
	// Score 返回出口健康分（0-100），不存在返回 0。
	p.mu.RLock()
	st, ok := p.exits[id]
	p.mu.RUnlock()
	if !ok {
		return 0
	}
	return int(st.score.Load())
}

// Enabled 返回出口是否可用。
func (p *Pool) Enabled(id string) bool {
	p.mu.RLock()
	st, ok := p.exits[id]
	p.mu.RUnlock()
	if !ok {
		return false
	}
	return p.isAvailable(st)
}

func (p *Pool) isAvailable(st *exitState) bool {
	if end := st.cooldownEnd.Load(); end > 0 && time.Now().UnixNano() >= end {
		st.failures.Store(0)
		st.cooldownEnd.Store(0)
		st.score.Store(80)
		// 手动禁用的出口不因自动冷却到期而恢复，必须由面板显式启用（RULES N18）。
		if !st.manualOff.Load() {
			st.enabled.Store(true)
			p.pushReady(st)
		}
	}
	if st.manualOff.Load() {
		return false
	}
	return st.enabled.Load()
}

// Recover 强制恢复出口。
func (p *Pool) Recover(id string) {
	// Recover 强制恢复出口：清失败计数、解除冷却、分数置 80 并重新入队。
	p.mu.RLock()
	st, ok := p.exits[id]
	p.mu.RUnlock()
	if !ok {
		return
	}
	st.failures.Store(0)
	st.cooldownEnd.Store(0)
	st.enabled.Store(true)
	st.score.Store(80)
	p.pushReady(st)
}

// List 返回全部出口。
func (p *Pool) List() []Exit {
	// List 返回全部出口的快照，按 ID 排序保证稳定。
	p.mu.RLock()
	out := make([]Exit, 0, len(p.exits))
	for _, st := range p.exits {
		out = append(out, st.exit)
	}
	p.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// NeedExpand 判断是否需要扩容（当前可用出口不足最小就绪数）。
func (p *Pool) NeedExpand() bool {
	p.mu.RLock()
	states := make([]*exitState, 0, len(p.exits))
	for _, st := range p.exits {
		states = append(states, st)
	}
	p.mu.RUnlock()
	ready := 0
	for _, st := range states {
		if p.isAvailable(st) {
			ready++
		}
	}
	return ready < p.cfg.MinReady
}

// Close 关闭池。
func (p *Pool) Close() {
	// Close 关闭池，幂等。关闭后 Get 返回错误。
	if p.closed.CompareAndSwap(false, true) {
		close(p.stop)
	}
}

func (p *Pool) pushReady(st *exitState) {
	if st == nil {
		return
	}
	select {
	case p.ready <- st:
	default:
	}
}

func (p *Pool) adjustScore(st *exitState, delta int64) {
	for {
		old := st.score.Load()
		next := old + delta
		if next < 0 {
			next = 0
		}
		if next > 100 {
			next = 100
		}
		if st.score.CompareAndSwap(old, next) {
			return
		}
	}
}

func (p *Pool) failureRatio(st *exitState) float64 {
	f := st.failures.Load()
	s := st.successes.Load()
	total := f + s
	if total == 0 {
		return 0
	}
	return float64(f) / float64(total)
}

// WeightedSelect 按健康分加权选择一个出口（不用就绪队列时使用）。
func (p *Pool) WeightedSelect() (Exit, error) {
	// WeightedSelect 按健康分加权选择一个出口。
	//
	// 不依赖就绪队列，遍历所有可用出口按分数作权重。
	// 用于就绪队列为空但仍想尽力转发的场景。
	p.mu.RLock()
	states := make([]*exitState, 0, len(p.exits))
	for _, st := range p.exits {
		if p.isAvailable(st) {
			states = append(states, st)
		}
	}
	p.mu.RUnlock()
	if len(states) == 0 {
		return Exit{}, errors.New("no available exit")
	}
	total := 0
	for _, st := range states {
		total += int(st.score.Load())
	}
	if total == 0 {
		return states[0].exit, nil
	}
	target := int(math.Mod(float64(time.Now().UnixNano()), float64(total)))
	for _, st := range states {
		target -= int(st.score.Load())
		if target < 0 {
			st.load.Add(1)
			return st.exit, nil
		}
	}
	return states[len(states)-1].exit, nil
}
