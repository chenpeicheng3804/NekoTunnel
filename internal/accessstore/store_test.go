package accessstore

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"

	"nekotunnel/internal/access"
)

// TestSaveLoadRoundTrip 验证规则写入 Redis 后可读回，且无 TTL（重启不丢失）。
//
// 前置条件：用 miniredis 构造 Store。
// 预期：Load 返回与 Save 相同的规则；FastForward 很久后规则仍在。
func TestSaveLoadRoundTrip(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	s := New(rc, "", "")
	ctx := context.Background()

	if _, ok, err := s.Load(ctx); err != nil || ok {
		t.Fatalf("initial load ok=%v err=%v", ok, err)
	}
	rule := access.Rule{
		Whitelist: []string{"10.0.0.0/8"}, Blacklist: []string{"10.1.0.0/16"}, Bypass: []string{".example.com"},
	}
	if err := s.Save(ctx, rule); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.Load(ctx)
	if err != nil || !ok {
		t.Fatalf("load ok=%v err=%v", ok, err)
	}
	if !equalSlice(got.Whitelist, rule.Whitelist) || !equalSlice(got.Blacklist, rule.Blacklist) || !equalSlice(got.Bypass, rule.Bypass) {
		t.Fatalf("loaded rule = %+v, want %+v", got, rule)
	}
	// 规则无 TTL：快进 30 天后仍存在。
	mr.FastForward(30 * 24 * time.Hour)
	if _, ok, err := s.Load(ctx); err != nil || !ok {
		t.Fatalf("rule should persist after long time: ok=%v err=%v", ok, err)
	}
}

// TestWatchAppliesSavedRule 验证 Watch 订阅到变更通知后回调应用新规则。
//
// 前置条件：启动 Watch 协程，随后 Save 一条新规则。
// 预期：onRule 在超时前被调用并收到新规则。
func TestWatchAppliesSavedRule(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	s := New(rc, "", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	applied := make(chan access.Rule, 4)
	go s.Watch(ctx, time.Hour, func(r access.Rule) { applied <- r })
	// 给订阅建立一点时间。
	time.Sleep(50 * time.Millisecond)

	rule := access.Rule{Whitelist: []string{"192.168.1.10"}}
	if err := s.Save(ctx, rule); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-applied:
		if !equalSlice(got.Whitelist, rule.Whitelist) {
			t.Fatalf("applied whitelist = %v", got.Whitelist)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch did not apply saved rule")
	}
}

// equalSlice 比较两个字符串切片是否相等（顺序敏感）。
func equalSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
