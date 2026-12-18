package exitstate

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

// TestLoadSet 验证禁用集合的读写：新增、查询与移除。
func TestLoadSet(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	st := New(rc, "", "")
	ctx := context.Background()

	ids, err := st.Load(ctx)
	if err != nil || len(ids) != 0 {
		t.Fatalf("empty load = %v, %v", ids, err)
	}
	for _, id := range []string{"nd1", "nd2"} {
		if err := st.Set(ctx, id, true); err != nil {
			t.Fatal(err)
		}
	}
	ids, err = st.Load(ctx)
	if err != nil || len(ids) != 2 {
		t.Fatalf("loaded = %v, %v", ids, err)
	}
	if err := st.Set(ctx, "nd1", false); err != nil {
		t.Fatal(err)
	}
	ids, err = st.Load(ctx)
	if err != nil || len(ids) != 1 || ids[0] != "nd2" {
		t.Fatalf("after enable = %v, %v", ids, err)
	}
}

// TestWatchReload 验证广播后 Watch 回调收到最新的禁用集合。
func TestWatchReload(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	defer rc.Close()
	st := New(rc, "", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	changed := make(chan []string, 1)
	go st.Watch(ctx, time.Hour, func(ids []string) { changed <- ids })
	// 等待订阅建立。
	time.Sleep(50 * time.Millisecond)
	if err := st.Set(ctx, "nd9", true); err != nil {
		t.Fatal(err)
	}
	select {
	case ids := <-changed:
		if len(ids) != 1 || ids[0] != "nd9" {
			t.Fatalf("watched ids = %v", ids)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch callback not fired")
	}
}
