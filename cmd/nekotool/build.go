// 本文件实现 nekotool build 与 verify 命令：调用 go build 注入配置并核对产物。
package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// execCommand 与 buildTimeNow 是包级函数变量，测试时可替换为桩，
// 避免真正执行 go build 依赖编译环境；生产运行时指向真实实现。
var (
	execCommand  = exec.Command
	buildTimeNow = func() string { return time.Now().UTC().Format(time.RFC3339) }
)

// buildRoles 定义 build all 的构建顺序。
// 顺序固定为 client → server → tunnel，便于日志阅读与故障定位。
var buildRoles = []string{"client", "server", "tunnel"}

// buildPlatform 描述一个交叉编译目标。
//
// GOOS / GOARCH 对应 go build 的同名环境变量；Name 是产物文件名后缀，
// 由 GOOS 与 GOARCH 拼接，Windows 目标额外补 .exe 扩展名。
type buildPlatform struct {
	GOOS   string
	GOARCH string
	Name   string // 产物后缀，如 linux-amd64、windows-arm64.exe
}

// parsePlatform 解析 "GOOS/GOARCH" 形式的平台字符串。
//
// 参数 s 形如 linux/amd64、darwin/arm64、windows/amd64。
// 用斜杠数量与非空校验保证格式合法；GOOS/GOARCH 只做基础字符校验，
// 具体取值是否受 Go 支持交由 go build 报错。
// 返回 buildPlatform，其 Name 用于产物命名（Windows 带 .exe）。
func parsePlatform(s string) (buildPlatform, error) {
	parts := strings.Split(strings.TrimSpace(s), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return buildPlatform{}, fmt.Errorf("invalid platform %q, want GOOS/GOARCH", s)
	}
	goos, arch := parts[0], parts[1]
	for _, r := range goos + arch {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			return buildPlatform{}, fmt.Errorf("invalid platform %q: bad character", s)
		}
	}
	name := goos + "-" + arch
	if goos == "windows" {
		name += ".exe"
	}
	return buildPlatform{GOOS: goos, GOARCH: arch, Name: name}, nil
}

// resolvePlatforms 决定一个服务的构建平台列表。
//
// 优先使用命令行覆盖 platforms（可重复 --platform）；为空时用配置中的
// Services[role].Platforms；两者都为空时返回单个宿主平台（runtime.GOOS/GOARCH），
// 保持单平台行为不变。重复平台去重，保持首次出现顺序。
func resolvePlatforms(cfg *ToolConfig, role string, override []string) ([]buildPlatform, error) {
	raw := override
	if len(raw) == 0 {
		raw = cfg.Services[role].Platforms
	}
	if len(raw) == 0 {
		hp, err := parsePlatform(runtime.GOOS + "/" + runtime.GOARCH)
		if err != nil {
			return nil, err
		}
		return []buildPlatform{hp}, nil
	}
	seen := make(map[string]bool, len(raw))
	out := make([]buildPlatform, 0, len(raw))
	for _, s := range raw {
		p, err := parsePlatform(s)
		if err != nil {
			return nil, err
		}
		key := p.GOOS + "/" + p.GOARCH
		if !seen[key] {
			seen[key] = true
			out = append(out, p)
		}
	}
	return out, nil
}

// outputPath 拼接产物路径：output_dir 下的二进制文件名。
func outputPath(cfg *ToolConfig, binary string) string {
	return joinPath(cfg.OutputDir, binary)
}

// platformOutputPath 为交叉编译目标生成带平台后缀的产物路径。
//
// 例如 output_dir/neko-client-linux-amd64、
// output_dir/neko-client-windows-amd64.exe。
func platformOutputPath(cfg *ToolConfig, binary string, p buildPlatform) string {
	return outputPath(cfg, binary+"-"+p.Name)
}

// Build 构建指定目标（client / server / tunnel / all）。
//
// 参数：
//   - target：角色名或 all；
//   - platforms：命令行 --platform 覆盖列表，为空则用各服务配置；
//   - verbose：打印完整 go build 命令；
//   - quiet：抑制进度输出；
//   - stdout/stderr：输出目标。
//
// 对每个服务按 resolvePlatforms 得到的平台列表逐一构建；未知目标或任一
// 平台失败都返回错误。单平台且未显式配置时产物名不带后缀，行为向后兼容。
func Build(cfg *ToolConfig, target string, platforms []string, verbose, quiet bool, stdout, stderr io.Writer) error {
	roles := buildRoles
	if target != "all" {
		if _, ok := cfg.Services[target]; !ok {
			return fmt.Errorf("unknown build target %q", target)
		}
		roles = []string{target}
	}
	for _, role := range roles {
		if err := buildOne(cfg, role, platforms, verbose, quiet, stdout, stderr); err != nil {
			return err
		}
	}
	return nil
}

// buildOne 构建单个服务的所有目标平台。
//
// 流程：按角色组装 injectSpec（client 注入公钥、server 注入密钥对、tunnel 不注入 SM2）
// → 生成一次 -ldflags → 对每个平台设置 GOOS/GOARCH/CGO_ENABLED=0 → go build →
// 输出到带平台后缀的路径。密钥校验按角色在循环外做一次即可。
func buildOne(cfg *ToolConfig, role string, override []string, verbose, quiet bool, stdout, stderr io.Writer) error {
	svc := cfg.Services[role]
	spec := injectSpec{
		pkg:       injectPackage,
		cfg:       svc.Config,
		version:   cfg.Version,
		buildTime: buildTimeNow(),
	}
	switch role {
	case "client":
		pub, _, err := loadKeys(cfg)
		if err != nil {
			return err
		}
		spec.pub, spec.withPub = pub, true
	case "server":
		pub, priv, err := loadKeys(cfg)
		if err != nil {
			return err
		}
		spec.pub, spec.priv = pub, priv
		spec.withPub, spec.withPriv = true, true
	case "tunnel":
		// 网关通过 API Key 鉴权，不注入 SM2 密钥。
	}
	args, err := injectArgs(spec)
	if err != nil {
		return fmt.Errorf("build %s: %w", role, err)
	}
	ldflags := makeLDFlags(args)
	plats, err := resolvePlatforms(cfg, role, override)
	if err != nil {
		return fmt.Errorf("build %s: %w", role, err)
	}
	multi := len(plats) > 1 || len(override) > 0 || len(svc.Platforms) > 0
	for _, p := range plats {
		out := outputPath(cfg, svc.Binary)
		if multi {
			out = platformOutputPath(cfg, svc.Binary, p)
		}
		if err := runBuild(ldflags, out, svc.Source, p, multi, verbose, stderr); err != nil {
			return fmt.Errorf("build %s (%s/%s): %w", role, p.GOOS, p.GOARCH, err)
		}
		if !quiet {
			fmt.Fprintf(stdout, "built %-6s %-22s -> %s (version %s)\n", role, p.GOOS+"/"+p.GOARCH, out, cfg.Version)
		}
	}
	return nil
}

// runBuild 执行单次 go build，注入 ldflags 并设置交叉编译环境变量。
//
// 参数 multi 表示是否为多平台模式：多平台时强制 CGO_ENABLED=0 以保证
// 交叉编译无需目标平台 C 工具链；单平台时沿用宿主默认环境。
// GOOS/GOARCH 通过 cmd.Env 注入，不清空宿主其他环境变量。
func runBuild(ldflags, out, source string, p buildPlatform, multi, verbose bool, stderr io.Writer) error {
	buildArgs := []string{"build", "-ldflags", ldflags, "-o", out, source}
	if verbose {
		fmt.Fprintf(stderr, "+ GOOS=%s GOARCH=%s go %s\n", p.GOOS, p.GOARCH, strings.Join(buildArgs, " "))
	}
	env := []string{"GOOS=" + p.GOOS, "GOARCH=" + p.GOARCH}
	if multi {
		env = append(env, "CGO_ENABLED=0")
	}
	return runGoWithEnv(env, buildArgs...)
}

// runGo 执行 go 子命令（宿主默认环境），返回合并的输出或错误。
func runGo(args ...string) error {
	return runGoWithEnv(nil, args...)
}

// runGoWithEnv 执行 go 子命令并追加指定的环境变量。
//
// 参数 env 形如 ["GOOS=linux","GOARCH=arm64"]，追加到 os.Environ() 之后；
// 同名变量以后者为准。抽取为独立函数便于测试桩捕获环境变量。
func runGoWithEnv(env []string, args ...string) error {
	cmd := execCommand("go", args...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// goVersionOutput 读取二进制的构建信息（go version -m）。
//
// 该命令输出含 -ldflags 中注入的 -X 变量，供 verify 核对注入结果。
func goVersionOutput(binary string) (string, error) {
	cmd := execCommand("go", "version", "-m", binary)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go version -m %q: %w", binary, err)
	}
	return string(out), nil
}

// hasMainInjection 检查 go version -m 输出是否含对 main 包变量的有效 -X 注入。
//
// 仅检查任意 ".BuildConfigJSON=" 是不够的：完整 import path 形式看似注入成功，
// 但 linker 不会改到主包变量。这里要求目标必须是 main.<name>=，并排除空值。
func hasMainInjection(out, name string) bool {
	key := "main." + name + "="
	idx := strings.Index(out, key)
	if idx < 0 {
		return false
	}
	value := strings.TrimSpace(out[idx+len(key):])
	value = strings.TrimLeft(value, "'\"")
	return value != "" && value != "''" && value != `""`
}

// Verify 校验所有服务产物的注入结果。
//
// 对每个服务的每个目标平台：确认产物存在、go version -m 可读、输出含
// main.BuildConfigJSON 与 main.BuildVersion 注入标记。platforms 为命令行覆盖，
// 为空时按各服务配置解析，与 Build 保持一致。
//
// 注意：go version -m 只能解析宿主可执行的 Go 二进制元数据，
// 跨架构产物同样可读该信息（不执行目标二进制），故多平台校验可直接进行。
func Verify(cfg *ToolConfig, platforms []string, stdout io.Writer) error {
	for _, role := range buildRoles {
		svc := cfg.Services[role]
		plats, err := resolvePlatforms(cfg, role, platforms)
		if err != nil {
			return fmt.Errorf("verify %s: %w", role, err)
		}
		multi := len(plats) > 1 || len(platforms) > 0 || len(svc.Platforms) > 0
		for _, p := range plats {
			binary := outputPath(cfg, svc.Binary)
			label := svc.Binary
			if multi {
				binary = platformOutputPath(cfg, svc.Binary, p)
				label = svc.Binary + "-" + p.Name
			}
			out, err := goVersionOutput(binary)
			if err != nil {
				return fmt.Errorf("verify %s: %w", label, err)
			}
			if !hasMainInjection(out, "BuildConfigJSON") {
				return fmt.Errorf("verify %s: BuildConfigJSON not injected into main package", label)
			}
			if !hasMainInjection(out, "BuildVersion") {
				return fmt.Errorf("verify %s: BuildVersion not injected into main package", label)
			}
			fmt.Fprintf(stdout, "%-28s : config injected, version %s\n", label, cfg.Version)
		}
	}
	return nil
}
