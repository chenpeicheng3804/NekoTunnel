// 本文件实现配置到 -ldflags -X 注入参数的转换。
package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

// injectPackage 是三个运行时服务的 -X 注入目标包名。
//
// 服务源码均为 package main，且通过 go build ./cmd/<service> 构建；
// linker 对主包变量的有效目标是 main.Var，而不是完整 import path。
// 使用完整 import path 时 -ldflags 看起来带了参数，但运行时变量仍为空。
const injectPackage = "main"

// injectSpec 描述一次注入所需的全部信息。
//
// pkg 是被注入的包名；运行时服务固定为 main；
// cfg 是服务配置 map，会被序列化为紧凑 JSON 注入 BuildConfigJSON；
// pub / priv 是 base64(DER) 密钥，按角色选择性写入 cfg；
// version / buildTime 是构建元数据。
type injectSpec struct {
	pkg       string
	cfg       map[string]any
	pub       string
	priv      string
	withPub   bool // client / server 需要注入公钥
	withPriv  bool // server 需要注入私钥
	version   string
	buildTime string
}

// buildConfigJSON 按角色把密钥并入配置并序列化为紧凑 JSON。
//
// 参数 cfg 会被浅拷贝后修改，不改动调用方的原始 map。
// client 注入 sm2_public_key；server 注入公钥与私钥；tunnel 不注入 SM2。
// 序列化失败（如含不可编码的值）返回错误。
func buildConfigJSON(spec injectSpec) (string, error) {
	merged := make(map[string]any, len(spec.cfg)+2)
	for k, v := range spec.cfg {
		merged[k] = v
	}
	if spec.withPub {
		merged["sm2_public_key"] = spec.pub
	}
	if spec.withPriv {
		merged["sm2_private_key"] = spec.priv
	}
	data, err := json.Marshal(merged)
	if err != nil {
		return "", fmt.Errorf("marshal config JSON: %w", err)
	}
	return string(data), nil
}

// quoteForX 把值转义为可安全嵌入 -ldflags 的形式。
//
// go build 的 -ldflags 按 shell 语义拆分参数，单引号包裹可保留 JSON 中的
// 空格与双引号，使 -X 的 value 被视为单个 token；值内部的单引号用
// '\” 惯用法转义，避免注入值被截断或重解释。
func quoteForX(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// injectArgs 生成 -ldflags 所需参数，形如：
//
//	-X 'pkg.BuildConfigJSON={...}' -X 'pkg.BuildVersion=v1' -X 'pkg.BuildTime=t'
//
// 返回切片为 "-X" 与带引号值交替排列，顺序稳定便于 verbose 输出与测试。
func injectArgs(spec injectSpec) ([]string, error) {
	configJSON, err := buildConfigJSON(spec)
	if err != nil {
		return nil, err
	}
	return []string{
		"-X", quoteForX(spec.pkg + ".BuildConfigJSON=" + configJSON),
		"-X", quoteForX(spec.pkg + ".BuildVersion=" + spec.version),
		"-X", quoteForX(spec.pkg + ".BuildTime=" + spec.buildTime),
	}, nil
}

// makeLDFlags 把 injectArgs 的输出拼成完整 -ldflags 字符串值。
//
// 返回值不含 "-ldflags" 标志本身，供 exec.Command 作为单个参数传入；
// go 工具会按 shell 引号规则还原每个 -X 的键值。
func makeLDFlags(args []string) string {
	return strings.Join(args, " ")
}
