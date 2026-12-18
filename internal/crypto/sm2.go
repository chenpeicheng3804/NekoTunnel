// Package crypto 实现 SM2 信封加解密、密钥编解码与时间窗校验。
//
// 本包是控制面安全的基础：客户端用公钥把业务 JSON 加密成 Envelope，
// 服务端用私钥解密；响应也用同样的信封机制。密钥以 base64(DER) 字符串
// 形式经构建注入（见 config），运行时不读密钥文件。
//
// 密文采用 C1C3C2  ASN1 之外的字节序（gmsm 的 sm2.C1C3C2），
// 与来源系统约定保持一致。信封本身只用 base64 编码密文，
// 外层 JSON 结构为 {"Msg":"<base64>"}。
package crypto

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/tjfoc/gmsm/sm2"
	gmsmx509 "github.com/tjfoc/gmsm/x509"
)

// Envelope 是控制面统一请求/响应信封。
//
// Msg 字段的语义有两种：
//   - 加密请求：base64 编码的 SM2 密文，解密后是业务 JSON；
//   - 明文响应/兼容：直接是 "ok" / "error" 等短文本。
//
// 服务端解析时先用 looksLikeCipher（api 包）判断，再决定走解密还是明文路径。
type Envelope struct {
	Msg string `json:"Msg"`
}

// KeyPair 保存一对 base64 编码的 SM2 密钥，便于构建期注入 JSON。
//
// PublicKey / PrivateKey 都是 base64(DER)：
//   - 公钥用 gmsm x509.MarshalSm2PublicKey 生成；
//   - 私钥用 gmsm x509.MarshalSm2PrivateKey(key, nil) 生成（未加密的 PKCS8）。
//
// 调用方不要把 PrivateKey 写入日志或注入到客户端二进制。
type KeyPair struct {
	PublicKey  string // 公钥 base64(DER)，可安全分发给客户端与网关
	PrivateKey string // 私钥 base64(DER)，仅服务端与 nekotool 构建环境持有
}

// GenerateKeyPair 生成 SM2 密钥对并返回 base64(DER) 表示。
//
// 无参数；使用 crypto/rand 作为随机源。
// 返回 KeyPair，两个字段均非空；任何一步序列化失败都返回错误，
// 调用方（nekotool keygen）应终止而不是输出半成品密钥。
func GenerateKeyPair() (*KeyPair, error) {
	priv, err := sm2.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate sm2 key: %w", err)
	}
	privDER, err := gmsmx509.MarshalSm2PrivateKey(priv, nil)
	if err != nil {
		return nil, fmt.Errorf("marshal private key: %w", err)
	}
	pubDER, err := gmsmx509.MarshalSm2PublicKey(&priv.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("marshal public key: %w", err)
	}
	return &KeyPair{
		PrivateKey: base64.StdEncoding.EncodeToString(privDER),
		PublicKey:  base64.StdEncoding.EncodeToString(pubDER),
	}, nil
}

// ParsePrivateKey 从 base64(DER) 或 hex 字符串解码 SM2 私钥。
//
// 参数 s 支持：
//   - base64 编码的 PKCS8 DER（nekotool 生成的标准格式）；
//   - hex 编码的 DER；
//   - 32 字节的原始 D 值 hex（兼容旧系统硬编码格式）。
//
// 返回 *sm2.PrivateKey；若格式都不匹配则返回错误。
// 注意：原始 D 值形式会构造一条 sm2.P256Sm2() 曲线上的公钥，
// 调用方需保证该 D 值与对端公钥匹配。
func ParsePrivateKey(s string) (*sm2.PrivateKey, error) {
	raw, err := decodeKey(s)
	if err != nil {
		return nil, err
	}
	if priv, err := gmsmx509.ParsePKCS8PrivateKey(raw, nil); err == nil {
		return priv, nil
	}
	if len(raw) == 32 {
		return &sm2.PrivateKey{
			PublicKey: sm2.PublicKey{Curve: sm2.P256Sm2()},
			D:         new(big.Int).SetBytes(raw),
		}, nil
	}
	return nil, errors.New("parse private key failed")
}

// ParsePublicKey 从 base64(DER) 或 hex 字符串解码 SM2 公钥。
//
// 参数 s 支持 base64 / hex / 原始字节串，先用 decodeKey 统一解码为 DER。
// 使用 gmsm 专用的 ParseSm2PublicKey（而非通用 x509.ParsePKIXPublicKey），
// 因为后者的 SM2 曲线 OID 兼容性问题曾导致解析失败。
// 返回 *sm2.PublicKey；格式非法或非 SM2 公钥时返回错误。
func ParsePublicKey(s string) (*sm2.PublicKey, error) {
	raw, err := decodeKey(s)
	if err != nil {
		return nil, err
	}
	pub, err := gmsmx509.ParseSm2PublicKey(raw)
	if err != nil {
		return nil, fmt.Errorf("parse public key: %w", err)
	}
	return pub, nil
}

// decodeKey 把字符串形式的密钥统一解码为字节。
//
// 依次尝试 base64、hex；都失败时把字符串本身当原始字节返回。
// 这样兼容三种注入来源：nekotool 生成的 base64、手工填写的 hex、以及原始字节。
// 空字符串返回错误，避免下游拿到空密钥后产生难以定位的解密失败。
func decodeKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("empty key")
	}
	if raw, err := base64.StdEncoding.DecodeString(s); err == nil && len(raw) > 0 {
		return raw, nil
	}
	if raw, err := hex.DecodeString(s); err == nil && len(raw) > 0 {
		return raw, nil
	}
	return []byte(s), nil
}

// Encrypt 用 SM2 公钥加密明文，返回 base64 编码的密文。
//
// 参数：
//   - pub：对端公钥，由 ParsePublicKey 得到；不能为 nil；
//   - plaintext：任意字节，通常是业务 JSON。
//
// 使用 C1C3C2 字节序，与来源系统和旧客户端兼容。
// 返回 base64 字符串可直接放入 Envelope.Msg。
// 加密失败（如公钥无效）时返回包装后的错误。
func Encrypt(pub *sm2.PublicKey, plaintext []byte) (string, error) {
	cipher, err := sm2.Encrypt(pub, plaintext, rand.Reader, sm2.C1C3C2)
	if err != nil {
		return "", fmt.Errorf("sm2 encrypt: %w", err)
	}
	return base64.StdEncoding.EncodeToString(cipher), nil
}

// Decrypt 用 SM2 私钥解密 base64 密文。
//
// 参数 cipherB64 是 Envelope.Msg 的值。先 base64 解码，
// 再用 sm2.Decrypt 以 C1C3C2 形式解密。
// 返回明文字节；密文格式错误或密钥不匹配都返回错误，
// 调用方不应把错误细节暴露给客户端（防止侧信道）。
func Decrypt(priv *sm2.PrivateKey, cipherB64 string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(cipherB64)
	if err != nil {
		return nil, fmt.Errorf("decode cipher: %w", err)
	}
	plain, err := sm2.Decrypt(priv, raw, sm2.C1C3C2)
	if err != nil {
		return nil, fmt.Errorf("sm2 decrypt: %w", err)
	}
	return plain, nil
}

// Seal 将任意结构体序列化为 JSON 后用公钥加密，生成完整信封。
//
// 参数：
//   - pub：接收方公钥；
//   - v：任意可 JSON 序列化的业务结构（如 registerReq）。
//
// 返回 *Envelope，其 Msg 为 base64 密文。
// 序列化失败（如含 chan 字段）或加密失败都返回错误。
// 客户端发送请求时用本函数，调用方无需手工处理 JSON 与 base64。
func Seal(pub *sm2.PublicKey, v any) (*Envelope, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("marshal payload: %w", err)
	}
	msg, err := Encrypt(pub, data)
	if err != nil {
		return nil, err
	}
	return &Envelope{Msg: msg}, nil
}

// Unseal 解封信封到目标结构体，是 Seal 的逆操作。
//
// 参数：
//   - priv：本地私钥；
//   - env：收到的信封；nil 或 Msg 为空都会返回错误；
//   - out：接收结果的指针，必须是可 json.Unmarshal 的目标。
//
// 流程：base64 解码 → SM2 解密 → JSON 反序列化。
// 任一步失败都返回错误；服务端应据此返回 1001 参数错误，
// 而不是把解密失败细节回显给调用方。
func Unseal(priv *sm2.PrivateKey, env *Envelope, out any) error {
	if env == nil || env.Msg == "" {
		return errors.New("empty envelope")
	}
	plain, err := Decrypt(priv, env.Msg)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(plain, out); err != nil {
		return fmt.Errorf("unmarshal payload: %w", err)
	}
	return nil
}

// PlainEnvelope 用明文消息生成信封，供旧系统的 ok/error 响应兼容使用。
//
// 参数 msg 原样放入 Envelope.Msg，不做加密或编码。
// 仅在响应侧使用；请求侧一律加密，避免明文泄露出口 IP 与凭证。
func PlainEnvelope(msg string) *Envelope { return &Envelope{Msg: msg} }

// CheckTimestamp 校验请求时间戳是否在允许窗口内，防止重放攻击。
//
// 参数：
//   - ts：Unix 秒级时间戳，来自请求体；
//   - skew：允许的最大时间偏差，配置默认 30s。
//
// 校验逻辑：ts <= 0 直接拒绝；否则计算与当前时间的绝对差，
// 超过 skew 返回错误（过去和未来都拒绝）。
// 服务端在解密后、业务处理前调用本函数。
func CheckTimestamp(ts int64, skew time.Duration) error {
	if ts <= 0 {
		return errors.New("invalid timestamp")
	}
	diff := time.Since(time.Unix(ts, 0))
	if diff < 0 {
		diff = -diff
	}
	if diff > skew {
		return fmt.Errorf("timestamp out of window: %v > %v", diff, skew)
	}
	return nil
}

// Fingerprint 计算密钥的短指纹，仅用于日志展示，不能用于安全校验。
//
// 参数 s 是 base64/hex/原始密钥串，经 decodeKey 解码后取 SHA256 前 4 字节，
// 返回 8 位十六进制字符串。空或非法输入返回空串。
// 4 字节有碰撞风险，只用于运维核对"两端密钥是否同源"，
// 不可作为身份认证的凭据。
func Fingerprint(s string) string {
	raw, err := decodeKey(s)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:4])
}
