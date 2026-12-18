package tunnelconfig

import (
	"testing"
	"time"

	"nekotunnel/internal/config"
)

// TestValidate 验证轮换模式与并发/检测参数的取值约束。
func TestValidate(t *testing.T) {
	c := Default("http://api", "u", "p")
	if err := c.Validate(); err != nil {
		t.Fatalf("default config invalid: %v", err)
	}
	c.SelectionMode = "random"
	if err := c.Validate(); err == nil {
		t.Fatal("invalid selection_mode should fail")
	}
	c = Default("", "", "")
	c.CheckConcurrency = 0
	if err := c.Validate(); err == nil {
		t.Fatal("check_concurrency=0 should fail")
	}
	c = Default("", "", "")
	c.MaxConcurrent = -1
	if err := c.Validate(); err == nil {
		t.Fatal("negative concurrency should be rejected")
	}
}

// TestStorePanelRoundTrip 验证面板回写时凭证占位串保留原值，其余字段热更新。
func TestStorePanelRoundTrip(t *testing.T) {
	s := New(Default("http://api", "user", "secret"))
	view := s.GetForPanel()
	if view.ProxyPassword != masked {
		t.Fatalf("masked password = %q", view.ProxyPassword)
	}
	view.SelectionMode = ModeLoadBalance
	view.ExitLifetime = config.Duration(30 * 1e9)
	if err := s.UpdateFromPanel(view); err != nil {
		t.Fatal(err)
	}
	got := s.Get()
	if got.SelectionMode != ModeLoadBalance || got.ProxyPassword != "secret" {
		t.Fatalf("updated config = %+v", got)
	}
	if got.ExitLifetime != config.Duration(30*time.Second) {
		t.Fatalf("lifetime = %v", time.Duration(got.ExitLifetime))
	}
	// 显式改密码应生效。
	view.ProxyPassword = "newpass"
	if err := s.UpdateFromPanel(view); err != nil {
		t.Fatal(err)
	}
	if s.Get().ProxyPassword != "newpass" {
		t.Fatal("explicit password not applied")
	}
}
