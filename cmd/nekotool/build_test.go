// 本文件测试 build 与 verify 的组装逻辑与错误路径。
package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fullToolConfig 构造含三个服务的完整配置，密钥写到临时目录。
func fullToolConfig(t *testing.T) (*ToolConfig, string) {
	t.Helper()
	dir := t.TempDir()
	keyDir := filepath.Join(dir, "keys")
	cfg := &ToolConfig{
		Version: "v1.0.0",
		Keys: KeysConfig{
			Dir: keyDir, PublicName: "pub.pem", PrivateName: "priv.pem",
		},
		OutputDir: filepath.Join(dir, "bin"),
		Services: map[string]ServiceConfig{
			"client": {Binary: "neko-client", Source: "./cmd/neko-client", Config: map[string]any{"api_domain": "https://x"}},
			"server": {Binary: "neko-server", Source: "./cmd/neko-server", Config: map[string]any{"redis_addr": "r:6379"}},
			"tunnel": {Binary: "neko-tunnel", Source: "./cmd/neko-tunnel", Config: map[string]any{"api_url": "http://x/api/v1"}},
		},
	}
	if err := Keygen(cfg, false, false, true, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	return cfg, dir
}

// TestInjectSpecsByRole 验证按角色组装的注入规格：client 仅公钥、server 密钥对、tunnel 无 SM2。
//
// 前置条件：临时目录已生成同源密钥对。
// 预期：三份配置 JSON 的密钥字段符合各角色要求且同源。
func TestInjectSpecsByRole(t *testing.T) {
	cfg, _ := fullToolConfig(t)
	pub, priv, err := loadKeys(cfg)
	if err != nil {
		t.Fatal(err)
	}
	clientJSON, err := buildConfigJSON(injectSpec{
		cfg: cfg.Services["client"].Config, pub: pub, withPub: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	serverJSON, err := buildConfigJSON(injectSpec{
		cfg: cfg.Services["server"].Config, pub: pub, priv: priv, withPub: true, withPriv: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tunnelJSON, err := buildConfigJSON(injectSpec{cfg: cfg.Services["tunnel"].Config})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(clientJSON, pub) || strings.Contains(clientJSON, priv) {
		t.Error("client should carry only public key")
	}
	if !strings.Contains(serverJSON, pub) || !strings.Contains(serverJSON, priv) {
		t.Error("server should carry both keys")
	}
	if strings.Contains(tunnelJSON, "sm2_") {
		t.Error("tunnel should carry no sm2 keys")
	}
}

// TestBuildUnknownTarget 验证未知构建目标返回错误。
func TestBuildUnknownTarget(t *testing.T) {
	cfg, _ := fullToolConfig(t)
	var out, errOut bytes.Buffer
	if err := Build(cfg, "unknown", nil, false, true, &out, &errOut); err == nil {
		t.Fatal("want error for unknown target")
	}
}

// TestVerifyReportsError 验证 verify 在产物缺失时返回错误而非 panic。
func TestVerifyReportsError(t *testing.T) {
	cfg, _ := fullToolConfig(t)
	var out bytes.Buffer
	if err := Verify(cfg, nil, &out); err == nil {
		t.Fatal("want error when binaries missing")
	}
}

// TestRunBuildRequiresTarget 验证 build 子命令缺少目标时报错。
func TestRunBuildRequiresTarget(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "nekotool.yaml")
	body := `version: v1
keys: {dir: ./keys, public_name: pub.pem, private_name: priv.pem}
output_dir: ./bin
services:
  client: {binary: c, source: ./cmd/neko-client, config: {}}
  server: {binary: s, source: ./cmd/neko-server, config: {}}
  tunnel: {binary: t, source: ./cmd/neko-tunnel, config: {}}
`
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	err := run([]string{"--config", cfgPath, "build"}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "requires a target") {
		t.Fatalf("want target error, got %v", err)
	}
}

// TestRunGoErrorWrapping 验证 runGo 把命令启动错误包装为含命令名的信息。
func TestRunGoErrorWrapping(t *testing.T) {
	orig := execCommand
	execCommand = func(name string, args ...string) *exec.Cmd {
		return &exec.Cmd{Path: "/nonexistent-go-binary-for-test"}
	}
	t.Cleanup(func() { execCommand = orig })
	err := runGo("build", "x")
	if err == nil {
		t.Fatal("want non-nil error")
	}
	if !strings.Contains(err.Error(), "go build") {
		t.Errorf("error should mention command: %v", err)
	}
}

// TestVerifyRequiresMainPackageTarget 验证 verify 只接受 main 包的 -X 注入目标。
//
// 完整 import path 形式会出现在 -ldflags 中，但不会改到主包变量，
// 因此必须被 verify 拒绝，避免再次出现"校验通过但运行时为空配置"。
func TestVerifyRequiresMainPackageTarget(t *testing.T) {
	cfg, _ := fullToolConfig(t)
	cases := []struct {
		name    string
		output  string
		wantErr bool
	}{
		{
			name:    "wrong-target",
			output:  `build -ldflags="-X 'nekotunnel/cmd/neko-server.BuildConfigJSON={}' -X 'main.BuildVersion=v1.0.0'"`,
			wantErr: true,
		},
		{
			name:    "main-target",
			output:  `build -ldflags="-X 'main.BuildConfigJSON={}' -X 'main.BuildVersion=v1.0.0'"`,
			wantErr: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := execCommand
			execCommand = func(name string, args ...string) *exec.Cmd {
				return exec.Command("/bin/sh", "-c", `printf '%s' "$0"`, tc.output)
			}
			t.Cleanup(func() { execCommand = orig })
			var out bytes.Buffer
			err := Verify(cfg, nil, &out)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "main package") {
					t.Fatalf("want main package error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected verify error: %v", err)
			}
		})
	}
}
