// 本文件测试 neko-client 多平台交叉编译能力：平台解析、产物命名、
// 去重覆盖与环境变量注入。
package main

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestParsePlatform 验证 GOOS/GOARCH 解析与产物后缀生成。
//
// 输入：linux/amd64、windows/arm64、darwin/arm64 及若干非法串。
// 预期：合法串被拆分且 Windows 目标带 .exe；非法串返回错误。
func TestParsePlatform(t *testing.T) {
	cases := []struct {
		in     string
		goos   string
		arch   string
		suffix string
		bad    bool
	}{
		{"linux/amd64", "linux", "amd64", "linux-amd64", false},
		{"linux/arm64", "linux", "arm64", "linux-arm64", false},
		{"windows/amd64", "windows", "amd64", "windows-amd64.exe", false},
		{"darwin/arm64", "darwin", "arm64", "darwin-arm64", false},
		{"linux", "", "", "", true},
		{"linux/", "", "", "", true},
		{"a/b/c", "", "", "", true},
		{"linux/amd$64", "", "", "", true},
	}
	for _, c := range cases {
		got, err := parsePlatform(c.in)
		if c.bad {
			if err == nil {
				t.Errorf("parsePlatform(%q) want error, got %+v", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parsePlatform(%q): %v", c.in, err)
			continue
		}
		if got.GOOS != c.goos || got.GOARCH != c.arch || got.Name != c.suffix {
			t.Errorf("parsePlatform(%q) = %+v, want %s/%s %s", c.in, got, c.goos, c.arch, c.suffix)
		}
	}
}

// TestResolvePlatformsDefault 验证未配置平台时回退到宿主单平台。
func TestResolvePlatformsDefault(t *testing.T) {
	cfg := &ToolConfig{Services: map[string]ServiceConfig{
		"client": {Binary: "c", Source: "./cmd/neko-client"},
	}}
	plats, err := resolvePlatforms(cfg, "client", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plats) != 1 {
		t.Fatalf("len = %d, want 1", len(plats))
	}
}

// TestResolvePlatformsOverrideAndDedup 验证命令行覆盖配置、去重并保持顺序。
func TestResolvePlatformsOverride(t *testing.T) {
	cfg := &ToolConfig{Services: map[string]ServiceConfig{
		"client": {Binary: "c", Source: "./cmd/neko-client", Platforms: []string{"linux/amd64"}},
	}}
	// 覆盖配置，且含重复项。
	plats, err := resolvePlatforms(cfg, "client", []string{"linux/arm64", "linux/amd64", "linux/arm64"})
	if err != nil {
		t.Fatal(err)
	}
	if len(plats) != 2 || plats[0].GOARCH != "arm64" || plats[1].GOARCH != "amd64" {
		t.Fatalf("plats = %+v", plats)
	}
	// 未覆盖时用配置。
	plats, err = resolvePlatforms(cfg, "client", nil)
	if err != nil || len(plats) != 1 || plats[0].GOARCH != "amd64" {
		t.Fatalf("config platforms = %+v err=%v", plats, err)
	}
	// 非法覆盖报错。
	if _, err := resolvePlatforms(cfg, "client", []string{"bad"}); err == nil {
		t.Fatal("want error for invalid platform")
	}
}

// TestPlatformOutputPath 验证带平台后缀的产物路径。
func TestPlatformOutputPath(t *testing.T) {
	cfg := &ToolConfig{OutputDir: "./bin"}
	p, _ := parsePlatform("windows/arm64")
	got := platformOutputPath(cfg, "neko-client", p)
	if got != "./bin/neko-client-windows-arm64.exe" {
		t.Errorf("path = %q", got)
	}
}

// TestPlatformListFlag 验证 --platform 可重复与逗号分隔两种写法等价。
func TestPlatformListFlag(t *testing.T) {
	var p platformList
	if err := p.Set("linux/amd64"); err != nil {
		t.Fatal(err)
	}
	if err := p.Set("linux/arm64, windows/amd64"); err != nil {
		t.Fatal(err)
	}
	if len(p) != 3 || p[0] != "linux/amd64" || p[1] != "linux/arm64" || p[2] != "windows/amd64" {
		t.Fatalf("platformList = %v", []string(p))
	}
	if p.String() != "linux/amd64,linux/arm64,windows/amd64" {
		t.Errorf("String = %q", p.String())
	}
}

// TestBuildMultiPlatformEnv 验证多平台构建为每个平台调用一次 go build，
// 且注入 GOOS/GOARCH/CGO_ENABLED=0，产物带平台后缀。
//
// 前置条件：用桩替换 execCommand，避免真实编译；密钥已生成到临时目录。
// 输入：Build 指定 client，覆盖为 linux/amd64 与 windows/arm64。
// 预期：捕获 2 次调用，环境含对应 GOOS/GOARCH 与 CGO_ENABLED=0，
// 输出参数分别为两个带后缀路径。
func TestBuildMultiPlatformEnv(t *testing.T) {
	cfg, _ := fullToolConfig(t)
	orig := execCommand
	var cmds []*exec.Cmd
	execCommand = func(name string, args ...string) *exec.Cmd {
		cmd := exec.Command("/bin/true", args...)
		cmds = append(cmds, cmd)
		return cmd
	}
	t.Cleanup(func() { execCommand = orig })
	var out, errOut bytes.Buffer
	if err := Build(cfg, "client", []string{"linux/amd64", "windows/arm64"}, true, true, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if len(cmds) != 2 {
		t.Fatalf("build calls = %d, want 2", len(cmds))
	}
	for i, want := range []struct{ goos, goarch, artifact string }{
		{"GOOS=linux", "GOARCH=amd64", "neko-client-linux-amd64"},
		{"GOOS=windows", "GOARCH=arm64", "neko-client-windows-arm64.exe"},
	} {
		env := strings.Join(cmds[i].Env, "\n")
		if !strings.Contains(env, want.goos) || !strings.Contains(env, want.goarch) {
			t.Errorf("call %d env missing cross vars: %s", i, env)
		}
		if !strings.Contains(env, "CGO_ENABLED=0") {
			t.Errorf("call %d env missing CGO_ENABLED=0", i)
		}
		argLine := strings.Join(cmds[i].Args, " ")
		if !strings.Contains(argLine, want.artifact) {
			t.Errorf("call %d args missing artifact %s: %s", i, want.artifact, argLine)
		}
	}
}

// TestBuildSinglePlatformNoSuffix 验证未配置平台时产物名不带后缀（向后兼容）。
func TestBuildSinglePlatformNoSuffix(t *testing.T) {
	cfg, _ := fullToolConfig(t)
	orig := execCommand
	var cmds []*exec.Cmd
	execCommand = func(name string, args ...string) *exec.Cmd {
		cmd := exec.Command("/bin/true", args...)
		cmds = append(cmds, cmd)
		return cmd
	}
	t.Cleanup(func() { execCommand = orig })
	var out, errOut bytes.Buffer
	if err := Build(cfg, "client", nil, false, true, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if len(cmds) != 1 {
		t.Fatalf("build calls = %d, want 1", len(cmds))
	}
	argLine := strings.Join(cmds[0].Args, " ")
	if strings.Contains(argLine, "-amd64") || strings.Contains(argLine, "CGO_ENABLED") {
		t.Errorf("single platform should not add suffix: %s", argLine)
	}
}

// TestOsEnvironHelper 确认 os.Environ 可用于构造 Env（桩测试的环境基线）。
func TestOsEnvironHelper(t *testing.T) {
	t.Setenv("NEKO_BUILD_ENV_TEST", "1")
	found := false
	for _, kv := range os.Environ() {
		if kv == "NEKO_BUILD_ENV_TEST=1" {
			found = true
		}
	}
	if !found {
		t.Error("os.Environ should carry test env")
	}
}
