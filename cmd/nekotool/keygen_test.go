// 本文件测试 keygen 命令：密钥生成、落盘权限与摘要输出。
package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testKeygenConfig 构造指向临时目录的最小构建配置。
func testKeygenConfig(dir string) *ToolConfig {
	return &ToolConfig{Keys: KeysConfig{
		Dir: dir, PublicName: "sm2_public.pem", PrivateName: "sm2_private.pem",
	}}
}

// TestKeygen 验证密钥生成落盘、权限正确且输出仅含摘要。
//
// 前置条件：临时目录为空。
// 输入：quiet=false。
// 预期：公私钥文件生成；公钥 0644、私钥 0600；输出含 fingerprint 且不含密钥内容。
func TestKeygen(t *testing.T) {
	dir := t.TempDir()
	cfg := testKeygenConfig(dir)
	var out bytes.Buffer
	if err := Keygen(cfg, false, false, false, &out); err != nil {
		t.Fatal(err)
	}
	pubInfo, err := os.Stat(filepath.Join(dir, "sm2_public.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if pubInfo.Mode().Perm() != 0o644 {
		t.Errorf("public mode = %o, want 644", pubInfo.Mode().Perm())
	}
	privInfo, err := os.Stat(filepath.Join(dir, "sm2_private.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if privInfo.Mode().Perm() != 0o600 {
		t.Errorf("private mode = %o, want 600", privInfo.Mode().Perm())
	}
	if !strings.Contains(out.String(), "fingerprint") {
		t.Errorf("output missing fingerprint: %s", out.String())
	}
	if strings.Contains(out.String(), "BEGIN") {
		t.Errorf("output leaks key content: %s", out.String())
	}
}

// TestKeygenNoOverwrite 验证默认拒绝覆盖已有密钥。
//
// 输入：先生成一次，再以 force=false 调用。
// 预期：第二次返回错误；force=true 时成功覆盖。
func TestKeygenNoOverwrite(t *testing.T) {
	dir := t.TempDir()
	cfg := testKeygenConfig(dir)
	var out bytes.Buffer
	if err := Keygen(cfg, false, false, true, &out); err != nil {
		t.Fatal(err)
	}
	if err := Keygen(cfg, false, false, true, &out); err == nil {
		t.Fatal("want overwrite rejection")
	}
	if err := Keygen(cfg, true, false, true, &out); err != nil {
		t.Fatalf("force overwrite failed: %v", err)
	}
}

// TestKeygenIfMissing 验证幂等模式：密钥齐全时跳过且不覆盖。
//
// 输入：先生成一次密钥，再以 ifMissing=true 调用。
// 预期：第二次成功返回且公钥内容不变（未重新生成），无摘要输出。
func TestKeygenIfMissing(t *testing.T) {
	dir := t.TempDir()
	cfg := testKeygenConfig(dir)
	var out bytes.Buffer
	if err := Keygen(cfg, false, false, true, &out); err != nil {
		t.Fatal(err)
	}
	pubPath := filepath.Join(dir, "sm2_public.pem")
	before, _ := os.ReadFile(pubPath)
	out.Reset()
	if err := Keygen(cfg, false, true, false, &out); err != nil {
		t.Fatalf("if-missing with existing keys should succeed: %v", err)
	}
	after, _ := os.ReadFile(pubPath)
	if string(before) != string(after) {
		t.Error("existing key was overwritten in if-missing mode")
	}
	if out.Len() != 0 {
		t.Errorf("if-missing skip should be silent: %s", out.String())
	}
}

// TestKeygenIfMissingGenerates 验证密钥缺失时 ifMissing 模式仍会生成。
func TestKeygenIfMissingGenerates(t *testing.T) {
	dir := t.TempDir()
	cfg := testKeygenConfig(dir)
	var out bytes.Buffer
	if err := Keygen(cfg, false, true, true, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sm2_public.pem")); err != nil {
		t.Errorf("key not generated in if-missing mode: %v", err)
	}
	// 只有一把密钥时视为不完整，应重新生成补齐。
	_ = os.Remove(filepath.Join(dir, "sm2_private.pem"))
	if err := Keygen(cfg, false, true, true, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sm2_private.pem")); err != nil {
		t.Errorf("missing private key not regenerated: %v", err)
	}
}

// TestKeygenQuiet 验证 quiet=true 时不输出摘要。
func TestKeygenQuiet(t *testing.T) {
	dir := t.TempDir()
	cfg := testKeygenConfig(dir)
	var out bytes.Buffer
	if err := Keygen(cfg, false, false, true, &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Errorf("quiet output not empty: %s", out.String())
	}
}
