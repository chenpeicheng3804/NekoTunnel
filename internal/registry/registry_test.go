package registry

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type memStore struct {
	mu    sync.Mutex
	nodes map[string]Node
	byIP  map[string]string
	ports map[int]struct{}
}

func newMemStore() *memStore {
	return &memStore{nodes: map[string]Node{}, byIP: map[string]string{}, ports: map[int]struct{}{}}
}

func (m *memStore) SaveNode(_ context.Context, n Node, _ time.Duration) error {
	m.mu.Lock()
	m.nodes[n.ID] = n
	m.byIP[n.ExportIP] = n.ID
	m.mu.Unlock()
	return nil
}
func (m *memStore) GetNode(_ context.Context, id string) (Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.nodes[id]
	if !ok {
		return Node{}, errors.New("not found")
	}
	return n, nil
}
func (m *memStore) GetNodeByIP(_ context.Context, ip string) (Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.byIP[ip]
	if !ok {
		return Node{}, errors.New("not found")
	}
	return m.nodes[id], nil
}
func (m *memStore) DeleteNode(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n, ok := m.nodes[id]; ok {
		delete(m.byIP, n.ExportIP)
	}
	delete(m.nodes, id)
	return nil
}
func (m *memStore) ListNodes(_ context.Context) ([]Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Node, 0, len(m.nodes))
	for _, n := range m.nodes {
		out = append(out, n)
	}
	return out, nil
}
func (m *memStore) AllocatePort(_ context.Context, _ Node, min, max int) (int, error) {
	for p := min; p <= max; p++ {
		if _, ok := m.ports[p]; !ok {
			m.ports[p] = struct{}{}
			return p, nil
		}
	}
	return 0, errors.New("exhausted")
}
func (m *memStore) ReleasePort(_ context.Context, n Node) error {
	delete(m.ports, n.RemotePort)
	return nil
}
func (m *memStore) ResolveExportIP(ctx context.Context, ip string) (Node, error) {
	return m.GetNodeByIP(ctx, ip)
}

func newTestRegistry(ttl time.Duration) (*Registry, *memStore) {
	s := newMemStore()
	return New(s, ttl, PortRange{Min: 18000, Max: 18010}), s
}

// TestRegister 验证Register 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestRegister(t *testing.T) {
	r, _ := newTestRegistry(time.Minute)
	defer r.Close()
	n, dup, err := r.Register(context.Background(), Node{ExportIP: "1.2.3.4", Province: 440000, City: 440100})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if dup {
		t.Fatal("first register should not be duplicate")
	}
	if n.RemotePort < 18000 || n.RemotePort > 18010 {
		t.Fatalf("port = %d", n.RemotePort)
	}
	if n.ID == "" {
		t.Fatal("empty node id")
	}
}

// TestRegisterIdempotent 验证Register Idempotent 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestRegisterIdempotent(t *testing.T) {
	r, _ := newTestRegistry(time.Minute)
	defer r.Close()
	ctx := context.Background()
	n1, _, _ := r.Register(ctx, Node{ExportIP: "1.2.3.4"})
	n2, dup, err := r.Register(ctx, Node{ExportIP: "1.2.3.4"})
	if err != nil || !dup {
		t.Fatalf("second register dup=%v err=%v", dup, err)
	}
	if n1.ID != n2.ID || n1.RemotePort != n2.RemotePort {
		t.Fatalf("not idempotent: %+v vs %+v", n1, n2)
	}
}

// TestRegisterRequiresIP 验证Register Requires IP 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestRegisterRequiresIP(t *testing.T) {
	r, _ := newTestRegistry(time.Minute)
	defer r.Close()
	if _, _, err := r.Register(context.Background(), Node{}); err == nil {
		t.Fatal("expected error")
	}
}

// TestHeartbeat 验证Heartbeat 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestHeartbeat(t *testing.T) {
	r, _ := newTestRegistry(time.Minute)
	defer r.Close()
	ctx := context.Background()
	n, _, _ := r.Register(ctx, Node{ExportIP: "1.2.3.4"})
	before := n.ExpiresAt
	time.Sleep(10 * time.Millisecond)
	if err := r.Heartbeat(ctx, n.ID, NodeStats{ActiveConns: 5}); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	got, ok := r.Get(n.ID)
	if !ok || !got.ExpiresAt.After(before) {
		t.Fatalf("ttl not renewed: %+v", got)
	}
	if got.Stats.ActiveConns != 5 {
		t.Fatalf("stats not saved: %+v", got.Stats)
	}
}

// TestHeartbeatUnknownNode 验证Heartbeat Unknown Node 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestHeartbeatUnknownNode(t *testing.T) {
	r, _ := newTestRegistry(time.Minute)
	defer r.Close()
	if err := r.Heartbeat(context.Background(), "nope", NodeStats{}); err == nil {
		t.Fatal("expected error")
	}
}

// TestDeregister 验证Deregister 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestDeregister(t *testing.T) {
	r, store := newTestRegistry(time.Minute)
	defer r.Close()
	ctx := context.Background()
	n, _, _ := r.Register(ctx, Node{ExportIP: "1.2.3.4"})
	if err := r.Deregister(ctx, n.ID); err != nil {
		t.Fatalf("deregister: %v", err)
	}
	if _, ok := r.Get(n.ID); ok {
		t.Fatal("node still in registry")
	}
	if _, err := store.GetNode(ctx, n.ID); err == nil {
		t.Fatal("node still in store")
	}
	if _, ok := store.ports[n.RemotePort]; ok {
		t.Fatal("port not released")
	}
}

// TestDeregisterByIP 验证Deregister By IP 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestDeregisterByIP(t *testing.T) {
	r, _ := newTestRegistry(time.Minute)
	defer r.Close()
	ctx := context.Background()
	n, _, _ := r.Register(ctx, Node{ExportIP: "1.2.3.4"})
	if err := r.DeregisterByIP(ctx, "1.2.3.4"); err != nil {
		t.Fatalf("deregister by ip: %v", err)
	}
	if _, ok := r.Get(n.ID); ok {
		t.Fatal("node still present")
	}
}

// TestExpire 验证Expire 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestExpire(t *testing.T) {
	var expired Node
	var mu sync.Mutex
	r, store := newTestRegistry(120 * time.Millisecond)
	defer r.Close()
	r.OnExpire(func(n Node) {
		mu.Lock()
		expired = n
		mu.Unlock()
	})
	ctx := context.Background()
	n, _, _ := r.Register(ctx, Node{ExportIP: "1.2.3.4"})
	time.Sleep(900 * time.Millisecond)
	if _, ok := r.Get(n.ID); ok {
		t.Fatal("expired node still in registry")
	}
	if _, err := store.GetNode(ctx, n.ID); err == nil {
		t.Fatal("expired node still in store")
	}
	if _, ok := store.ports[n.RemotePort]; ok {
		t.Fatal("expired node port not released")
	}
	mu.Lock()
	defer mu.Unlock()
	if expired.ID != n.ID {
		t.Fatalf("expire callback not called, got %+v", expired)
	}
}

// TestHeartbeatPreventsExpire 验证Heartbeat Prevents Expire 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestHeartbeatPreventsExpire(t *testing.T) {
	r, _ := newTestRegistry(300 * time.Millisecond)
	defer r.Close()
	ctx := context.Background()
	n, _, _ := r.Register(ctx, Node{ExportIP: "1.2.3.4"})
	deadline := time.Now().Add(700 * time.Millisecond)
	for time.Now().Before(deadline) {
		_ = r.Heartbeat(ctx, n.ID, NodeStats{})
		time.Sleep(60 * time.Millisecond)
	}
	if _, ok := r.Get(n.ID); !ok {
		t.Fatal("node expired despite heartbeats")
	}
}

// TestIsAlive 验证Is Alive 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestIsAlive(t *testing.T) {
	r, _ := newTestRegistry(50 * time.Millisecond)
	defer r.Close()
	ctx := context.Background()
	n, _, _ := r.Register(ctx, Node{ExportIP: "1.2.3.4"})
	if !r.IsAlive(n.ID, time.Now()) {
		t.Fatal("should be alive")
	}
	time.Sleep(100 * time.Millisecond)
	if r.IsAlive(n.ID, time.Now()) {
		t.Fatal("should be expired")
	}
}

// TestMemoryPortAllocator 验证Memory Port Allocator 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestMemoryPortAllocator(t *testing.T) {
	p := NewMemoryPortAllocator(18000, 18002)
	a, err := p.Allocate(context.Background(), 0, 0)
	if err != nil || a != 18000 {
		t.Fatalf("first = %d, %v", a, err)
	}
	b, _ := p.Allocate(context.Background(), 0, 0)
	c, _ := p.Allocate(context.Background(), 0, 0)
	if a != 18000 || b != 18001 || c != 18002 {
		t.Fatalf("ports = %d,%d,%d", a, b, c)
	}
	if _, err := p.Allocate(context.Background(), 0, 0); err == nil {
		t.Fatal("pool should be exhausted")
	}
	_ = p.Release(context.Background(), b)
	d, err := p.Allocate(context.Background(), 0, 0)
	if err != nil || d != b {
		t.Fatalf("released port not reused: %d, %v", d, err)
	}
}
