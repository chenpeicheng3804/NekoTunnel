// Package main 实现 NekoTunnel 压测工具 bench。
//
// 三个子命令对应三类压测场景（见 docs/12-项目目录.md）：
//   - conn10k：向代理入口发起 1 万并发连接，检验监听与中继承载能力；
//   - register：并发注册风暴，检验服务端注册与全局端口池的原子性与幂等；
//   - heartbeat：模拟大量节点心跳，检验续期与时间轮的规模开销。
//
// 工具只依赖标准库，单独 `go run ./deploy/bench <子命令>` 运行，
// 不参与运行时服务的构建；命令行参数用于指定目标地址、并发度与总量。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// result 汇总一次压测的结果，用于终端输出与断言。
//
// Total 为计划发起的总次数，OK/Failed 为成功与失败计数，
// Elapsed 为实际耗时，由调用方在压测结束后计算吞吐。
type result struct {
	Total   int
	OK      int64
	Failed  int64
	Elapsed time.Duration
}

// QPS 返回每秒请求数；耗时为 0 时返回 0，避免除零。
func (r result) QPS() float64 {
	if r.Elapsed <= 0 {
		return 0
	}
	return float64(r.OK+r.Failed) / r.Elapsed.Seconds()
}

// report 打印压测结果到标准输出。
func report(name string, r result) {
	fmt.Printf("[%s] total=%d ok=%d failed=%d elapsed=%s qps=%.1f\n",
		name, r.Total, r.OK, r.Failed, r.Elapsed, r.QPS())
}

// runWorkers 以固定并发度执行 total 个任务。
//
// 参数 task 接收任务序号 i（0..total-1）并返回是否成功。
// 并发度 workers<=0 时修正为 1；用带缓冲 channel 做信号量，
// 保证任意时刻最多 workers 个 goroutine 在跑，避免无节制创建协程压垮压测机。
func runWorkers(total, workers int, task func(i int) bool) result {
	if workers <= 0 {
		workers = 1
	}
	if total < 0 {
		total = 0
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	var ok, failed atomic.Int64
	start := time.Now()
	for i := 0; i < total; i++ {
		sem <- struct{}{}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			defer func() { <-sem }()
			if task(idx) {
				ok.Add(1)
			} else {
				failed.Add(1)
			}
		}(i)
	}
	wg.Wait()
	return result{Total: total, OK: ok.Load(), Failed: failed.Load(), Elapsed: time.Since(start)}
}

// conn10k 对 addr 发起 total 次 TCP 连接并立即关闭，检验代理监听与 accept 能力。
//
// 注意：本压测只建立连接不走完整代理握手，用于隔离测试 accept 路径的吞吐上限；
// 完整代理链路压测应配合业务请求工具经代理地址进行。
func conn10k(addr string, total, workers int, timeout time.Duration) result {
	return runWorkers(total, workers, func(i int) bool {
		conn, err := net.DialTimeout("tcp", addr, timeout)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	})
}

// postJSON 发送 JSON POST 并返回响应状态码，供注册/心跳压测复用。
func postJSON(ctx context.Context, client *http.Client, url string, body any) (int, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// registerStorm 并发向 baseURL 发起注册请求，检验注册与端口池的压力承载能力。
//
// 参数 baseURL 为 API 基址且已含 /api/v1（与 sync.HTTPClient 约定一致），
// 本函数只在其后拼接资源路径。makeBody 为每个任务序号生成请求体
// （通常是用服务公钥加密的 SM2 信封），每个请求带唯一 export_ip 模拟不同出口。
func registerStorm(baseURL string, total, workers int, makeBody func(i int) any, timeout time.Duration) result {
	client := &http.Client{Timeout: timeout}
	url := strings.TrimRight(baseURL, "/") + "/nodes/register"
	return runWorkers(total, workers, func(i int) bool {
		status, err := postJSON(context.Background(), client, url, makeBody(i))
		return err == nil && status >= 200 && status < 300
	})
}

// heartbeatScale 模拟 nodes 个节点按 interval 间隔发送 total 轮心跳。
//
// 每个节点用独立 node_id 路径，验证心跳续期在时间轮下的规模开销。
func heartbeatScale(baseURL string, nodes, workers int, body any, timeout time.Duration) result {
	client := &http.Client{Timeout: timeout}
	root := strings.TrimRight(baseURL, "/")
	return runWorkers(nodes, workers, func(i int) bool {
		nodeID := "nd_bench_" + strconv.Itoa(i)
		url := fmt.Sprintf("%s/nodes/%s/heartbeat", root, nodeID)
		status, err := postJSON(context.Background(), client, url, body)
		return err == nil && status >= 200 && status < 300
	})
}

// main 解析子命令与参数，执行对应压测并输出结果。
func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: bench <conn10k|register|heartbeat> [flags]")
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:1080", "目标地址 host:port")
	baseURL := fs.String("url", "http://127.0.0.1:8080/api/v1", "API 基址")
	total := fs.Int("total", 10000, "总请求/连接数")
	workers := fs.Int("workers", 200, "并发度")
	timeout := fs.Duration("timeout", 5*time.Second, "单次超时")
	_ = fs.Parse(os.Args[2:])

	var r result
	switch cmd {
	case "conn10k":
		r = conn10k(*addr, *total, *workers, *timeout)
	case "register":
		r = registerStorm(*baseURL, *total, *workers, func(i int) any {
			return map[string]any{
				"export_ip": fmt.Sprintf("10.%d.%d.%d", (i>>16)&0xff, (i>>8)&0xff, i&0xff),
				"Msg":       "bench",
			}
		}, *timeout)
	case "heartbeat":
		r = heartbeatScale(*baseURL, *total, *workers, map[string]any{"Msg": "bench"}, *timeout)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", cmd)
		os.Exit(2)
	}
	report(cmd, r)
}
