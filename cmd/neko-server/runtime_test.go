// 本文件测试 frps 运行参数解析：token 自动生成、网卡 IP 探测与显式覆盖。
package main

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"nekotunnel/internal/config"
)

// instanceIDEnv 是运行时覆盖 frps 实例标识的环境变量名，与 resolveInstanceID 保持一致。
const instanceIDEnv = "NEKO_INSTANCE_ID"

// TestGenerateToken 验证 token 为 64 位 hex 且每次不同。
//
// 前置条件：无。
// 预期：长度 64、全为合法 hex 字符、两次生成结果不同（密码学随机）。
func TestGenerateToken(t *testing.T) {
	a, err := generateToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != 64 {
		t.Fatalf("token len = %d, want 64", len(a))
	}
	if _, err := hex.DecodeString(a); err != nil {
		t.Fatalf("token not hex: %v", err)
	}
	b, _ := generateToken()
	if a == b {
		t.Error("two tokens should differ")
	}
}

// TestResolveInstanceIDExplicit 验证 NEKO_INSTANCE_ID 与构建注入值的优先级。
func TestResolveInstanceIDExplicit(t *testing.T) {
	rt := &frpRuntime{PublicAddr: "10.0.0.1", BindPort: 7000}
	t.Setenv(instanceIDEnv, "env-id")
	if got := resolveInstanceID(&config.Config{InstanceID: "built-id"}, rt); got != "env-id" {
		t.Fatalf("env override = %q, want env-id", got)
	}
	t.Setenv(instanceIDEnv, "")
	if got := resolveInstanceID(&config.Config{InstanceID: "built-id"}, rt); got != "built-id" {
		t.Fatalf("built value = %q, want built-id", got)
	}
}

// TestResolveInstanceIDAuto 验证占位值/空值会自动派生稳定且唯一的实例 ID。
//
// 前置条件：NEKO_INSTANCE_ID 为空，注入值为空或 server-1 占位。
// 预期：生成 frps- 前缀 ID；同端点重复解析结果一致；不同端点结果不同。
func TestResolveInstanceIDAuto(t *testing.T) {
	t.Setenv(instanceIDEnv, "")
	rtA := &frpRuntime{PublicAddr: "10.0.0.1", BindPort: 7000}
	a1 := resolveInstanceID(&config.Config{}, rtA)
	a2 := resolveInstanceID(&config.Config{InstanceID: defaultInstanceIDPlaceholder}, rtA)
	if !strings.HasPrefix(a1, "frps-") || len(a1) != len("frps-")+12 {
		t.Fatalf("auto id = %q, want frps-<12 hex>", a1)
	}
	if _, err := hex.DecodeString(strings.TrimPrefix(a1, "frps-")); err != nil {
		t.Fatalf("auto id not hex: %v", err)
	}
	if a1 != a2 {
		t.Fatalf("same endpoint should yield stable id: %q vs %q", a1, a2)
	}
	rtB := &frpRuntime{PublicAddr: "10.0.0.2", BindPort: 7000}
	b := resolveInstanceID(&config.Config{}, rtB)
	if b == a1 {
		t.Fatalf("different endpoints should yield different ids, both %q", a1)
	}
	rtC := &frpRuntime{PublicAddr: "10.0.0.1", BindPort: 7001}
	if c := resolveInstanceID(&config.Config{}, rtC); c == a1 {
		t.Fatalf("different bind ports should yield different ids, both %q", a1)
	}
}

// TestResolveFRPRuntimeExplicit 验证显式配置优先，且剥掉 public_addr 的端口。
//
// 输入：NEKO_FRP_PUBLIC_ADDR 为空、FRPToken="tk"、FRPPublicAddr="vip.example.com:7000"。
// 预期：Token="tk"，PublicAddr="vip.example.com"（无端口），来源标记为 configured。
func TestResolveFRPRuntimeExplicit(t *testing.T) {
	t.Setenv(frpTokenEnv, "")
	t.Setenv(frpPublicAddrEnv, "")
	t.Setenv(frpBindPortEnv, "")
	cfg := &config.Config{FRPToken: "tk", FRPPublicAddr: "vip.example.com:7000", FRPBindPort: 7000}
	rt, err := resolveFRPRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rt.Token != "tk" || rt.PublicAddr != "vip.example.com" || rt.BindPort != 7000 {
		t.Errorf("runtime = %+v", rt)
	}
	if got := tokenSource(cfg); got != "configured" {
		t.Errorf("tokenSource = %q", got)
	}
	if got := publicAddrSource(cfg); got != "configured" {
		t.Errorf("publicAddrSource = %q", got)
	}
	if got := bindPortSource(); got != "configured" {
		t.Errorf("bindPortSource = %q", got)
	}
}

// TestResolveFRPRuntimeEnvOverride 验证运行时环境变量覆盖构建注入值。
//
// 输入：NEKO_FRP_PUBLIC_ADDR="node-a.example.com:7000"、
// FRPToken="tk"、FRPPublicAddr="configured.example.com"。
// 预期：多节点可共用二进制，PublicAddr 取环境变量的 host 部分，来源标记为 env。
func TestResolveFRPRuntimeEnvOverride(t *testing.T) {
	t.Setenv(frpTokenEnv, "")
	t.Setenv(frpPublicAddrEnv, "node-a.example.com:7000")
	t.Setenv(frpBindPortEnv, "")
	cfg := &config.Config{FRPToken: "tk", FRPPublicAddr: "configured.example.com", FRPBindPort: 7000}
	rt, err := resolveFRPRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rt.Token != "tk" || rt.PublicAddr != "node-a.example.com" || rt.BindPort != 7000 {
		t.Errorf("runtime = %+v", rt)
	}
	if got := publicAddrSource(cfg); got != "env" {
		t.Errorf("publicAddrSource = %q", got)
	}
}

// TestResolveFRPRuntimeTokenEnvOverride 验证每个 frps 实例可通过环境变量独立设置 token。
func TestResolveFRPRuntimeTokenEnvOverride(t *testing.T) {
	t.Setenv(frpTokenEnv, "shared-token")
	t.Setenv(frpPublicAddrEnv, "")
	t.Setenv(frpBindPortEnv, "")
	cfg := &config.Config{FRPToken: "built-token", FRPPublicAddr: "frp.example.com", FRPBindPort: 7000}
	rt, err := resolveFRPRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rt.Token != "shared-token" {
		t.Errorf("token = %q, want shared-token", rt.Token)
	}
	if got := tokenSource(cfg); got != "env" {
		t.Errorf("tokenSource = %q", got)
	}
}

// TestResolveFRPRuntimeBindPortEnvOverride 验证运行时端口覆盖构建注入值。
//
// 输入：NEKO_FRP_BIND_PORT="17000"、FRPBindPort=7000。
// 预期：BindPort 取环境变量值，来源标记为 env；注册响应将下发 17000。
func TestResolveFRPRuntimeBindPortEnvOverride(t *testing.T) {
	t.Setenv(frpTokenEnv, "")
	t.Setenv(frpPublicAddrEnv, "")
	t.Setenv(frpBindPortEnv, "17000")
	cfg := &config.Config{FRPToken: "tk", FRPPublicAddr: "frp.example.com", FRPBindPort: 7000}
	rt, err := resolveFRPRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rt.BindPort != 17000 {
		t.Errorf("bind port = %d, want 17000", rt.BindPort)
	}
	if got := bindPortSource(); got != "env" {
		t.Errorf("bindPortSource = %q", got)
	}
}

// TestResolveFRPRuntimeBindPortInvalid 验证非法端口环境变量会导致启动解析失败。
func TestResolveFRPRuntimeBindPortInvalid(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{name: "non-numeric", value: "not-a-port"},
		{name: "out-of-range", value: "70000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(frpPublicAddrEnv, "")
			t.Setenv(frpBindPortEnv, tc.value)
			cfg := &config.Config{FRPPublicAddr: "frp.example.com", FRPBindPort: 7000}
			if _, err := resolveFRPRuntime(cfg); err == nil {
				t.Fatal("want error for invalid bind port")
			}
		})
	}
}

// TestResolveFRPRuntimeGenerated 验证配置为空时自动生成 token 并探测网卡 IP。
//
// 前置条件：NEKO_FRP_PUBLIC_ADDR 为空，注入 detectLANIPv4 桩返回 "192.168.1.50"。
// 输入：FRPToken 与 FRPPublicAddr 均为空。
// 预期：Token 为 64 位 hex（非配置值），PublicAddr 为探测值，来源标记为 generated/detected。
func TestResolveFRPRuntimeGenerated(t *testing.T) {
	t.Setenv(frpTokenEnv, "")
	t.Setenv(frpPublicAddrEnv, "")
	t.Setenv(frpBindPortEnv, "")
	orig := detectLANIPv4
	detectLANIPv4 = func() (string, error) { return "192.168.1.50", nil }
	t.Cleanup(func() { detectLANIPv4 = orig })

	cfg := &config.Config{}
	rt, err := resolveFRPRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(rt.Token) != 64 {
		t.Errorf("generated token len = %d", len(rt.Token))
	}
	if rt.PublicAddr != "192.168.1.50" {
		t.Errorf("public addr = %q", rt.PublicAddr)
	}
	if got := tokenSource(cfg); got != "generated" {
		t.Errorf("tokenSource = %q", got)
	}
	if got := publicAddrSource(cfg); got != "detected" {
		t.Errorf("publicAddrSource = %q", got)
	}
}

// TestResolveFRPRuntimeDetectError 验证网卡探测失败时返回错误。
func TestResolveFRPRuntimeDetectError(t *testing.T) {
	t.Setenv(frpTokenEnv, "")
	t.Setenv(frpPublicAddrEnv, "")
	t.Setenv(frpBindPortEnv, "")
	orig := detectLANIPv4
	detectLANIPv4 = func() (string, error) { return "", errors.New("no interface") }
	t.Cleanup(func() { detectLANIPv4 = orig })
	if _, err := resolveFRPRuntime(&config.Config{}); err == nil {
		t.Fatal("want error when no interface available")
	}
}

// TestResolveFRPRuntimeExplicitHostNoPort 验证不带端口的地址原样保留。
func TestResolveFRPRuntimeExplicitHostNoPort(t *testing.T) {
	t.Setenv(frpTokenEnv, "")
	t.Setenv(frpPublicAddrEnv, "")
	t.Setenv(frpBindPortEnv, "")
	cfg := &config.Config{FRPToken: "tk", FRPPublicAddr: "frp.example.com"}
	rt, err := resolveFRPRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rt.PublicAddr != "frp.example.com" {
		t.Errorf("public addr = %q", rt.PublicAddr)
	}
}

// TestDetectLANIPv4Real 验证真实网卡探测能返回合法 IPv4（若测试机有非回环网卡）。
//
// 该测试在无可用网卡的极简容器里可能失败，故仅在返回值非空时校验格式，
// 不强制要求必须找到地址。
func TestDetectLANIPv4Real(t *testing.T) {
	ip, err := detectLANIPv4()
	if err != nil {
		t.Skipf("no usable interface in test environment: %v", err)
	}
	if strings.Count(ip, ".") != 3 || strings.HasPrefix(ip, "127.") {
		t.Errorf("unexpected ip %q", ip)
	}
}
