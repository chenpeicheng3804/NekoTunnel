package sync

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"nekotunnel/internal/pool"
	"nekotunnel/internal/store"
)

type fakeClient struct {
	mu      sync.Mutex
	version uint64
	items   map[string]store.Proxy
}

func (f *fakeClient) Snapshot(_ context.Context) (uint64, []store.Proxy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.Proxy, 0, len(f.items))
	for _, p := range f.items {
		out = append(out, p)
	}
	return f.version, out, nil
}

func (f *fakeClient) Changes(_ context.Context, since uint64) (uint64, []store.Proxy, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.Proxy, 0, len(f.items))
	for _, p := range f.items {
		out = append(out, p)
	}
	return f.version, out, false, nil
}

type fakeNotifier struct{ ch chan uint64 }

func (n *fakeNotifier) Changes() <-chan uint64 { return n.ch }

// TestHTTPClientSnapshotAndChanges 验证HTTPClient Snapshot And Changes 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestHTTPClientSnapshotAndChanges(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/pool/snapshot", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Neko-Key") != "key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"version":10,"items":[{"id":"p1","endpoint":"a:1","city":440100}]}}`))
	})
	mux.HandleFunc("/pool/changes", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("since"); got != "10" {
			t.Errorf("since = %s, want 10", got)
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"version":11,"changes":[{"op":"upsert","proxy":{"id":"p2","endpoint":"b:2"}}],"has_more":false}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewHTTPClient(srv.URL, "key")
	ctx := context.Background()
	v, items, err := c.Snapshot(ctx)
	if err != nil || v != 10 || len(items) != 1 {
		t.Fatalf("snapshot v=%d items=%v err=%v", v, items, err)
	}
	v, items, more, err := c.Changes(ctx, 10)
	if err != nil || v != 11 || len(items) != 1 || more {
		t.Fatalf("changes v=%d items=%v more=%v err=%v", v, items, more, err)
	}
}

// TestHTTPClientAuthFailure 验证HTTPClient Auth Failure 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestHTTPClientAuthFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	c := NewHTTPClient(srv.URL, "wrong-key")
	if _, _, err := c.Snapshot(context.Background()); err == nil {
		t.Fatal("expected error for 401")
	}
}

// TestSyncerStartAndIncremental 验证Syncer Start And Incremental 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestSyncerStartAndIncremental(t *testing.T) {
	fc := &fakeClient{
		version: 1,
		items: map[string]store.Proxy{
			"px1": {ID: "px1", Endpoint: "a:1", City: 440100},
		},
	}
	p := pool.New(pool.Config{})
	defer p.Close()
	s := New(fc, nil, p, Config{PollInterval: 100 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer s.Close()
	if s.Version() != 1 || len(s.Proxies()) != 1 {
		t.Fatalf("initial sync failed: v=%d proxies=%v", s.Version(), s.Proxies())
	}
	if _, err := p.Get(); err != nil {
		t.Fatalf("pool not populated: %v", err)
	}

	fc.mu.Lock()
	fc.version = 2
	fc.items["px2"] = store.Proxy{ID: "px2", Endpoint: "b:2", City: 440200}
	fc.mu.Unlock()
	s.Wake()
	time.Sleep(60 * time.Millisecond)
	if s.Version() != 2 || len(s.Proxies()) != 2 {
		t.Fatalf("incremental sync failed: v=%d proxies=%v", s.Version(), s.Proxies())
	}
}

// TestSyncerNotifier 验证Syncer Notifier 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestSyncerNotifier(t *testing.T) {
	fc := &fakeClient{version: 1, items: map[string]store.Proxy{}}
	n := &fakeNotifier{ch: make(chan uint64, 1)}
	p := pool.New(pool.Config{})
	defer p.Close()
	s := New(fc, n, p, Config{PollInterval: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	fc.mu.Lock()
	fc.version = 3
	fc.items["px1"] = store.Proxy{ID: "px1", Endpoint: "a:1"}
	fc.mu.Unlock()
	n.ch <- 3
	time.Sleep(60 * time.Millisecond)
	if s.Version() != 3 {
		t.Fatalf("notifier did not trigger sync, version = %d", s.Version())
	}
}

// TestParseVersion 验证Parse Version 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestParseVersion(t *testing.T) {
	if v, err := ParseVersion("123"); err != nil || v != 123 {
		t.Fatalf("parse = %d, %v", v, err)
	}
	if _, err := ParseVersion("bad"); err == nil {
		t.Fatal("expected error")
	}
}
