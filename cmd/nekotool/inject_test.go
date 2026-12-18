// 本文件测试配置序列化与 -ldflags -X 注入参数生成。
package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestBuildConfigJSONClient 验证 client 角色注入公钥且不注入私钥。
//
// 前置条件：spec 含基础配置并标记 withPub。
// 预期：JSON 中出现 sm2_public_key，不出现 sm2_private_key，api_domain 保留。
func TestBuildConfigJSONClient(t *testing.T) {
	s, err := buildConfigJSON(injectSpec{
		pkg:     injectPackage,
		cfg:     map[string]any{"api_domain": "https://x.example.com"},
		pub:     "PUBBASE64",
		withPub: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	if m["sm2_public_key"] != "PUBBASE64" {
		t.Errorf("public key = %v", m["sm2_public_key"])
	}
	if _, ok := m["sm2_private_key"]; ok {
		t.Error("client config must not contain private key")
	}
	if m["api_domain"] != "https://x.example.com" {
		t.Errorf("api_domain = %v", m["api_domain"])
	}
}

// TestBuildConfigJSONServer 验证 server 角色同时注入公私钥。
//
// 前置条件：spec 标记 withPub 与 withPriv。
// 预期：JSON 中两个密钥字段齐全。
func TestBuildConfigJSONServer(t *testing.T) {
	s, _ := buildConfigJSON(injectSpec{
		cfg: map[string]any{"redis_addr": "127.0.0.1:6379"},
		pub: "P", priv: "S",
		withPub: true, withPriv: true,
	})
	var m map[string]any
	_ = json.Unmarshal([]byte(s), &m)
	if m["sm2_public_key"] != "P" || m["sm2_private_key"] != "S" {
		t.Errorf("keys = %v", m)
	}
}

// TestBuildConfigJSONTunnel 验证 tunnel 角色不注入任何 SM2 密钥。
func TestBuildConfigJSONTunnel(t *testing.T) {
	s, _ := buildConfigJSON(injectSpec{cfg: map[string]any{"api_url": "http://x/api/v1"}})
	if strings.Contains(s, "sm2_") {
		t.Errorf("tunnel config must not contain sm2 keys: %s", s)
	}
}

// TestBuildConfigJSONNoMutation 验证 buildConfigJSON 不修改调用方原始 map。
func TestBuildConfigJSONNoMutation(t *testing.T) {
	cfg := map[string]any{"a": "b"}
	_, _ = buildConfigJSON(injectSpec{cfg: cfg, pub: "P", withPub: true})
	if _, ok := cfg["sm2_public_key"]; ok {
		t.Error("original config map was mutated")
	}
}

// TestInjectArgs 验证注入参数包含三个 -X 变量且顺序稳定。
//
// 前置条件：完整 injectSpec。
// 预期：返回 6 个元素，交替为 "-X" 与带单引号的键值；注入目标为 main 包。
func TestInjectArgs(t *testing.T) {
	args, err := injectArgs(injectSpec{
		pkg: injectPackage,
		cfg: map[string]any{"api_domain": "https://x"},
		pub: "P", withPub: true,
		version: "v1.0.0", buildTime: "2026-12-16T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 6 {
		t.Fatalf("len = %d, want 6", len(args))
	}
	joined := makeLDFlags(args)
	for _, want := range []string{
		"-X 'main.BuildConfigJSON=",
		".BuildVersion=v1.0.0'",
		".BuildTime=2026-12-16T00:00:00Z'",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("ldflags missing %q: %s", want, joined)
		}
	}
}

// TestQuoteForX 验证含单引号的值被正确转义。
func TestQuoteForX(t *testing.T) {
	got := quoteForX("a'b")
	if got != `'a'\''b'` {
		t.Errorf("quoteForX = %q", got)
	}
}

// TestBuildConfigJSONMarshalError 验证不可序列化值返回错误。
func TestBuildConfigJSONMarshalError(t *testing.T) {
	_, err := buildConfigJSON(injectSpec{cfg: map[string]any{"bad": make(chan int)}})
	if err == nil {
		t.Fatal("want marshal error for chan value")
	}
}
