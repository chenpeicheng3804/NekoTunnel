// 本文件提供 API 层的请求解码、密文判断与密钥包装等辅助函数。
package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"

	"github.com/tjfoc/gmsm/sm2"
)

type sm2PrivateKey struct{ key *sm2.PrivateKey }

func jsonDecode(r *http.Request, out any) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	return json.Unmarshal(body, out)
}

func jsonDecodeString(s string, out any) error {
	if s == "" {
		return nil
	}
	return json.Unmarshal([]byte(s), out)
}

func looksLikeCipher(s string) bool {
	if s == "ok" || s == "error" || s == "upperlimit" {
		return false
	}
	if _, err := base64.StdEncoding.DecodeString(s); err != nil {
		return false
	}
	return len(s) > 64
}
