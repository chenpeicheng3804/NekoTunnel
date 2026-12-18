package stats

import (
	"testing"
	"time"
)

// TestAddAndTotals 验证Add And Totals 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestAddAndTotals(t *testing.T) {
	c := New(nil, 10, time.Hour)
	defer c.Close()
	c.Add(Record{Host: "a.com", Success: true, BytesOut: 100})
	c.Add(Record{Host: "b.com", Success: false, FailReason: "timeout"})
	req, fail, _ := c.Totals()
	if req != 2 || fail != 1 {
		t.Fatalf("totals = %d/%d", req, fail)
	}
}

// TestDomainSnapshot 验证Domain Snapshot 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestDomainSnapshot(t *testing.T) {
	c := New(nil, 10, time.Hour)
	defer c.Close()
	c.Add(Record{Host: "a.com", Success: true, BytesOut: 10, BytesIn: 20})
	c.Add(Record{Host: "a.com", Success: false, BytesIn: 5})
	snap := c.DomainSnapshot()
	ds, ok := snap["a.com"]
	if !ok {
		t.Fatal("missing a.com")
	}
	if ds.Requests != 2 || ds.Failures != 1 || ds.BytesOut != 10 || ds.BytesIn != 25 {
		t.Fatalf("domain stat = %+v", ds)
	}
}

// TestBatchFlush 验证Batch Flush 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestBatchFlush(t *testing.T) {
	sink := &MemorySink{}
	c := New(sink, 2, time.Hour)
	defer c.Close()
	c.Add(Record{Host: "a.com", Success: true})
	if sink.Count() != 0 {
		t.Fatal("should not flush before batch full")
	}
	c.Add(Record{Host: "b.com", Success: true})
	if sink.Count() != 2 {
		t.Fatalf("batch flush count = %d", sink.Count())
	}
}

// TestManualFlush 验证Manual Flush 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestManualFlush(t *testing.T) {
	sink := &MemorySink{}
	c := New(sink, 100, time.Hour)
	defer c.Close()
	c.Add(Record{Host: "a.com", Success: true})
	c.Flush()
	if sink.Count() != 1 {
		t.Fatalf("flush count = %d", sink.Count())
	}
	c.Flush()
	if sink.Count() != 1 {
		t.Fatal("second flush should not duplicate")
	}
}

// TestActiveConns 验证Active Conns 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestActiveConns(t *testing.T) {
	c := New(nil, 10, time.Hour)
	defer c.Close()
	c.ConnOpened()
	c.ConnOpened()
	c.ConnClosed()
	_, _, active := c.Totals()
	if active != 1 {
		t.Fatalf("active = %d, want 1", active)
	}
}

// TestPeriodicFlush 验证Periodic Flush 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestPeriodicFlush(t *testing.T) {
	sink := &MemorySink{}
	c := New(sink, 100, 20*time.Millisecond)
	defer c.Close()
	c.Add(Record{Host: "a.com", Success: true})
	time.Sleep(60 * time.Millisecond)
	if sink.Count() != 1 {
		t.Fatalf("periodic flush count = %d", sink.Count())
	}
}
