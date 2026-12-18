// 本文件提供内存端口池，用于单实例和测试场景。
package registry

import (
	"context"
	"errors"
	"sync"
)

// MemoryPortAllocator 是内存端口池，用于单实例或测试场景。
// 分布式场景由 store 包提供基于 Redis Lua 的原子端口池。
type MemoryPortAllocator struct {
	mu   sync.Mutex
	used map[int]struct{}
	min  int
	max  int
}

// NewMemoryPortAllocator 创建内存端口池。
func NewMemoryPortAllocator(min, max int) *MemoryPortAllocator {
	// NewMemoryPortAllocator 创建内存端口池。
	// 参数 min/max 是默认端口范围；Allocate 传 0 时使用此默认值。
	return &MemoryPortAllocator{used: make(map[int]struct{}), min: min, max: max}
}

// Allocate 分配一个空闲端口。
func (p *MemoryPortAllocator) Allocate(ctx context.Context, min, max int) (int, error) {
	// Allocate 分配一个空闲端口。
	//
	// 参数 min/max 为 0 时使用构造时的默认范围；
	// 顺序扫描找到第一个未占用端口并标记。范围耗尽返回错误。
	// 并发安全：整个扫描+标记在锁内完成。
	if min == 0 || max == 0 {
		min, max = p.min, p.max
	}
	if min > max {
		return 0, errors.New("invalid port range")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for port := min; port <= max; port++ {
		if _, ok := p.used[port]; !ok {
			p.used[port] = struct{}{}
			return port, nil
		}
	}
	return 0, errors.New("port pool exhausted")
}

// Release 归还端口。
func (p *MemoryPortAllocator) Release(ctx context.Context, port int) error {
	// Release 归还端口，使其可被再次分配。
	// 归还不存在的端口是安全的空操作。
	p.mu.Lock()
	delete(p.used, port)
	p.mu.Unlock()
	return nil
}

// Used 返回已分配端口数。
func (p *MemoryPortAllocator) Used() int {
	// Used 返回当前已分配的端口数量，用于监控与测试。
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.used)
}
