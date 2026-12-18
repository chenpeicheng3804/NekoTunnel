package access

import (
	"net/http/httptest"
	"testing"
)

// TestCheckIP 验证Check IP 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestCheckIP(t *testing.T) {
	c, err := New("u", "p", Rule{
		Whitelist: []string{"10.0.0.0/8", "127.0.0.1"},
		Blacklist: []string{"10.1.0.0/16"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CheckIP("127.0.0.1"); err != nil {
		t.Fatalf("whitelisted ip rejected: %v", err)
	}
	if err := c.CheckIP("10.0.0.5"); err != nil {
		t.Fatalf("whitelisted cidr rejected: %v", err)
	}
	if err := c.CheckIP("10.1.2.3"); err == nil {
		t.Fatal("blacklisted ip accepted")
	}
	// 白名单只作免密名单，不再做准入：名单外 IP 允许接入，仅认证上区别对待。
	if err := c.CheckIP("192.168.1.1"); err != nil {
		t.Fatalf("non-whitelisted ip should be admitted: %v", err)
	}
	if !c.AuthRequired("192.168.1.1") {
		t.Fatal("non-whitelisted ip should still require auth")
	}
	if err := c.CheckIP("bad-ip"); err == nil {
		t.Fatal("invalid ip accepted")
	}
}

// TestAuthRequired 验证白名单内 IP 免认证、名单外/空名单仍需认证。
func TestAuthRequired(t *testing.T) {
	c, err := New("u", "p", Rule{Whitelist: []string{"192.0.2.0/24", "127.0.0.1"}})
	if err != nil {
		t.Fatal(err)
	}
	if c.AuthRequired("192.0.2.10") {
		t.Fatal("whitelisted CIDR should not require auth")
	}
	if c.AuthRequired("127.0.0.1") {
		t.Fatal("whitelisted IP should not require auth")
	}
	if !c.AuthRequired("192.168.1.1") {
		t.Fatal("non-whitelisted IP should require auth")
	}
	if !c.AuthRequired("bad-ip") {
		t.Fatal("invalid IP should require auth conservatively")
	}

	empty, err := New("u", "p", Rule{})
	if err != nil {
		t.Fatal(err)
	}
	if !empty.AuthRequired("10.0.0.1") {
		t.Fatal("empty whitelist should require auth for everyone")
	}

	if err := c.UpdateRule(Rule{Whitelist: []string{"192.168.0.0/16"}}); err != nil {
		t.Fatal(err)
	}
	if !c.AuthRequired("10.0.0.1") {
		t.Fatal("old whitelist IP should now require auth after hot update")
	}
	if c.AuthRequired("192.168.1.1") {
		t.Fatal("new whitelist IP should be exempt after hot update")
	}
}

// TestRuleHotUpdate 验证白名单热更新后免密判定即时生效且 Rules 返回最新快照。
//
// 白名单只控制免密，不做准入：名单内外 IP 均允许接入，变化体现在 AuthRequired。
func TestRuleHotUpdate(t *testing.T) {
	c, err := New("", "", Rule{Whitelist: []string{"10.0.0.1"}, Bypass: []string{"localhost"}})
	if err != nil {
		t.Fatal(err)
	}
	if c.AuthRequired("10.0.0.2") == false {
		t.Fatal("10.0.0.2 should require auth before update")
	}
	updated := Rule{Whitelist: []string{"10.0.0.2"}, Bypass: []string{".example.com"}}
	if err := c.UpdateRule(updated); err != nil {
		t.Fatal(err)
	}
	if c.AuthRequired("10.0.0.2") {
		t.Fatal("10.0.0.2 should be auth-exempt after update")
	}
	if !c.AuthRequired("10.0.0.1") {
		t.Fatal("10.0.0.1 should require auth after update")
	}
	if err := c.CheckIP("10.0.0.1"); err != nil {
		t.Fatalf("10.0.0.1 should still be admitted (whitelist is not admission): %v", err)
	}
	r := c.Rules()
	if len(r.Whitelist) != 1 || r.Whitelist[0] != "10.0.0.2" {
		t.Fatalf("rules = %+v", r)
	}
	if len(r.Bypass) != 1 || r.Bypass[0] != ".example.com" {
		t.Fatalf("bypass rules = %+v", r.Bypass)
	}
	if !c.ShouldBypass("edge.example.com") {
		t.Fatal("bypass suffix should match after update")
	}
}

// TestBlacklistPriority 验证Blacklist Priority 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestBlacklistPriority(t *testing.T) {
	c, _ := New("", "", Rule{
		Whitelist: []string{"10.0.0.0/8"},
		Blacklist: []string{"10.0.0.1"},
	})
	if err := c.CheckIP("10.0.0.1"); err == nil {
		t.Fatal("blacklist should override whitelist")
	}
}

// TestNoWhitelistAllowsAll 验证No Whitelist Allows All 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestNoWhitelistAllowsAll(t *testing.T) {
	c, _ := New("", "", Rule{Blacklist: []string{"1.2.3.4"}})
	if err := c.CheckIP("8.8.8.8"); err != nil {
		t.Fatalf("should allow: %v", err)
	}
	if err := c.CheckIP("1.2.3.4"); err == nil {
		t.Fatal("blacklist failed")
	}
}

// TestShouldBypass 验证Should Bypass 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestShouldBypass(t *testing.T) {
	c, _ := New("", "", Rule{Bypass: []string{"localhost", ".example.com"}})
	if !c.ShouldBypass("localhost") {
		t.Fatal("localhost should bypass")
	}
	if !c.ShouldBypass("api.example.com") {
		t.Fatal("subdomain should bypass")
	}
	if !c.ShouldBypass("example.com") {
		t.Fatal("root domain should bypass")
	}
	if c.ShouldBypass("other.org") {
		t.Fatal("unexpected bypass")
	}
}

// TestCheckCredentials 验证Check Credentials 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestCheckCredentials(t *testing.T) {
	c, _ := New("user", "pass", Rule{})
	if !c.CheckCredentials("user", "pass") {
		t.Fatal("valid credentials rejected")
	}
	if c.CheckCredentials("user", "wrong") {
		t.Fatal("wrong password accepted")
	}
	if c.CheckCredentials("bad", "pass") {
		t.Fatal("wrong user accepted")
	}

	noAuth, _ := New("", "", Rule{})
	if !noAuth.CheckCredentials("any", "any") {
		t.Fatal("no-auth should accept all")
	}
}

// TestCheckBasicAuth 验证Check Basic Auth 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestCheckBasicAuth(t *testing.T) {
	c, _ := New("user", "pass", Rule{})
	r := httptest.NewRequest("GET", "/", nil)
	r.SetBasicAuth("user", "pass")
	if !c.CheckBasicAuth(r) {
		t.Fatal("basic auth failed")
	}
	r2 := httptest.NewRequest("GET", "/", nil)
	if c.CheckBasicAuth(r2) {
		t.Fatal("missing auth should fail")
	}
}

// TestInvalidRules 验证Invalid Rules 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestInvalidRules(t *testing.T) {
	if _, err := New("", "", Rule{Whitelist: []string{"bad"}}); err == nil {
		t.Fatal("invalid whitelist should fail")
	}
	if _, err := New("", "", Rule{Blacklist: []string{"1.2.3.4/99"}}); err == nil {
		t.Fatal("invalid cidr should fail")
	}
}

// TestUpdateRule 验证Update Rule 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestUpdateRule(t *testing.T) {
	c, _ := New("", "", Rule{})
	if err := c.CheckIP("1.2.3.4"); err != nil {
		t.Fatal("initially allowed")
	}
	if err := c.UpdateRule(Rule{Blacklist: []string{"1.2.3.4"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.CheckIP("1.2.3.4"); err == nil {
		t.Fatal("updated blacklist not effective")
	}
}
