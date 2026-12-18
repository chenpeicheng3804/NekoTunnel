package store

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

func newTestStore(t *testing.T) (*Store, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	s := New(client, Config{CacheTTL: 50 * time.Millisecond})
	return s, mr
}

// TestUpsertGet 验证Upsert Get 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestUpsertGet(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	p := Proxy{
		ID: "px1", NodeID: "nd1", ExportIP: "1.2.3.4",
		Endpoint: "frps.example.com:18080", Province: 440000, City: 440100,
		Protocols: []string{"http", "socks5"}, HealthScore: 95,
	}
	if err := s.Upsert(ctx, p, time.Minute); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	got, err := s.Get(ctx, "px1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Endpoint != p.Endpoint || got.City != p.City {
		t.Fatalf("got = %+v", got)
	}
}

// TestUpsertRejectsEmptyID 验证Upsert Rejects Empty ID 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestUpsertRejectsEmptyID(t *testing.T) {
	s, _ := newTestStore(t)
	if err := s.Upsert(context.Background(), Proxy{}, time.Minute); err == nil {
		t.Fatal("expected error")
	}
}

// TestListByCityAndProvince 验证List By City And Province 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestListByCityAndProvince(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	for i, p := range []Proxy{
		{ID: "px1", Endpoint: "a:1", City: 440100, Province: 440000, ExportIP: "1.1.1.1"},
		{ID: "px2", Endpoint: "b:2", City: 440100, Province: 440000, ExportIP: "2.2.2.2"},
		{ID: "px3", Endpoint: "c:3", City: 440300, Province: 440000, ExportIP: "3.3.3.3"},
	} {
		if err := s.Upsert(ctx, p, time.Minute); err != nil {
			t.Fatalf("upsert %d: %v", i, err)
		}
	}
	city, err := s.ListByCity(ctx, 440100)
	if err != nil || len(city) != 2 {
		t.Fatalf("city list = %v, err = %v", city, err)
	}
	prov, err := s.ListProvince(ctx, 440000)
	if err != nil || len(prov) != 3 {
		t.Fatalf("province list = %v, err = %v", prov, err)
	}
}

// TestCacheInvalidateOnUpsert 验证Cache Invalidate On Upsert 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestCacheInvalidateOnUpsert(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	p := Proxy{ID: "px1", Endpoint: "a:1", City: 440100}
	_ = s.Upsert(ctx, p, time.Minute)
	first, _ := s.ListByCity(ctx, 440100)
	if len(first) != 1 {
		t.Fatalf("first = %v", first)
	}
	// 缓存命中返回旧值
	p.Endpoint = "b:2"
	_ = s.Upsert(ctx, p, time.Minute)
	second, _ := s.ListByCity(ctx, 440100)
	if len(second) != 1 || second[0].Endpoint != "b:2" {
		t.Fatalf("cache not invalidated: %+v", second)
	}
}

// TestCacheExpiry 验证Cache Expiry 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestCacheExpiry(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	_ = s.Upsert(ctx, Proxy{ID: "px1", Endpoint: "a:1", City: 440100}, time.Minute)
	_, _ = s.ListByCity(ctx, 440100)
	time.Sleep(80 * time.Millisecond)
	if _, ok := s.cacheGet(KeyCity + "440100"); ok {
		t.Fatal("cache should be expired")
	}
}

// TestDelete 验证Delete 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestDelete(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	_ = s.Upsert(ctx, Proxy{ID: "px1", Endpoint: "a:1", City: 440100, ExportIP: "1.2.3.4"}, time.Minute)
	if err := s.Delete(ctx, "px1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.Get(ctx, "px1"); err == nil {
		t.Fatal("proxy should be deleted")
	}
	list, _ := s.ListByCity(ctx, 440100)
	if len(list) != 0 {
		t.Fatalf("city list after delete = %v", list)
	}
}

// TestVersionIncrements 验证Version Increments 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestVersionIncrements(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	v0, _ := s.Version(ctx)
	_ = s.Upsert(ctx, Proxy{ID: "px1", Endpoint: "a:1"}, time.Minute)
	v1, _ := s.Version(ctx)
	_ = s.Delete(ctx, "px1")
	v2, _ := s.Version(ctx)
	if v0 != 0 || v1 != 1 || v2 != 2 {
		t.Fatalf("versions = %d,%d,%d", v0, v1, v2)
	}
}

// TestListAll 验证List All 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestListAll(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	_ = s.Upsert(ctx, Proxy{ID: "px1", Endpoint: "a:1"}, time.Minute)
	_ = s.Upsert(ctx, Proxy{ID: "px2", Endpoint: "b:2"}, time.Minute)
	all, err := s.ListAll(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("all = %v, err = %v", all, err)
	}
}

// TestNotifyAndSubscribe 验证Notify And Subscribe 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestNotifyAndSubscribe(t *testing.T) {
	s, _ := newTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Subscribe(ctx)
	time.Sleep(50 * time.Millisecond)
	_ = s.Upsert(context.Background(), Proxy{ID: "px1", Endpoint: "a:1"}, time.Minute)
	select {
	case v := <-s.Changes():
		if v != 1 {
			t.Fatalf("version = %d, want 1", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no change notification")
	}
}
