package tunnelconfigstore

import (
	"context"
	"testing"
	"time"

	"nekotunnel/internal/store"
	"nekotunnel/internal/tunnelconfig"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

// TestLoadSaveRoundTrip 验证配置写入 Redis 后可读回，且凭证以真实值持久化。
func TestLoadSaveRoundTrip(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	st := New(rc, "", "")
	ctx := context.Background()

	if _, ok, err := st.Load(ctx); err != nil || ok {
		t.Fatalf("empty load: ok=%v err=%v", ok, err)
	}
	cfg := tunnelconfig.Default("http://api", "user", "secret")
	cfg.SelectionMode = tunnelconfig.ModeLoadBalance
	cfg.MaxConcurrent = 32
	if err := st.Save(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	got, ok, err := st.Load(ctx)
	if err != nil || !ok {
		t.Fatalf("load: ok=%v err=%v", ok, err)
	}
	if got.SelectionMode != tunnelconfig.ModeLoadBalance || got.MaxConcurrent != 32 || got.ProxyPassword != "secret" {
		t.Fatalf("loaded config = %+v", got)
	}
	if mr.TTL(store.KeyProxyConfig) != 0 {
		t.Fatalf("config key should have no TTL, got %v", mr.TTL(store.KeyProxyConfig))
	}
}

// TestWatchReload 验证配置变更广播后 Watch 回调能加载最新配置。
func TestWatchReload(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	st := New(rc, "", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := tunnelconfig.Default("http://api", "u", "p")
	if err := st.Save(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	updated := make(chan tunnelconfig.Config, 1)
	go st.Watch(ctx, time.Hour, func(c tunnelconfig.Config) { updated <- c })
	// 给订阅建立一点时间。
	time.Sleep(50 * time.Millisecond)

	cfg.MaxConcurrent = 64
	if err := st.Save(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-updated:
		if got.MaxConcurrent != 64 {
			t.Fatalf("watched config = %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch callback not fired")
	}
}
