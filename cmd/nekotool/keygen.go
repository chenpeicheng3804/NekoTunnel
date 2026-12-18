// 本文件实现 nekotool keygen 命令：生成一对 SM2 密钥并按安全要求落盘。
package main

import (
	"fmt"
	"io"
	"os"

	"nekotunnel/internal/crypto"
)

// Keygen 生成 SM2 密钥对，写入配置的密钥目录。
//
// 参数：
//   - cfg：已加载的构建配置，提供密钥目录与文件名；
//   - force：是否允许覆盖已存在的密钥文件；
//   - ifMissing：为 true 时，若公私钥均已存在则直接成功退出（跳过生成），
//     用于 make all 等幂等构建场景；与 force 同时为 true 时 force 优先；
//   - quiet：为 true 时抑制摘要输出；
//   - out：摘要输出目标。
//
// 流程：调用 crypto.GenerateKeyPair → 编码为 PEM → 公钥以 0644、私钥以 0600 落盘。
// 输出只含路径与 8 位指纹，绝不打印密钥内容（RULES C9）。
// 任一步失败都返回错误，调用方应终止，不输出半成品密钥。
func Keygen(cfg *ToolConfig, force, ifMissing, quiet bool, out io.Writer) error {
	pubPath := publicKeyPath(cfg)
	privPath := privateKeyPath(cfg)
	incomplete := false
	if ifMissing && !force {
		if keysExist(pubPath, privPath) {
			// 已有一对完整密钥：跳过生成，避免覆盖导致已构建二进制的密钥失配（RULES C10）。
			return nil
		}
		// 只有一把密钥：需要重新生成一对配对密钥，允许覆盖以补齐。
		incomplete = true
	}
	writeForce := force || incomplete
	pair, err := crypto.GenerateKeyPair()
	if err != nil {
		return fmt.Errorf("generate sm2 key pair: %w", err)
	}
	pubPEM, err := encodePEM(publicPEMType, pair.PublicKey)
	if err != nil {
		return fmt.Errorf("encode public key: %w", err)
	}
	privPEM, err := encodePEM(privatePEMType, pair.PrivateKey)
	if err != nil {
		return fmt.Errorf("encode private key: %w", err)
	}
	if err := writeKeyFile(pubPath, pubPEM, 0o644, writeForce); err != nil {
		return err
	}
	if err := writeKeyFile(privPath, privPEM, 0o600, writeForce); err != nil {
		return err
	}
	if !quiet {
		fmt.Fprintln(out, "generated sm2 key pair")
		fmt.Fprintf(out, "  public : %s  (fingerprint: %s)\n", pubPath, fingerprint(pair.PublicKey))
		fmt.Fprintf(out, "  private: %s (fingerprint: %s, mode 0600)\n", privPath, fingerprint(pair.PrivateKey))
	}
	return nil
}

// keysExist 判断公私钥文件是否都存在且为普通文件。
//
// 只要有一个缺失就返回 false，触发重新生成。权限问题（如目录不可读）
// 按"不存在"处理，让后续 writeKeyFile 报出更明确的错误。
func keysExist(pubPath, privPath string) bool {
	for _, p := range []string{pubPath, privPath} {
		info, err := os.Stat(p)
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}
