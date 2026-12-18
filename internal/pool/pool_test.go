package pool

import (
	"testing"
	"time"

	"nekotunnel/internal/config"
	"nekotunnel/internal/tunnelconfig"
)

func testExit(id string) Exit {
	return Exit{ID: id, Endpoint: "frp:" + id, Protocols: []string{"http", "socks5"}}
}

// TestAddAndGet 验证Add And Get 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestAddAndGet(t *testing.T) {
	p := New(Config{})
	defer p.Close()
	if err := p.Add(testExit("a")); err != nil {
		t.Fatal(err)
	}
	got, err := p.Get()
	if err != nil || got.ID != "a" {
		t.Fatalf("get = %+v, %v", got, err)
	}
}

// TestAddRequiresFields 验证Add Requires Fields 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestAddRequiresFields(t *testing.T) {
	p := New(Config{})
	defer p.Close()
	if err := p.Add(Exit{}); err == nil {
		t.Fatal("expected error")
	}
}

// TestGetEmpty 验证Get Empty 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestGetEmpty(t *testing.T) {
	p := New(Config{})
	defer p.Close()
	if _, err := p.Get(); err == nil {
		t.Fatal("expected error")
	}
}

// TestRemove 验证Remove 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestRemove(t *testing.T) {
	p := New(Config{})
	defer p.Close()
	_ = p.Add(testExit("a"))
	p.Remove("a")
	if _, err := p.Get(); err == nil {
		t.Fatal("removed exit still available")
	}
}

// TestReleaseRequeues 验证就绪队列为空时仍可回扫取到可用出口，Release 后同样可继续取用。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestReleaseRequeues(t *testing.T) {
	p := New(Config{})
	defer p.Close()
	_ = p.Add(testExit("a"))
	e, _ := p.Get()
	e2, err := p.Get()
	if err != nil || e2.ID != e.ID {
		t.Fatalf("get after ready token consumed = %+v, %v", e2, err)
	}
	p.Release(e.ID)
	if _, err := p.Get(); err != nil {
		t.Fatalf("should be available after release: %v", err)
	}
}

// TestScoreAdjust 验证Score Adjust 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestScoreAdjust(t *testing.T) {
	p := New(Config{})
	defer p.Close()
	_ = p.Add(testExit("a"))
	if p.Score("a") != 100 {
		t.Fatalf("initial score = %d", p.Score("a"))
	}
	p.Report("a", false, 10*time.Millisecond)
	if p.Score("a") != 90 {
		t.Fatalf("score after fail = %d", p.Score("a"))
	}
	p.Report("a", true, 10*time.Millisecond)
	if p.Score("a") != 91 {
		t.Fatalf("score after success = %d", p.Score("a"))
	}
}

// TestFailureDisablesExit 验证Failure Disables Exit 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestFailureDisablesExit(t *testing.T) {
	p := New(Config{ExpandThreshold: 0.5, Cooldown: 100 * time.Millisecond})
	defer p.Close()
	_ = p.Add(testExit("a"))
	p.Report("a", false, time.Millisecond)
	p.Report("a", false, time.Millisecond)
	p.Report("a", true, time.Millisecond)
	// 成功后会恢复可用，这是预期行为
	if !p.Enabled("a") {
		t.Fatal("exit should recover after success")
	}
	p.Report("a", false, time.Millisecond)
	p.Report("a", false, time.Millisecond)
	if p.Enabled("a") {
		t.Fatal("exit should be disabled after consecutive failures")
	}
	if _, err := p.Get(); err == nil {
		t.Fatal("disabled exit should not be returned")
	}
	p.Recover("a")
	if !p.Enabled("a") {
		t.Fatal("exit should be recovered")
	}
}

// TestCooldownExpiry 验证Cooldown Expiry 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestCooldownExpiry(t *testing.T) {
	p := New(Config{ExpandThreshold: 0.5, Cooldown: 50 * time.Millisecond})
	defer p.Close()
	_ = p.Add(testExit("a"))
	p.Report("a", false, time.Millisecond)
	p.Report("a", false, time.Millisecond)
	if p.Enabled("a") {
		t.Fatal("should be disabled")
	}
	time.Sleep(80 * time.Millisecond)
	if !p.Enabled("a") {
		t.Fatal("should be enabled after cooldown")
	}
}

// TestNeedExpand 验证Need Expand 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestNeedExpand(t *testing.T) {
	p := New(Config{MinReady: 2})
	defer p.Close()
	if !p.NeedExpand() {
		t.Fatal("empty pool should need expand")
	}
	_ = p.Add(testExit("a"))
	if !p.NeedExpand() {
		t.Fatal("one exit with minReady=2 should still need expand")
	}
	_ = p.Add(testExit("b"))
	if p.NeedExpand() {
		t.Fatal("two exits should meet min ready 2")
	}
}

// TestList 验证List 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestList(t *testing.T) {
	p := New(Config{})
	defer p.Close()
	_ = p.Add(testExit("b"))
	_ = p.Add(testExit("a"))
	list := p.List()
	if len(list) != 2 || list[0].ID != "a" || list[1].ID != "b" {
		t.Fatalf("list = %+v", list)
	}
}

// TestWeightedSelect 验证Weighted Select 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestWeightedSelect(t *testing.T) {
	p := New(Config{})
	defer p.Close()
	_ = p.Add(testExit("a"))
	_ = p.Add(testExit("b"))
	got, err := p.WeightedSelect()
	if err != nil || (got.ID != "a" && got.ID != "b") {
		t.Fatalf("select = %+v, %v", got, err)
	}
}

// TestScoreBounds 验证Score Bounds 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestScoreBounds(t *testing.T) {
	p := New(Config{})
	defer p.Close()
	_ = p.Add(testExit("a"))
	for i := 0; i < 20; i++ {
		p.Report("a", true, time.Millisecond)
	}
	if p.Score("a") > 100 {
		t.Fatalf("score = %d", p.Score("a"))
	}
	for i := 0; i < 20; i++ {
		p.Report("a", false, time.Millisecond)
	}
	if p.Score("a") < 0 {
		t.Fatalf("score = %d", p.Score("a"))
	}
}

// TestRuntimeConfigLoadBalanceAndPerExitLimit 验证加权模式与单出口并发上限生效。
func TestRuntimeConfigLoadBalanceAndPerExitLimit(t *testing.T) {
	p := New(Config{})
	defer p.Close()
	if err := p.Add(testExit("a")); err != nil {
		t.Fatal(err)
	}
	store := tunnelconfig.New(tunnelconfig.Default("", "", ""))
	cfg := store.Get()
	cfg.SelectionMode = tunnelconfig.ModeLoadBalance
	cfg.MaxConcurrentPerExit = 1
	if err := store.Update(cfg); err != nil {
		t.Fatal(err)
	}
	p.SetRuntimeConfig(store)

	e, err := p.Get()
	if err != nil || e.ID != "a" {
		t.Fatalf("get = %+v, %v", e, err)
	}
	if _, err := p.Get(); err == nil {
		t.Fatal("second get should be rejected by per-exit limit")
	}
	p.Release("a")
	if _, err := p.Get(); err != nil {
		t.Fatalf("get after release: %v", err)
	}
}

// TestRuntimeConfigExitWait 验证无出口时按配置等待。
func TestRuntimeConfigExitWait(t *testing.T) {
	p := New(Config{})
	defer p.Close()
	store := tunnelconfig.New(tunnelconfig.Default("", "", ""))
	cfg := store.Get()
	cfg.ExitWaitTimeout = config.Duration(40 * time.Millisecond)
	if err := store.Update(cfg); err != nil {
		t.Fatal(err)
	}
	p.SetRuntimeConfig(store)
	start := time.Now()
	if _, err := p.Get(); err == nil {
		t.Fatal("empty pool should return error")
	}
	if elapsed := time.Since(start); elapsed < 30*time.Millisecond {
		t.Fatalf("waited only %v", elapsed)
	}
}

// TestRuntimeConfigExitLifetime 验证按次数与时间寿命判定，并在到期后重置计数。
func TestRuntimeConfigExitLifetime(t *testing.T) {
	p := New(Config{})
	defer p.Close()
	if err := p.Add(testExit("a")); err != nil {
		t.Fatal(err)
	}
	st := p.exits["a"]
	cfg := tunnelconfig.Default("", "", "")

	cfg.ExitRequestLimit = 1
	st.used.Store(1)
	if !p.lifetimeExpired(st, cfg) {
		t.Fatal("request limit reached should expire")
	}
	if st.used.Load() != 0 {
		t.Fatal("counter should reset after expiry")
	}
	if p.lifetimeExpired(st, cfg) {
		t.Fatal("reset state should not expire again")
	}

	cfg.ExitRequestLimit = 0
	cfg.ExitLifetime = config.Duration(time.Second)
	st.assignedAt.Store(time.Now().Add(-2 * time.Second).UnixNano())
	if !p.lifetimeExpired(st, cfg) {
		t.Fatal("time lifetime should expire")
	}
}

// TestManualEnableDisable 验证面板手动启停：禁用后不被选中，恢复后重新可用。
func TestManualEnableDisable(t *testing.T) {
	p := New(Config{})
	defer p.Close()
	if err := p.Add(testExit("a")); err != nil {
		t.Fatal(err)
	}
	if !p.Enabled("a") {
		t.Fatal("new exit should be enabled")
	}
	if err := p.SetEnabled("a", false); err != nil {
		t.Fatal(err)
	}
	if p.Enabled("a") {
		t.Fatal("exit should be disabled")
	}
	if _, err := p.Get(); err == nil {
		t.Fatal("disabled exit should not be selected")
	}
	// 模拟从 Redis 恢复禁用集合。
	p.ApplyDisabled([]string{"a"})
	if p.Enabled("a") {
		t.Fatal("exit should stay disabled after apply")
	}
	// 自动冷却到期也不得悄悄恢复手动禁用。
	if st := p.exits["a"]; st != nil {
		st.cooldownEnd.Store(time.Now().Add(-time.Second).UnixNano())
	}
	if p.Enabled("a") {
		t.Fatal("cooldown recovery must not override manual disable")
	}
	// 模拟广播空集合：恢复启用。
	p.ApplyDisabled([]string{})
	if !p.Enabled("a") {
		t.Fatal("exit should be re-enabled")
	}
	if _, err := p.Get(); err != nil {
		t.Fatalf("re-enabled exit should be selectable: %v", err)
	}
	if err := p.SetEnabled("missing", false); err == nil {
		t.Fatal("unknown exit should fail")
	}
}

// TestGetWhenReadyQueueEmpty 验证就绪队列令牌丢失或过期时，轮询模式回扫全量出口，
// 不把仍有可用出口的状态误报为 no available exit（HTTP CONNECT 曾因此 502）。
func TestGetWhenReadyQueueEmpty(t *testing.T) {
	p := New(Config{})
	defer p.Close()
	if err := p.Add(testExit("a")); err != nil {
		t.Fatal(err)
	}
	// 模拟令牌被取走后未归还：仅靠队列会误判为无可用出口。
	<-p.ready
	got, err := p.Get()
	if err != nil || got.ID != "a" {
		t.Fatalf("get with empty ready queue = %+v, %v", got, err)
	}
	p.Release(got.ID)
}
