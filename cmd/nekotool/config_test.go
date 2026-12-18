// 本文件测试默认配置自动生成与 ${VAR:-default} 展开。
package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestExpandEnvDefault 验证 ${VAR:-default} 的展开语义。
//
// 前置条件：设置 NEKO_SET_TO_EMPTY 为空串，NEKO_SET_VALUE 为非空。
// 输入：未设置变量/空值变量/非空变量/空默认值四种占位符。
// 预期：未设置与空值取默认值；非空取环境变量值；无默认值的未设置变量记入缺失。
func TestExpandEnvDefault(t *testing.T) {
	t.Setenv("NEKO_SET_TO_EMPTY", "")
	t.Setenv("NEKO_SET_VALUE", "envval")
	raw := []byte(strings.Join([]string{
		"a: ${NEKO_TEST_UNSET:-fallback}",
		"b: ${NEKO_SET_TO_EMPTY:-fallback}",
		"c: ${NEKO_SET_VALUE:-fallback}",
		"d: ${NEKO_TEST_UNSET2:-}",
		"e: ${NEKO_TEST_REQUIRED}",
	}, "\n"))
	out, missing := expandEnv(raw)
	s := string(out)
	for _, want := range []string{"a: fallback", "b: fallback", "c: envval", "d: "} {
		if !strings.Contains(s, want) {
			t.Errorf("expanded output missing %q:\n%s", want, s)
		}
	}
	if len(missing) != 1 || missing[0] != "NEKO_TEST_REQUIRED" {
		t.Fatalf("missing = %v, want [NEKO_TEST_REQUIRED] only", missing)
	}
	// 空默认值的占位符应被消费，不应残留在输出中。
	if strings.Contains(s, "${NEKO_TEST_UNSET2") {
		t.Errorf("empty default placeholder not consumed: %s", s)
	}
	if !strings.Contains(s, "${NEKO_TEST_REQUIRED}") {
		t.Error("missing placeholder should remain")
	}
}

// TestEnsureConfigCreates 验证文件不存在时自动生成。
//
// 输入：临时目录下不存在的配置路径。
// 预期：created=true；文件权限 0600；内容含三个服务与 ${VAR:-default}；
// stderr 含生成提示。
func TestEnsureConfigCreates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "nekotool.yaml")
	var errOut bytes.Buffer
	created, err := ensureConfig(path, &errOut)
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("expected config to be created")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("config mode = %o, want 600", perm)
	}
	raw, _ := os.ReadFile(path)
	s := string(raw)
	for _, want := range []string{"services:", "client:", "server:", "tunnel:", "${NEKO_VERSION:-v1.0.0}", "platforms:"} {
		if !strings.Contains(s, want) {
			t.Errorf("generated config missing %q", want)
		}
	}
	if !strings.Contains(errOut.String(), "generated a default template") {
		t.Errorf("no generation notice: %s", errOut.String())
	}
	// 生成的配置必须能被 LoadConfig 直接加载（含默认值，不报缺失变量）。
	if _, err := LoadConfig(path); err != nil {
		t.Fatalf("generated config not loadable: %v", err)
	}
}

// TestEnsureConfigNoOverwrite 验证文件已存在时不覆盖。
//
// 输入：先写入自定义内容，再调用 ensureConfig。
// 预期：created=false，内容保持不变。
func TestEnsureConfigNoOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nekotool.yaml")
	custom := "# my custom config\nversion: custom\n"
	if err := os.WriteFile(path, []byte(custom), 0o600); err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	created, err := ensureConfig(path, &errOut)
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("existing config should not be recreated")
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != custom {
		t.Errorf("config was overwritten: %s", raw)
	}
	if errOut.Len() != 0 {
		t.Errorf("unexpected notice for existing config: %s", errOut.String())
	}
}

// TestRunAutoGeneratesConfig 验证 run 在配置缺失时自动生成并继续执行命令。
//
// 输入：--config 指向不存在的路径，子命令 keygen，quiet=true。
// 预期：配置被创建，密钥生成成功，无任何错误。
func TestRunAutoGeneratesConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "nekotool.yaml")
	// 覆盖生成模板中的 keys.dir，避免 keygen 在仓库工作目录创建 keys/。
	t.Setenv("NEKO_KEYS_DIR", filepath.Join(dir, "keys"))
	var out, errOut bytes.Buffer
	if err := run([]string{"--config", cfgPath, "--quiet", "keygen"}, &out, &errOut); err != nil {
		t.Fatalf("run keygen with missing config: %v", err)
	}
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatalf("config not generated: %v", err)
	}
	// 密钥按覆盖后的目录落盘，确认 keygen 确实基于自动生成的配置运行。
	if _, err := os.Stat(filepath.Join(dir, "keys", "sm2_public.pem")); err != nil {
		t.Fatalf("key not generated from auto config: %v", err)
	}
	if _, err := LoadConfig(cfgPath); err != nil {
		t.Fatal(err)
	}
}

// TestRunBadCommandNoConfigCreation 验证非法命令不会触发配置自动生成。
func TestRunBadCommandNoConfigCreation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "nekotool.yaml")
	var out, errOut bytes.Buffer
	if err := run([]string{"--config", cfgPath, "build"}, &out, &errOut); err == nil {
		t.Fatal("want error for build without target")
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Error("invalid command should not create config")
	}
	if err := run([]string{"--config", cfgPath, "nosuchcmd"}, &out, &errOut); err == nil {
		t.Fatal("want error for unknown command")
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Error("unknown command should not create config")
	}
}

// TestRunVersionNoConfigCreation 验证 version 子命令不创建配置。
func TestRunVersionNoConfigCreation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "nekotool.yaml")
	var out, errOut bytes.Buffer
	if err := run([]string{"--config", cfgPath, "version"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Error("version should not create config")
	}
}
