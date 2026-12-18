// 本文件实现 SM2 密钥的 PEM 编解码、私钥权限校验与指纹输出。
package main

import (
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"os"

	"nekotunnel/internal/crypto"
)

// publicPEMType / privatePEMType 是写入 PEM 文件使用的块类型。
//
// 虽然块类型写作 "SM2 PUBLIC KEY"，但块内容是 base64(DER) 解码后的 DER 字节，
// 由 internal/crypto 的 gmsm x509 函数生成，读回时再编码为 base64(DER) 注入配置。
const (
	publicPEMType  = "SM2 PUBLIC KEY"
	privatePEMType = "SM2 PRIVATE KEY"
)

// publicKeyPath / privateKeyPath 返回密钥文件的完整路径。
//
// 文件名来自 ToolConfig.KeysConfig；独立成函数是为了让 keygen 与 build 共用
// 同一套路径拼接逻辑，避免两处不一致导致读错密钥。
func publicKeyPath(cfg *ToolConfig) string  { return joinPath(cfg.Keys.Dir, cfg.Keys.PublicName) }
func privateKeyPath(cfg *ToolConfig) string { return joinPath(cfg.Keys.Dir, cfg.Keys.PrivateName) }

// joinPath 拼接目录与文件名，兼容 dir 以 "/" 结尾的情况。
func joinPath(dir, name string) string {
	if len(dir) > 0 && dir[len(dir)-1] == '/' {
		return dir + name
	}
	return dir + "/" + name
}

// encodePEM 把 base64(DER) 形式的密钥编码为 PEM 文本。
//
// 参数 base64DER 来自 crypto.GenerateKeyPair 的返回值；先 base64 解码为 DER，
// 再按 blockType 写入 PEM 块。返回错误说明传入的不是合法 base64。
func encodePEM(blockType, base64DER string) ([]byte, error) {
	der, err := base64.StdEncoding.DecodeString(base64DER)
	if err != nil {
		return nil, fmt.Errorf("decode key base64: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), nil
}

// decodePEM 读取 PEM 文件并还原为 base64(DER) 字符串。
//
// 参数 path 是 PEM 文件路径；函数忽略块类型，只取第一个 PEM 块的字节并
// 重新编码为 base64，供 crypto.ParsePublicKey / ParsePrivateKey 使用。
// 文件不存在、无 PEM 块或读取失败都返回错误。
func decodePEM(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read key %q: %w", path, err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return "", fmt.Errorf("no PEM block in %q", path)
	}
	return base64.StdEncoding.EncodeToString(block.Bytes), nil
}

// loadKeys 读取公钥与私钥，返回可直接注入配置的 base64(DER) 字符串。
//
// 供 build server / verify 使用：服务端需要密钥对，客户端只需公钥。
// 私钥文件权限非 0600 时拒绝读取，遵循 RULES C8。
func loadKeys(cfg *ToolConfig) (pub, priv string, err error) {
	if err := checkPrivateMode(privateKeyPath(cfg)); err != nil {
		return "", "", err
	}
	pub, err = decodePEM(publicKeyPath(cfg))
	if err != nil {
		return "", "", err
	}
	priv, err = decodePEM(privateKeyPath(cfg))
	if err != nil {
		return "", "", err
	}
	return pub, priv, nil
}

// checkPrivateMode 校验私钥文件权限必须为 0600。
//
// 文件不存在时返回 nil，交后续读取逻辑报错；权限宽松返回错误，
// 防止私钥被同机其他用户读取。对应 RULES C8。
func checkPrivateMode(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat private key: %w", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		return fmt.Errorf("private key %q mode is %o, want 600", path, perm)
	}
	return nil
}

// writeKeyFile 以指定权限写入密钥文件。
//
// 参数 force 为 false 且文件已存在时拒绝覆盖（RULES C10）；
// 为 true 时覆盖。目录不存在时创建，目录权限 0700。
// 写入后立即 chmod 确保权限精确，不受 umask 影响。
func writeKeyFile(path string, data []byte, mode os.FileMode, force bool) error {
	if !force {
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("key file %q already exists; use --force to overwrite", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("stat key file: %w", err)
		}
	}
	dir := dirOf(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create key dir: %w", err)
		}
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		return fmt.Errorf("write key file: %w", err)
	}
	if err := os.Chmod(path, mode); err != nil {
		return fmt.Errorf("chmod key file: %w", err)
	}
	return nil
}

// dirOf 返回路径的目录部分，兼容 "/" 分隔的简单路径。
func dirOf(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			if i == 0 {
				return "/"
			}
			return path[:i]
		}
	}
	return "."
}

// fingerprint 计算密钥的短指纹，仅用于日志展示。
//
// 复用 internal/crypto.Fingerprint，保证与服务端、客户端展示口径一致；
// 4 字节指纹只用于核对"两端是否同源"，不作为认证凭据。
func fingerprint(base64DER string) string {
	return crypto.Fingerprint(base64DER)
}
