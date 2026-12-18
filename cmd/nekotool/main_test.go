package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestExpandEnv 验证 ${VAR} 展开与缺失变量收集。
//
// 前置条件：设置两个环境变量，其中一个是空值。
// 输入：含两个已设置变量、一个未设置变量的 YAML 文本。
// 预期：已设置变量被替换（空值替换为空串），未设置变量列入缺失列表且占位符保留。
func TestExpandEnv(t *testing.T) {
	t.Setenv("NEKO_TEST_USER", "alice")
	t.Setenv("NEKO_EMPTY", "")
	raw := []byte("user: ${NEKO_TEST_USER}\nempty: '${NEKO_EMPTY}'\nmissing: ${NEKO_TEST_MISSING}\n")
	out, missing := expandEnv(raw)
	if len(missing) != 1 || missing[0] != "NEKO_TEST_MISSING" {
		t.Fatalf("missing = %v, want [NEKO_TEST_MISMATCH]", missing)
	}
	if !bytes.Contains(out, []byte("user: alice")) {
		t.Fatalf("env not expanded: %s", out)
	}
	if !bytes.Contains(out, []byte("${NEKO_TEST_MISSING}")) {
		t.Fatalf("missing placeholder should remain: %s", out)
	}
}

// TestExpandEnvSkipsComments 验证注释行中的 ${VAR} 不被当作占位符。
//
// 前置条件：无环境变量设置。
// 输入：注释行含 ${NEKO_TEST_MISSING}，值行含已设置的变量。
// 预期：不报缺失变量，注释原样保留，值行正常展开。
func TestExpandEnvSkipsComments(t *testing.T) {
	t.Setenv("NEKO_TEST_USER", "bob")
	raw := []byte("# 本文件只含 ${NEKO_TEST_MISSING} 占位符\nuser: ${NEKO_TEST_USER}\n")
	out, missing := expandEnv(raw)
	if len(missing) != 0 {
		t.Fatalf("comment placeholder should be ignored, missing = %v", missing)
	}
	if !bytes.Contains(out, []byte("# 本文件只含 ${NEKO_TEST_MISSING}")) {
		t.Error("comment should be preserved verbatim")
	}
	if !bytes.Contains(out, []byte("user: bob")) {
		t.Error("value line should be expanded")
	}
}

// TestHasPlainPrivateKey 验证明文私钥检测。
//
// 输入：含 PEM 私钥头的 YAML 文本。
// 预期：检测到明文私钥返回 true；仅占位符返回 false。
func TestHasPlainPrivateKey(t *testing.T) {
	if !hasPlainPrivateKey([]byte("key: '-----BEGIN PRIVATE KEY-----abc'")) {
		t.Fatal("plain private key not detected")
	}
	if hasPlainPrivateKey([]byte("key: ${NEKO_PRIV}")) {
		t.Fatal("placeholder should not be flagged")
	}
}

// writeTestConfig 在临时目录写入一份最小 nekotool.yaml，返回路径。
func writeTestConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "nekotool.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestLoadConfigOK 验证合法配置加载成功且服务齐全。
//
// 输入：含 version/keys/output_dir 与三个服务的 YAML，密钥目录用环境变量。
// 预期：返回 ToolConfig，Version 正确，三个服务均存在。
func TestLoadConfigOK(t *testing.T) {
	t.Setenv("NEKO_KEYS_DIR", "./keys")
	path := writeTestConfig(t, `version: v1.2.3
keys:
  dir: ${NEKO_KEYS_DIR}
  public_name: sm2_public.pem
  private_name: sm2_private.pem
output_dir: ./bin
services:
  client:
    binary: neko-client
    source: ./cmd/neko-client
    config:
      api_domain: https://example.com
  server:
    binary: neko-server
    source: ./cmd/neko-server
    config:
      redis_addr: 127.0.0.1:6379
  tunnel:
    binary: neko-tunnel
    source: ./cmd/neko-tunnel
    config:
      api_url: http://server/api/v1
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Version != "v1.2.3" || cfg.Keys.Dir != "./keys" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if len(cfg.Services) != 3 {
		t.Fatalf("services = %d, want 3", len(cfg.Services))
	}
}

// TestLoadConfigMissingService 验证缺少服务时加载失败。
//
// 输入：仅含 client 与 server 的 YAML。
// 预期：返回错误，提示 services.tunnel 缺失。
func TestLoadConfigMissingService(t *testing.T) {
	path := writeTestConfig(t, `version: v1
keys: {dir: ./keys, public_name: pub.pem, private_name: priv.pem}
output_dir: ./bin
services:
  client: {binary: c, source: ./cmd/neko-client, config: {}}
  server: {binary: s, source: ./cmd/neko-server, config: {}}
`)
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "services.tunnel") {
		t.Fatalf("want missing tunnel error, got %v", err)
	}
}

// TestLoadConfigMissingEnv 验证未设置环境变量时加载失败。
//
// 输入：配置含未设置的 ${NEKO_TEST_ABSENT}。
// 预期：返回错误并列出缺失变量名。
func TestLoadConfigMissingEnv(t *testing.T) {
	path := writeTestConfig(t, "version: v1\noutput_dir: ${NEKO_TEST_ABSENT}\nservices: {}\n")
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "NEKO_TEST_ABSENT") {
		t.Fatalf("want missing env error, got %v", err)
	}
}

// TestRunVersion 验证 version 子命令输出。
//
// 输入：args 为 ["version"]，配置文件路径不存在。
// 预期：不读取配置，直接输出 "nekotool <version>"。
func TestRunVersion(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := run([]string{"version"}, &out, &errOut); err != nil {
		t.Fatalf("run version: %v", err)
	}
	if !strings.Contains(out.String(), "nekotool") {
		t.Fatalf("unexpected output: %s", out.String())
	}
}

// TestRunNoCommand 验证缺少命令时返回错误。
func TestRunNoCommand(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := run(nil, &out, &errOut); err == nil {
		t.Fatal("want error for missing command")
	}
}

// TestJoinPathAndDirOf 验证路径工具在多种输入下的行为。
func TestJoinPathAndDirOf(t *testing.T) {
	cases := []struct{ dir, name, want string }{
		{"./keys", "pub.pem", "./keys/pub.pem"},
		{"./keys/", "pub.pem", "./keys/pub.pem"},
		{"", "pub.pem", "/pub.pem"},
	}
	for _, c := range cases {
		if got := joinPath(c.dir, c.name); got != c.want {
			t.Errorf("joinPath(%q,%q) = %q, want %q", c.dir, c.name, got, c.want)
		}
	}
	if got := dirOf("a/b/c.pem"); got != "a/b" {
		t.Errorf("dirOf = %q, want a/b", got)
	}
	if got := dirOf("c.pem"); got != "." {
		t.Errorf("dirOf = %q, want .", got)
	}
}
