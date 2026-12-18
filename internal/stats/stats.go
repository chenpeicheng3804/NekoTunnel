// Package stats 实现访问记录与域名维度统计，异步批量写出不阻塞数据面。
package stats

import (
	"sync"
	"sync/atomic"
	"time"
)

// Record 是一条访问记录。
type Record struct {
	Time       time.Time
	ClientIP   string
	ProxyID    string
	Host       string
	Protocol   string
	BytesOut   uint64
	BytesIn    uint64
	Duration   time.Duration
	Success    bool
	FailReason string
}

// DomainStat 是域名维度聚合。
type DomainStat struct {
	Requests uint64
	Failures uint64
	BytesOut uint64
	BytesIn  uint64
}

// Sink 是记录输出接口。
type Sink interface {
	Write([]Record) error
}

// Collector 收集访问记录与统计。
type Collector struct {
	// Collector 收集访问记录与统计，异步批量写出不阻塞数据面。
	//
	// Add 只做内存聚合与短时锁竞争；达到 batch 或定时触发时调用 Sink.Write。
	sink Sink

	mu       sync.Mutex
	pending  []Record
	domains  map[string]*DomainStat
	batch    int
	interval time.Duration
	stop     chan struct{}
	done     chan struct{}
	once     sync.Once

	totalRequests atomic.Uint64
	totalFailures atomic.Uint64
	activeConns   atomic.Int64
}

// New 创建 Collector。sink 为 nil 时仅内存统计。
func New(sink Sink, batch int, interval time.Duration) *Collector {
	// New 创建 Collector 并启动后台写出 goroutine。
	// batch<=0 默认 100，interval<=0 默认 5s；sink 为 nil 时仅内存统计。
	if batch <= 0 {
		batch = 100
	}
	if interval <= 0 {
		interval = 5 * time.Second
	}
	c := &Collector{
		sink: sink, batch: batch, interval: interval,
		domains: make(map[string]*DomainStat),
		pending: make([]Record, 0, batch),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	go c.loop()
	return c
}

// Add 记录一条访问，非阻塞（除短时锁竞争）。
func (c *Collector) Add(r Record) {
	// Add 记录一条访问，更新总体与域名统计；批次满时同步触发一次写出。
	if r.Time.IsZero() {
		r.Time = time.Now()
	}
	c.totalRequests.Add(1)
	if !r.Success {
		c.totalFailures.Add(1)
	}

	c.mu.Lock()
	ds, ok := c.domains[r.Host]
	if !ok {
		ds = &DomainStat{}
		c.domains[r.Host] = ds
	}
	ds.Requests++
	ds.BytesOut += r.BytesOut
	ds.BytesIn += r.BytesIn
	if !r.Success {
		ds.Failures++
	}
	full := false
	if len(c.pending) < c.batch {
		c.pending = append(c.pending, r)
		full = len(c.pending) >= c.batch
	}
	c.mu.Unlock()

	if full {
		c.flush()
	}
}

// ConnOpened / ConnClosed 更新活跃连接数。
func (c *Collector) ConnOpened() { c.activeConns.Add(1) }
func (c *Collector) ConnClosed() { c.activeConns.Add(-1) }

// Totals 返回总体计数快照。
func (c *Collector) Totals() (requests, failures uint64, active int64) {
	// Totals 返回（请求数、失败数、活跃连接数）快照。
	return c.totalRequests.Load(), c.totalFailures.Load(), c.activeConns.Load()
}

// DomainSnapshot 返回域名统计快照。
func (c *Collector) DomainSnapshot() map[string]DomainStat {
	// DomainSnapshot 返回域名维度统计的拷贝。
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]DomainStat, len(c.domains))
	for k, v := range c.domains {
		out[k] = DomainStat{
			Requests: v.Requests, Failures: v.Failures,
			BytesOut: v.BytesOut, BytesIn: v.BytesIn,
		}
	}
	return out
}

// Flush 立即写出待处理记录。
func (c *Collector) Flush() { c.flush() }

// Flush 立即写出待处理记录。

// Close 停止后台循环并做最后一次写出。
func (c *Collector) Close() {
	// Close 停止后台循环并做最后一次写出，幂等。
	c.once.Do(func() {
		close(c.stop)
		<-c.done
		c.flush()
	})
}

func (c *Collector) loop() {
	defer close(c.done)
	t := time.NewTicker(c.interval)
	defer t.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-t.C:
			c.flush()
		}
	}
}

func (c *Collector) flush() {
	if c.sink == nil {
		c.mu.Lock()
		c.pending = c.pending[:0]
		c.mu.Unlock()
		return
	}
	c.mu.Lock()
	if len(c.pending) == 0 {
		c.mu.Unlock()
		return
	}
	batch := c.pending
	c.pending = make([]Record, 0, c.batch)
	c.mu.Unlock()
	_ = c.sink.Write(batch)
}

// MemorySink 用于测试的内存 Sink。
type MemorySink struct {
	// MemorySink 用于测试的内存 Sink。
	mu      sync.Mutex
	Records []Record
}

// Write 实现 Sink。
func (s *MemorySink) Write(rs []Record) error {
	// Write 实现 Sink，把记录追加到内存切片。
	s.mu.Lock()
	s.Records = append(s.Records, rs...)
	s.mu.Unlock()
	return nil
}

// Count 返回已写记录数。
func (s *MemorySink) Count() int {
	// Count 返回已写记录数。
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.Records)
}
