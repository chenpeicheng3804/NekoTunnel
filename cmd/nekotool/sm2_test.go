// 本文件测试 PEM 编解码、私钥权限校验与密钥路径工具。
package main

import (
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nekotunnel/internal/crypto"
)

// TestEncodeDecodePEM 验证 PEM 编解码往返一致。
//
// 前置条件：合法的 base64(DER) 字符串（由 crypto.GenerateKeyPair 生成）。
// 预期：编码后再解码得到相同 base64 字符串，PEM 块类型正确。
func TestEncodeDecodePEM(t *testing.T) {
	pair, err := crypto.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pubPEM, err := encodePEM(publicPEMType, pair.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	blk, _ := pem.Decode(pubPEM)
	if blk == nil || blk.Type != publicPEMType {
		t.Fatalf("bad PEM block: %+v", blk)
	}
	if base64.StdEncoding.EncodeToString(blk.Bytes) != pair.PublicKey {
		t.Error("PEM round-trip mismatch")
	}
}

// TestEncodePEMInvalidBase64 验证非法 base64 返回错误。
func TestEncodePEMInvalidBase64(t *testing.T) {
	if _, err := encodePEM(publicPEMType, "!!!not-base64!!!"); err == nil {
		t.Fatal("want error for invalid base64")
	}
}

// TestDecodePEMNoBlock 验证非 PEM 文件返回错误。
func TestDecodePEMNoBlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.pem")
	_ = os.WriteFile(path, []byte("not a pem file"), 0o600)
	if _, err := decodePEM(path); err == nil {
		t.Fatal("want error for file without PEM block")
	}
}

// TestLoadKeysModeReject 验证私钥权限宽松时 loadKeys 拒绝读取。
//
// 前置条件：私钥文件权限 0644（不符合 0600）。
// 预期：loadKeys 返回权限错误，遵循 RULES C8。
func TestLoadKeysModeReject(t *testing.T) {
	dir := t.TempDir()
	cfg := &ToolConfig{Keys: KeysConfig{
		Dir: dir, PublicName: "pub.pem", PrivateName: "priv.pem",
	}}
	pair, _ := crypto.GenerateKeyPair()
	pubPEM, _ := encodePEM(publicPEMType, pair.PublicKey)
	privPEM, _ := encodePEM(privatePEMType, pair.PrivateKey)
	_ = os.WriteFile(filepath.Join(dir, "pub.pem"), pubPEM, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "priv.pem"), privPEM, 0o644)
	if _, _, err := loadKeys(cfg); err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("want mode error, got %v", err)
	}
}

// TestLoadKeysOK 验证权限正确时读取到公私钥。
func TestLoadKeysOK(t *testing.T) {
	dir := t.TempDir()
	cfg := &ToolConfig{Keys: KeysConfig{
		Dir: dir, PublicName: "pub.pem", PrivateName: "priv.pem",
	}}
	pair, _ := crypto.GenerateKeyPair()
	pubPEM, _ := encodePEM(publicPEMType, pair.PublicKey)
	privPEM, _ := encodePEM(privatePEMType, pair.PrivateKey)
	_ = os.WriteFile(filepath.Join(dir, "pub.pem"), pubPEM, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "priv.pem"), privPEM, 0o600)
	pub, priv, err := loadKeys(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if pub != pair.PublicKey || priv != pair.PrivateKey {
		t.Error("loaded keys mismatch")
	}
}

// TestWriteKeyFileForce 验证 writeKeyFile 的覆盖策略与权限。
//
// 输入：先写入文件，再分别以 force=false / force=true 调用。
// 预期：force=false 拒绝覆盖；force=true 覆盖成功且权限精确。
func TestWriteKeyFileForce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "priv.pem")
	if err := writeKeyFile(path, []byte("first"), 0o600, false); err != nil {
		t.Fatal(err)
	}
	if err := writeKeyFile(path, []byte("second"), 0o600, false); err == nil {
		t.Fatal("want overwrite rejection")
	}
	if err := writeKeyFile(path, []byte("second"), 0o600, true); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "second" {
		t.Errorf("content = %q", data)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want 600", info.Mode().Perm())
	}
}

// TestFingerprint 验证指纹为 8 位十六进制且同源密钥一致。
func TestFingerprint(t *testing.T) {
	pair, _ := crypto.GenerateKeyPair()
	fp := fingerprint(pair.PublicKey)
	if len(fp) != 8 {
		t.Fatalf("fingerprint len = %d, want 8", len(fp))
	}
	if fp != fingerprint(pair.PublicKey) {
		t.Error("same key should yield same fingerprint")
	}
}
