# NekoTunnel 构建与测试入口（对应 docs/11-构建CLI.md、docs/05-部署指南.md）。
#
# 常用流程：
#   make                      默认目标 all，一键构建全部三端（自动确保密钥存在）
#   make tool                 构建 nekotool 本身
#   make keygen               生成 SM2 密钥对（若已存在会拒绝覆盖，除非 --force）
#   make build                构建 client/server/tunnel 三端（自动确保密钥存在）
#   make build-client-all     仅构建 neko-client 的全部目标平台
#   make build-client-one P=linux/arm64   仅构建 neko-client 的单个平台
#   make verify               校验三端注入结果
#   make test                 全量测试
#   make bench CMD=conn10k    运行压测（需先启动服务）
#
# CONFIG 默认指向入库的占位符配置；本地真值可用：make CONFIG=./nekotool.local.yaml build
# neko-client 的平台列表在配置 services.client.platforms；命令行 --platform 可覆盖。
CONFIG ?= ./nekotool.yaml
TOOL   := ./bin/nekotool
BENCH  := ./deploy/bench
# 单平台目标默认 linux/amd64，可用 make build-client-one P=darwin/arm64 覆盖。
P      ?= linux/amd64

.PHONY: all help tool keygen ensure-keys build build-client build-client-all build-client-one \
        build-server build-tunnel verify test vet fmt check clean bench

# all 是默认目标：构建全部三个运行时服务（等价于 build）。
# 构建前自动确保密钥存在（缺失则生成、已存在则跳过），因此可一键构建。
all: build

# help 显示可用目标。
help:
	@echo "NekoTunnel targets:"
	@echo "  all            默认目标，构建 client/server/tunnel 全部服务"
	@echo "  tool           构建 nekotool 到 bin/"
	@echo "  keygen         生成 SM2 密钥对（已存在需 --force 覆盖）"
	@echo "  ensure-keys    密钥缺失则生成、已存在则跳过（build 自动依赖）"
	@echo "  build          构建 client/server/tunnel 三端"
	@echo "  build-client   仅构建 neko-client"
	@echo "  build-client-all  构建 neko-client 的全部目标平台（配置 platforms）"
	@echo "  build-client-one  构建 neko-client 单平台：make build-client-one P=linux/arm64"
	@echo "  build-server   仅构建 neko-server"
	@echo "  build-tunnel   仅构建 neko-tunnel"
	@echo "  verify         校验三端注入结果"
	@echo "  test           运行全量测试"
	@echo "  vet            静态检查"
	@echo "  fmt            格式化全部 Go 代码"
	@echo "  check          fmt + vet + test"
	@echo "  bench          压测：make bench CMD=conn10k|register|heartbeat"
	@echo "  clean          清理构建产物与密钥"

# tool 构建 nekotool 本身；-X 注入其版本信息。
tool:
	go build -o $(TOOL) ./cmd/nekotool

# keygen 依赖 tool，生成密钥对。
keygen: tool
	$(TOOL) --config $(CONFIG) keygen

# ensure-keys 在密钥缺失时自动生成，已存在则跳过（不覆盖，遵守 RULES C10）。
# 所有 build 目标依赖它，避免"先手动 keygen"的前置步骤。
ensure-keys: tool
	$(TOOL) --config $(CONFIG) --if-missing --quiet keygen

# build 一次构建三个运行时服务（配置与密钥在构建期注入）。
build: ensure-keys
	$(TOOL) --config $(CONFIG) build all

build-client: ensure-keys
	$(TOOL) --config $(CONFIG) build client

# build-client-all 显式使用配置中的 platforms 构建 neko-client。
build-client-all: ensure-keys
	$(TOOL) --config $(CONFIG) build client

# build-client-one 用 --platform 覆盖配置，只构建一个平台（产物仍带后缀）。
build-client-one: ensure-keys
	$(TOOL) --config $(CONFIG) --platform $(P) build client

build-server: ensure-keys
	$(TOOL) --config $(CONFIG) build server

build-tunnel: ensure-keys
	$(TOOL) --config $(CONFIG) build tunnel

# verify 核对三端产物注入结果。
verify: tool
	$(TOOL) --config $(CONFIG) verify

# fmt 格式化所有 Go 源码。
fmt:
	gofmt -w cmd/ internal/ deploy/

# vet 静态检查全部包。
vet:
	go vet ./...

# test 运行全量测试，90 秒超时防止挂死。
test:
	go test -timeout 90s ./...

# check 是提交前的组合检查。
check: fmt vet test

# bench 运行压测工具；通过 ARGS 传递额外参数，
# 例：make bench CMD=conn10k ARGS="-addr 127.0.0.1:1080 -total 10000 -workers 200"
CMD ?= conn10k
bench:
	go run $(BENCH) $(CMD) $(ARGS)

# clean 删除构建产物与密钥（密钥删除不可恢复，执行前请确认）。
clean:
	rm -rf bin/ keys/ logs/
	rm -f neko-client neko-server neko-tunnel nekotunnel-client nekotunnel-server nekotool
