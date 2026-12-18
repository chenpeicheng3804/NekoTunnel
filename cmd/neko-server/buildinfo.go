// 本文件定义 neko-server 的编译期注入变量。
//
// 这些变量必须由 nekotool 通过 -ldflags -X 注入，包级 string 变量是 -X 的
// 唯一合法目标（常量不可注入）。运行时服务不读配置文件；例外是
// NEKO_FRP_TOKEN / NEKO_FRP_PUBLIC_ADDR / NEKO_FRP_BIND_PORT 可按节点覆盖 frps token、对外地址与监听端口。
// BuildConfigJSON 为空或非法时进程立即退出，不使用默认值兜底。
package main

var (
	// BuildConfigJSON 是 nekotool 注入的完整服务端配置 JSON。
	// 含 SM2 密钥对等敏感信息，绝不应打印到日志。
	BuildConfigJSON = ""

	// BuildVersion 是构建版本号，来自 nekotool.yaml 的 version。
	BuildVersion = "dev"

	// BuildTime 是构建时间，UTC RFC3339 格式。
	BuildTime = "unknown"
)
