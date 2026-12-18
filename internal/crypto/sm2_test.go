package crypto

import (
	"testing"
	"time"
)

// TestGenerateParseKeyPair 验证Generate Parse Key Pair 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestGenerateParseKeyPair(t *testing.T) {
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if kp.PrivateKey == "" || kp.PublicKey == "" {
		t.Fatal("empty key")
	}
	if _, err := ParsePrivateKey(kp.PrivateKey); err != nil {
		t.Fatalf("parse private: %v", err)
	}
	if _, err := ParsePublicKey(kp.PublicKey); err != nil {
		t.Fatalf("parse public: %v", err)
	}
}

// TestEncryptDecrypt 验证Encrypt Decrypt 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestEncryptDecrypt(t *testing.T) {
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := ParsePublicKey(kp.PublicKey)
	priv, _ := ParsePrivateKey(kp.PrivateKey)

	cipher, err := Encrypt(pub, []byte("hello neko"))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	plain, err := Decrypt(priv, cipher)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if string(plain) != "hello neko" {
		t.Fatalf("plain = %q", plain)
	}
}

// TestSealUnseal 验证Seal Unseal 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestSealUnseal(t *testing.T) {
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := ParsePublicKey(kp.PublicKey)
	priv, _ := ParsePrivateKey(kp.PrivateKey)

	type payload struct {
		IP   string `json:"ip"`
		City uint16 `json:"city"`
	}
	env, err := Seal(pub, payload{IP: "1.2.3.4", City: 4401})
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if env.Msg == "" {
		t.Fatal("empty envelope msg")
	}
	var got payload
	if err := Unseal(priv, env, &got); err != nil {
		t.Fatalf("unseal: %v", err)
	}
	if got.IP != "1.2.3.4" || got.City != 4401 {
		t.Fatalf("got %+v", got)
	}
}

// TestUnsealErrors 验证Unseal Errors 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestUnsealErrors(t *testing.T) {
	kp, _ := GenerateKeyPair()
	priv, _ := ParsePrivateKey(kp.PrivateKey)
	var out map[string]any
	if err := Unseal(priv, nil, &out); err == nil {
		t.Fatal("expected error for nil envelope")
	}
	if err := Unseal(priv, &Envelope{Msg: ""}, &out); err == nil {
		t.Fatal("expected error for empty msg")
	}
	if err := Unseal(priv, &Envelope{Msg: "!!!not-base64"}, &out); err == nil {
		t.Fatal("expected error for bad cipher")
	}
}

// TestPlainEnvelope 验证Plain Envelope 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestPlainEnvelope(t *testing.T) {
	if PlainEnvelope("ok").Msg != "ok" {
		t.Fatal("plain envelope mismatch")
	}
}

// TestCheckTimestamp 验证Check Timestamp 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestCheckTimestamp(t *testing.T) {
	now := time.Now().Unix()
	if err := CheckTimestamp(now, 30*time.Second); err != nil {
		t.Fatalf("now should pass: %v", err)
	}
	old := time.Now().Add(-2 * time.Minute).Unix()
	if err := CheckTimestamp(old, 30*time.Second); err == nil {
		t.Fatal("old timestamp should fail")
	}
	if err := CheckTimestamp(0, 30*time.Second); err == nil {
		t.Fatal("zero timestamp should fail")
	}
	future := time.Now().Add(2 * time.Minute).Unix()
	if err := CheckTimestamp(future, 30*time.Second); err == nil {
		t.Fatal("future timestamp should fail")
	}
}

// TestFingerprint 验证Fingerprint 的行为。
//
// 前置条件：使用测试桩构造输入。
// 预期：所有断言通过且无错误返回。
func TestFingerprint(t *testing.T) {
	kp, _ := GenerateKeyPair()
	fp := Fingerprint(kp.PublicKey)
	if len(fp) != 8 {
		t.Fatalf("fingerprint len = %d, want 8", len(fp))
	}
	if Fingerprint("") != "" {
		t.Fatal("empty key fingerprint should be empty")
	}
}
