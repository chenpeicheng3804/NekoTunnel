// Package main 实现构建期工具 nekotool。
//
// nekotool 是 NekoTunnel 中唯一读取配置文件的程序：它读取根目录 nekotool.yaml，
// 展开其中的 ${VAR} 环境变量占位符，生成 SM2 密钥对，并把每个服务的完整配置
// 序列化后经 -ldflags -X 注入到三个运行时服务（client / server / tunnel）。
//
// 三个运行时服务本身不读取任何配置文件，配置在编译期固化；因此修改配置必须
// 重新构建。命令集见 docs/11-构建CLI.md，配置字段见 docs/04-配置参考.md。
//
// 本文件负责：配置结构定义、YAML 加载、环境变量展开、敏感信息检测与命令分发。
// 密钥生成在 keygen.go，配置注入在 inject.go，构建与校验在 build.go，
// PEM 编解码在 sm2.go。
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	yaml "go.yaml.in/yaml/v3"
)

// ToolVersion 是 nekotool 自身的版本号，可由 -ldflags -X 覆盖。
// 它是包级变量（而非 const），因为 -X 只能注入 string 类型的包级变量。
var ToolVersion = "dev"

// ToolConfig 是 nekotool.yaml 的完整结构。
//
// services 的键固定为 client / server / tunnel，分别对应三个运行时服务。
// 该结构只在构建期使用，不会被注入到服务二进制。
type ToolConfig struct {
	Version   string                   `yaml:"version"`    // 注入到三个服务的版本号
	Keys      KeysConfig               `yaml:"keys"`       // SM2 密钥目录与文件名
	OutputDir string                   `yaml:"output_dir"` // 构建产物输出目录
	Services  map[string]ServiceConfig `yaml:"services"`   // 三个服务的构建规格，键为角色名
}

// KeysConfig 描述 SM2 密钥的存放位置，keygen 与 build 共用。
type KeysConfig struct {
	Dir         string `yaml:"dir"`          // 密钥目录，如 ./keys
	PublicName  string `yaml:"public_name"`  // 公钥文件名，如 sm2_public.pem
	PrivateName string `yaml:"private_name"` // 私钥文件名，如 sm2_private.pem
}

// ServiceConfig 描述单个服务的构建规格。
type ServiceConfig struct {
	Binary    string         `yaml:"binary"`    // 产物文件名，如 neko-client
	Source    string         `yaml:"source"`    // Go 包路径，如 ./cmd/neko-client
	Config    map[string]any `yaml:"config"`    // 注入用的完整业务配置
	Platforms []string       `yaml:"platforms"` // 交叉编译目标，形如 linux/amd64；空表示宿主单平台
}

// envPattern 匹配 ${VAR} 与 ${VAR:-default} 两种占位符。
//
// 第一捕获组是变量名（大写字母、数字、下划线）；第二捕获组是可选的默认值，
// 用 :- 分隔。默认值为空也是合法的（等价于空串）。
// 自动生成的默认配置大量使用带默认值形式，确保配置开箱即用且仍可被环境变量覆盖。
var envPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

// platformList 实现 flag.Value，支持重复传入 --platform 或逗号分隔的多个值。
//
// 例如 --platform linux/amd64 --platform linux/arm64 与
// --platform linux/amd64,linux/arm64 等价。它只负责收集字符串，
// 合法性校验交给 build 包的 parsePlatform 统一处理。
type platformList []string

// String 实现 flag.Value：返回逗号分隔的当前值。
func (p *platformList) String() string { return strings.Join(*p, ",") }

// Set 实现 flag.Value：把本次传入的值按逗号拆分后追加。
func (p *platformList) Set(v string) error {
	for _, item := range strings.Split(v, ",") {
		if s := strings.TrimSpace(item); s != "" {
			*p = append(*p, s)
		}
	}
	return nil
}

// LoadConfig 读取并校验 nekotool.yaml。
//
// 参数 path 是配置文件路径；文件不存在、YAML 非法、存在未设置的 ${VAR}、
// 缺少 client/server/tunnel 任一服务、或配置中出现明文私钥时都返回错误。
//
// 流程：读文件 → 展开 ${VAR} → 明文私钥检测 → YAML 反序列化 → 必备服务校验。
// 返回的 ToolConfig 已完成变量展开，调用方可直接用于 keygen / build / verify。
func LoadConfig(path string) (*ToolConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	expanded, missing := expandEnv(raw)
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing env vars: %s", strings.Join(missing, ", "))
	}
	if hasPlainPrivateKey(expanded) {
		return nil, fmt.Errorf("plain private key detected in config; use ${VAR} placeholder")
	}
	var cfg ToolConfig
	if err := yaml.Unmarshal(expanded, &cfg); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	for _, role := range []string{"client", "server", "tunnel"} {
		if _, ok := cfg.Services[role]; !ok {
			return nil, fmt.Errorf("services.%s is required", role)
		}
	}
	return &cfg, nil
}

// expandEnv 把字节切片中的 ${VAR} 或 ${VAR:-default} 替换为环境变量的值。
//
// 参数 raw 是配置文件的原始字节。返回展开后的字节与缺失变量名列表：
//   - ${VAR}：变量完全未设置（os.LookupEnv 为 false）时记入缺失列表并保留原样；
//     变量存在但值为空是合法的，替换为空串。
//   - ${VAR:-default}：变量未设置或为空时使用 default，不记入缺失列表。
//     default 可为空（${VAR:-} 表示"缺失时用空串"）。该语法让自动生成的
//     默认配置既能用环境变量覆盖，又能开箱即用。
//   - 以 # 开头的整行注释不参与展开——配置文件常在注释中举例 ${VAR}，
//     若也当作占位符会误报"缺失变量"，导致合法配置无法加载。
//
// 这样构建机能一次性发现所有未提供的敏感变量，而不是构建到一半才失败。
func expandEnv(raw []byte) ([]byte, []string) {
	var missing []string
	seen := make(map[string]bool)
	lines := bytes.Split(raw, []byte("\n"))
	for i, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if bytes.HasPrefix(trimmed, []byte("#")) {
			continue
		}
		lines[i] = envPattern.ReplaceAllFunc(line, func(m []byte) []byte {
			groups := envPattern.FindSubmatch(m)
			name := string(groups[1])
			v := os.Getenv(name)
			// 捕获组 2 存在意味着写了 :-default；未设置或为空串都取默认值，
			// 与 shell 的 ${VAR:-default} 语义一致；即便默认值为空串也合法。
			if len(groups) > 2 && groups[2] != nil {
				if v == "" {
					return groups[2]
				}
				return []byte(v)
			}
			if _, ok := os.LookupEnv(name); ok {
				return []byte(v)
			}
			if !seen[name] {
				seen[name] = true
				missing = append(missing, name)
			}
			return m
		})
	}
	return bytes.Join(lines, []byte("\n")), missing
}

// hasPlainPrivateKey 检测 YAML 文本中是否出现 PEM 私钥头。
//
// 明文私钥一旦写入 nekotool.yaml 就可能被提交到仓库；构建期检测到
// "-----BEGIN ... PRIVATE KEY-----" 立即拒绝，强制使用 ${VAR} 占位符。
func hasPlainPrivateKey(raw []byte) bool {
	s := strings.ToUpper(string(raw))
	return strings.Contains(s, "-----BEGIN") && strings.Contains(s, "PRIVATE KEY-----")
}

// run 是命令分发的可测试入口。
//
// 参数 args 不含程序名；stdout/stderr 用于输出，便于测试捕获。
// 全局参数必须在子命令之前，例如 --config x.yaml build client。
// 未知命令或缺少必要参数返回错误，由 main 打印并退出非零码。
func run(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("nekotool", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "./nekotool.yaml", "配置文件路径")
	force := fs.Bool("force", false, "keygen 允许覆盖已有密钥")
	ifMissing := fs.Bool("if-missing", false, "keygen 密钥已存在时跳过（幂等，不覆盖）")
	verbose := fs.Bool("verbose", false, "输出详细构建命令")
	quiet := fs.Bool("quiet", false, "仅输出错误")
	var platforms platformList
	fs.Var(&platforms, "platform", "构建目标平台 GOOS/ARCH，可重复或逗号分隔；覆盖配置中的 platforms")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) == 0 {
		return fmt.Errorf("missing command: keygen | build | verify | version")
	}
	cmd := rest[0]
	if cmd == "version" {
		fmt.Fprintln(stdout, "nekotool", ToolVersion)
		return nil
	}
	// 先校验子命令与参数，避免非法调用（如 build 缺 target）触发配置创建。
	switch cmd {
	case "keygen", "verify":
	case "build":
		if len(rest) < 2 {
			return fmt.Errorf("build requires a target: client | server | tunnel | all")
		}
	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
	// 配置缺失时自动生成默认模板（含 ${VAR:-default}，开箱即用且可覆盖）。
	// 只创建、不覆盖已有文件；提示写到 stderr，避免污染 stdout 的机器可读输出。
	if _, err := ensureConfig(*configPath, stderr); err != nil {
		return err
	}
	cfg, err := LoadConfig(*configPath)
	if err != nil {
		return err
	}
	switch cmd {
	case "keygen":
		return Keygen(cfg, *force, *ifMissing, *quiet, stdout)
	case "build":
		return Build(cfg, rest[1], platforms, *verbose, *quiet, stdout, stderr)
	case "verify":
		return Verify(cfg, platforms, stdout)
	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
}

// main 是进程入口：调用 run，失败时打印错误并以非零码退出。
func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "nekotool:", err)
		os.Exit(1)
	}
}
