#!/usr/bin/env bash
# 注入结果核对脚本：nekotool verify 的封装（对应 docs/11-构建CLI.md 第 7 节、RULES V4）。
#
# 作用：在分发二进制前，确认三个产物均已注入非空 BuildConfigJSON 且版本一致。
# 本脚本不重新构建、不读取密钥内容，只调用 nekotool verify 并做产物存在性前置检查。
#
# 用法：
#   ./scripts/check-injection.sh [nekotool 二进制路径] [nekotool.yaml 路径]
# 默认：nekotool=./bin/nekotool，config=./nekotool.yaml
set -euo pipefail

TOOL="${1:-./bin/nekotool}"
CONFIG="${2:-./nekotool.yaml}"

if [[ ! -x "$TOOL" ]]; then
  echo "check-injection: nekotool not found or not executable: $TOOL" >&2
  echo "  build it first: go build -o ./bin/nekotool ./cmd/nekotool" >&2
  exit 1
fi
if [[ ! -f "$CONFIG" ]]; then
  echo "check-injection: config not found: $CONFIG" >&2
  exit 1
fi

echo "check-injection: verifying build artifacts with $TOOL"
"$TOOL" --config "$CONFIG" verify
echo "check-injection: OK"
