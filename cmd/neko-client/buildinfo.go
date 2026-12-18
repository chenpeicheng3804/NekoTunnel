// 本文件定义 neko-client 的编译期注入变量。
//
// 这些变量必须由 nekotool 通过 -ldflags -X 注入，包级 string 变量是 -X 的
// 唯一合法目标（常量不可注入）。运行时服务不读取配置文件，也不接受环境变量
// 覆盖；BuildConfigJSON 为空或非法时进程立即退出，不使用默认值兜底。
package main

var (
	// BuildConfigJSON 是 nekotool 注入的完整客户端配置 JSON。
	// 客户端只需公钥，不含任何私钥；结构定义见 internal/config.Config。
	BuildConfigJSON = ""

	// BuildVersion 是构建版本号，来自 nekotool.yaml 的 version。
	BuildVersion = "dev"

	// BuildTime 是构建时间，UTC RFC3339 格式。
	BuildTime = "unknown"
)
