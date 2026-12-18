// 本文件定义 neko-tunnel 的编译期注入变量。
//
// 这些变量必须由 nekotool 通过 -ldflags -X 注入，包级 string 变量是 -X 的
// 唯一合法目标（常量不可注入）。网关不注入 SM2 密钥，通过 API Key 鉴权。
// 所有配置由编译期固化，运行时不读配置文件，也不接受环境变量覆盖。
package main

var (
	// BuildConfigJSON 是 nekotool 注入的完整网关配置 JSON。
	BuildConfigJSON = ""

	// BuildVersion 是构建版本号，来自 nekotool.yaml 的 version。
	BuildVersion = "dev"

	// BuildTime 是构建时间，UTC RFC3339 格式。
	BuildTime = "unknown"
)
