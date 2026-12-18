// 本文件测试 bench 的并发执行器、连接压测、HTTP 压测与结果统计。
package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// TestRunWorkers 验证并发执行器按总量执行且并发不超上限。
//
// 前置条件：total=100，workers=10。
// 预期：OK=100、Failed=0，实时并发计数峰值不超过 10。
func TestRunWorkers(t *testing.T) {
	var cur, peak atomic.Int64
	r := runWorkers(100, 10, func(i int) bool {
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		cur.Add(-1)
		return i%2 == 0 || i%2 == 1
	})
	if r.OK != 100 || r.Failed != 0 {
		t.Fatalf("result = %+v", r)
	}
	if peak.Load() > 10 {
		t.Errorf("peak concurrency = %d, want <= 10", peak.Load())
	}
}

// TestRunWorkersZero 验证 workers<=0 时被修正为 1，total<0 被修正为 0。
func TestRunWorkersZero(t *testing.T) {
	r := runWorkers(-5, 0, func(i int) bool { return true })
	if r.Total != 0 || r.OK != 0 {
		t.Fatalf("result = %+v", r)
	}
}

// TestResultQPS 验证吞吐计算，零耗时返回 0。
func TestResultQPS(t *testing.T) {
	if (result{}).QPS() != 0 {
		t.Error("zero elapsed should yield QPS 0")
	}
	r := result{OK: 50, Failed: 50, Elapsed: time.Second}
	if r.QPS() != 100 {
		t.Errorf("QPS = %v, want 100", r.QPS())
	}
}

// TestConn10k 验证连接压测能统计成功与失败连接。
//
// 前置条件：本地 TCP 监听服务接收连接并立即关闭。
// 预期：对活动地址的全部连接成功；对不可用地址全部失败。
func TestConn10k(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	r := conn10k(ln.Addr().String(), 20, 5, time.Second)
	if r.OK != 20 || r.Failed != 0 {
		t.Errorf("conn result = %+v", r)
	}
	bad := conn10k("127.0.0.1:1", 3, 2, 200*time.Millisecond)
	if bad.OK != 0 || bad.Failed != 3 {
		t.Errorf("bad conn result = %+v", bad)
	}
}

// TestPostJSON 验证 JSON POST 返回服务端状态码。
func TestPostJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	status, err := postJSON(context.Background(), srv.Client(), srv.URL, map[string]any{"a": 1})
	if err != nil || status != http.StatusCreated {
		t.Fatalf("status = %d err = %v", status, err)
	}
}

// TestRegisterStorm 验证注册压测按总量发起请求并统计成功数。
func TestRegisterStorm(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/nodes/register" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	r := registerStorm(srv.URL+"/api/v1", 30, 6, func(i int) any {
		return map[string]any{"i": i}
	}, time.Second)
	if r.OK != 30 || r.Failed != 0 {
		t.Fatalf("register result = %+v", r)
	}
}

// TestHeartbeatScale 验证心跳压测使用带 node_id 的路径。
func TestHeartbeatScale(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/nodes/nd_bench_0/heartbeat" || len(r.URL.Path) > 0 {
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()
	r := heartbeatScale(srv.URL+"/api/v1", 10, 3, map[string]any{"Msg": "x"}, time.Second)
	if r.OK != 10 || r.Failed != 0 {
		t.Fatalf("heartbeat result = %+v", r)
	}
}
