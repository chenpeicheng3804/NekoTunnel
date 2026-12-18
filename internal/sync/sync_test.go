package sync

import (
	"context"
	"errors"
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
	fail    bool
}

func (f *fakeClient) setFail(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = fail
}

func (f *fakeClient) Snapshot(_ context.Context) (uint64, []store.Proxy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return 0, nil, errors.New("api unavailable")
	}
	out := make([]store.Proxy, 0, len(f.items))
	for _, p := range f.items {
		out = append(out, p)
	}
	return f.version, out, nil
}

func (f *fakeClient) Changes(_ context.Context, _ uint64) (uint64, []store.Proxy, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return 0, nil, false, errors.New("api unavailable")
	}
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
	s.Start(ctx)
	defer s.Close()
	waitFor(t, time.Second, func() bool {
		return s.Version() == 1 && len(s.Proxies()) == 1 && s.Connected()
	})
	if _, err := p.Get(); err != nil {
		t.Fatalf("pool not populated: %v", err)
	}

	fc.mu.Lock()
	fc.version = 2
	fc.items["px2"] = store.Proxy{ID: "px2", Endpoint: "b:2", City: 440200}
	fc.mu.Unlock()
	s.Wake()
	waitFor(t, time.Second, func() bool {
		return s.Version() == 2 && len(s.Proxies()) == 2
	})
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
	s.Start(ctx)
	defer s.Close()
	waitFor(t, time.Second, func() bool { return s.Connected() })
	fc.mu.Lock()
	fc.version = 3
	fc.items["px1"] = store.Proxy{ID: "px1", Endpoint: "a:1"}
	fc.mu.Unlock()
	n.ch <- 3
	waitFor(t, time.Second, func() bool { return s.Version() == 3 })
}

// TestSyncerStartBeforeServer 验证 API 不可用时 Start 不阻塞，服务恢复后可重新连接。
func TestSyncerStartBeforeServer(t *testing.T) {
	fc := &fakeClient{
		fail:    true,
		version: 7,
		items:   map[string]store.Proxy{"px1": {ID: "px1", Endpoint: "a:1"}},
	}
	p := pool.New(pool.Config{})
	defer p.Close()
	s := New(fc, nil, p, Config{PollInterval: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := time.Now()
	s.Start(ctx)
	defer s.Close()
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Fatalf("Start blocked for %v while API unavailable", elapsed)
	}
	if s.Connected() {
		t.Fatal("should be disconnected before API recovery")
	}

	fc.setFail(false)
	s.TriggerSync()
	waitFor(t, time.Second, func() bool {
		return s.Connected() && s.Version() == 7 && len(s.Proxies()) == 1
	})
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not satisfied before timeout")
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
