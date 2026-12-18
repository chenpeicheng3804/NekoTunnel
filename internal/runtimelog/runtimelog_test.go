package runtimelog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestAccessLogFormat 验证访问日志落盘且格式与样例一致。
//
// 前置条件：创建 Logger 并写入一条成功访问记录。
// 预期：access.log 含 [成功]、客户端/上游/目标/方法/耗时/状态各字段。
func TestAccessLogFormat(t *testing.T) {
	dir := t.TempDir()
	l, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	l.Access(AccessRecord{
		ClientIP: "192.0.2.10", Upstream: "http://198.51.100.20:18000",
		Target: "edge.microsoft.com:443", Method: "CONNECT",
		Duration: 320 * time.Millisecond, Status: 200, Success: true,
	})
	l.Close()
	got := readAll(t, filepath.Join(dir, "access.log"))
	for _, want := range []string{"[成功]", "客户端 192.0.2.10", "上游 http://198.51.100.20:18000", "目标 edge.microsoft.com:443", "320ms", "状态 200", "INFO"} {
		if !strings.Contains(got, want) {
			t.Errorf("access.log missing %q:\n%s", want, got)
		}
	}
}

// TestAccessLogFailure 验证失败访问日志为 WARNING [失败] 且带原因。
func TestAccessLogFailure(t *testing.T) {
	dir := t.TempDir()
	l, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	l.Access(AccessRecord{
		ClientIP: "192.0.2.10", Target: "edge.microsoft.com:443",
		Duration: 100 * time.Millisecond, Success: false,
		Reason: "connect failed 203.0.113.10:12061",
	})
	l.Close()
	got := readAll(t, filepath.Join(dir, "access.log"))
	for _, want := range []string{"WARNING", "[失败]", "原因 connect failed 203.0.113.10:12061", "状态 -"} {
		if !strings.Contains(got, want) {
			t.Errorf("access.log missing %q:\n%s", want, got)
		}
	}
}

// TestThreeCategoriesSeparateFiles 验证三类日志分别落到独立文件。
func TestThreeCategoriesSeparateFiles(t *testing.T) {
	dir := t.TempDir()
	l, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	l.Access(AccessRecord{ClientIP: "1.1.1.1", Success: true})
	l.Proxy(ProxyEvent{Level: "INFO", Message: "[出口选择] 选中出口 e1"})
	l.Register(RegisterEvent{NodeID: "nd1", Event: "注册", Detail: "remote=18000", Success: true})
	l.Close()
	if got := readAll(t, filepath.Join(dir, "proxy.log")); !strings.Contains(got, "[出口选择] 选中出口 e1") {
		t.Errorf("proxy.log = %q", got)
	}
	if got := readAll(t, filepath.Join(dir, "register.log")); !strings.Contains(got, "节点 nd1 注册") || !strings.Contains(got, "[成功]") {
		t.Errorf("register.log = %q", got)
	}
}

// TestNilLogger 验证 nil Logger 调用不 panic（便于埋点处省去判空）。
func TestNilLogger(t *testing.T) {
	var l *Logger
	l.Access(AccessRecord{})
	l.Proxy(ProxyEvent{})
	l.Register(RegisterEvent{})
	l.Close()
	if l.Dropped(CategoryAccess) != 0 {
		t.Fatal("nil logger dropped should be 0")
	}
}

// readAll 读取文件全部内容；文件不存在时返回空串。
func readAll(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

// TestQueryLogs 验证面板日志查询：按类别/级别/关键词过滤、排序与条数上限。
func TestQueryLogs(t *testing.T) {
	dir := t.TempDir()
	l, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	l.Access(AccessRecord{ClientIP: "1.1.1.1", Target: "a.com:443", Success: true})
	l.Proxy(ProxyEvent{Level: "ERROR", Message: "[出口失败] dial refused"})
	l.Register(RegisterEvent{NodeID: "nd1", Event: "注册", Success: true})
	l.Close()

	all := l.Query(LogQuery{})
	if len(all) != 3 {
		t.Fatalf("all = %d entries: %+v", len(all), all)
	}
	for i := 1; i < len(all); i++ {
		if all[i-1].Time > all[i].Time {
			t.Fatalf("entries not sorted by time: %+v", all)
		}
	}
	if got := l.Query(LogQuery{Category: CategoryProxy}); len(got) != 1 || got[0].Category != CategoryProxy {
		t.Fatalf("category filter = %+v", got)
	}
	if got := l.Query(LogQuery{Level: "error"}); len(got) != 1 || got[0].Level != "ERROR" {
		t.Fatalf("level filter = %+v", got)
	}
	if got := l.Query(LogQuery{Keyword: "refused"}); len(got) != 1 || !strings.Contains(got[0].Message, "refused") {
		t.Fatalf("keyword filter = %+v", got)
	}
	if got := l.Query(LogQuery{Limit: 2}); len(got) != 2 {
		t.Fatalf("limit = %d entries", len(got))
	}
	// 非法类别走白名单拒绝，避免文件名被拼接成任意路径。
	if got := l.Query(LogQuery{Category: "../../etc/passwd"}); len(got) != 0 {
		t.Fatalf("invalid category = %+v", got)
	}
}

// TestQueryNilLogger 验证 nil Logger 查询返回空列表而非 panic。
func TestQueryNilLogger(t *testing.T) {
	var l *Logger
	if got := l.Query(LogQuery{}); got == nil || len(got) != 0 {
		t.Fatalf("nil query = %+v", got)
	}
}

// TestCountsAndSpecialLevels 验证分类计数，以及 IMPORTANT/CRITICAL 两个面板档位的映射。
func TestCountsAndSpecialLevels(t *testing.T) {
	dir := t.TempDir()
	l, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	l.Access(AccessRecord{ClientIP: "1.1.1.1", Success: true})            // INFO
	l.Proxy(ProxyEvent{Level: "WARNING", Message: "[出口失败] dial refused"}) // WARNING
	l.Proxy(ProxyEvent{Level: "ERROR", Message: "[致命] tunnel broken"})    // ERROR
	l.Register(RegisterEvent{NodeID: "nd1", Event: "注销", Success: false}) // WARNING
	l.Close()

	counts := l.Counts()
	if counts[CategoryAccess] != 1 || counts[CategoryProxy] != 2 || counts[CategoryRegister] != 1 {
		t.Fatalf("counts = %+v", counts)
	}
	if got := l.Query(LogQuery{Level: "IMPORTANT"}); len(got) != 3 {
		t.Fatalf("important = %d entries: %+v", len(got), got)
	}
	crit := l.Query(LogQuery{Level: "CRITICAL"})
	if len(crit) != 1 || crit[0].Level != "ERROR" {
		t.Fatalf("critical = %+v", crit)
	}
}
