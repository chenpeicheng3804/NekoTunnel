// 本文件实现配置缺失时的自动生成逻辑。
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// defaultConfigTemplate 是配置不存在时自动生成的默认配置。
//
// 设计要点：
//   - 全部字段用 ${VAR:-default} 形式：既能用环境变量覆盖，又能开箱即用，
//     避免生成纯 ${VAR} 模板后立刻因缺失变量而失败（RULES C4/C12）；
//   - 不含任何 SM2 密钥或 PEM 内容：密钥由 keygen 生成并经 loadKeys 读取，
//     模板里的口令均为占位默认值，提示用户按环境修改；
//   - 三个服务齐全，满足 LoadConfig 的必备服务校验；
//   - client.platforms 给出常见出口节点架构，可按需删减。
const defaultConfigTemplate = `# NekoTunnel 构建配置（唯一入库的配置文件）。
#
# 约束（对应 RULES C4、docs/04-配置参考.md）：
#   - 本文件所有值用 ${VAR:-default} 占位：设置同名环境变量即覆盖，否则用默认值；
#   - 默认值为占位符（CHANGE_ME_* / example 域名），禁止明文密钥与生产地址，可安全入库；
#   - 构建期由 nekotool 展开环境变量后序列化注入三个服务，运行时服务不读本文件；
#   - 需要落地的真值请复制到 nekotool.local.yaml（不入库）并用 --config 指定。
#
# 用法：
#   nekotool --config ./nekotool.yaml keygen
#   nekotool --config ./nekotool.yaml build all
#   nekotool --config ./nekotool.yaml verify
version: ${NEKO_VERSION:-v1.0.0}

keys:
  dir: ${NEKO_KEYS_DIR:-./keys}
  public_name: sm2_public.pem
  private_name: sm2_private.pem

output_dir: ${NEKO_OUTPUT_DIR:-./bin}

services:
  client:
    binary: neko-client
    source: ./cmd/neko-client
    # neko-client 部署在异构出口节点，默认交叉编译这些平台。
    # 产物为 neko-client-<GOOS>-<GOARCH>（Windows 带 .exe）。
    # 可用 nekotool --platform <GOOS/ARCH> build client 覆盖本列表。
    platforms:
      - linux/amd64
      - linux/arm64
      - linux/arm
      - windows/amd64
      - darwin/amd64
      - darwin/arm64
    config:
      api_domain: ${NEKO_API_DOMAIN:-https://rpa-tools.example.com}
      proxy_user: ${NEKO_PROXY_USER:-neko}
      proxy_password: ${NEKO_PROXY_PASS:-CHANGE_ME_PROXY_PASS}
      local_addr: 127.0.0.1
      port_range: ${NEKO_CLIENT_PORT_RANGE:-20000-20100}
      heartbeat_interval: 20s
      register_retries: 3
      log_level: info

  server:
    binary: neko-server
    source: ./cmd/neko-server
    config:
      frp_bind_addr: 0.0.0.0
      frp_bind_port: 7000
      # frps token 默认启动时生成，地址与端口默认探测网卡 IP。
      # frp_token / frp_public_addr / frp_bind_port 可在每个 server 节点运行时用
      # NEKO_FRP_TOKEN / NEKO_FRP_PUBLIC_ADDR / NEKO_FRP_BIND_PORT 覆盖。
      # 每个 server 默认各自启用独立 frps；多实例用 NEKO_INSTANCE_ID 区分。
      # instance_id 留空时由 server 按 (frps 地址, 端口) 自动派生稳定唯一的 ID。
      remote_port_range: 18000-19000
      redis_addr: ${NEKO_REDIS_ADDR:-127.0.0.1:6379}
      redis_password: ${NEKO_REDIS_PASSWORD:-}
      redis_db: ${NEKO_REDIS_DB:-0}
      # Redis 逻辑库，默认 0；server 与 tunnel 必须配置相同值。
      proxy_user: ${NEKO_PROXY_USER:-neko}
      proxy_password: ${NEKO_PROXY_PASS:-CHANGE_ME_PROXY_PASS}
      heartbeat_timeout: 60s
      proxy_ttl: 60s
      timestamp_skew: 30s
      admin_token: ${NEKO_ADMIN_TOKEN:-CHANGE_ME_ADMIN_TOKEN}
      api_key: ${NEKO_API_KEY:-CHANGE_ME_API_KEY}
      instance_id: ${NEKO_INSTANCE_ID:-}
      trusted_proxies: ${NEKO_TRUSTED_PROXIES:-10.0.0.0/8}
      cache_ttl: 5s
      pubsub_channel: ${NEKO_PUBSUB_CHANNEL:-nekotunnel:changes}
      health_path: /healthz
      # 注册日志目录：register.log 记录节点注册/注销/心跳异常，默认 logs。
      log_dir: logs

  tunnel:
    binary: neko-tunnel
    source: ./cmd/neko-tunnel
    config:
      listen_addr: :1080
      pool_source: api
      api_url: ${NEKO_TUNNEL_API_URL:-http://127.0.0.1:8080/api/v1}
      api_key: ${NEKO_API_KEY:-CHANGE_ME_API_KEY}
      proxy_user: ${NEKO_PROXY_USER:-neko}
      proxy_password: ${NEKO_PROXY_PASS:-CHANGE_ME_PROXY_PASS}
      whitelist: []
      blacklist_cidr: []
      bypass: []
      # 运行日志目录：access.log（每次请求成败/出口/目标/耗时）、proxy.log（出口选择/拨号）、
      # register.log（节点注册/注销，由 server 写）均落在此目录，默认 logs。
      log_dir: logs
      panel_addr: :8081
      language: zh
      theme: auto
      poll_interval: 5s
      pubsub_enabled: true
      redis_addr: ${NEKO_REDIS_ADDR:-127.0.0.1:6379}
      redis_db: ${NEKO_REDIS_DB:-0}
      # Redis 逻辑库，默认 0；server 与 tunnel 必须配置相同值。
      redis_username: ${NEKO_REDIS_USERNAME:-tunnel_sub}
      redis_password: ${NEKO_REDIS_PASSWORD:-}
      # 访问控制规则持久化专用可写账号（需 GET/SET/PUBLISH/SUBSCRIBE 权限），
      # 必须与上面只读的 tunnel_sub 分离；留空时用 default 用户。
      access_redis_username: ${NEKO_ACCESS_REDIS_USERNAME:-}
      access_redis_password: ${NEKO_ACCESS_REDIS_PASSWORD:-}
      pubsub_channel: ${NEKO_PUBSUB_CHANNEL:-nekotunnel:changes}
`

// ensureConfig 在配置文件不存在时自动写入默认模板。
//
// 参数：
//   - path：配置文件路径（--config 指定，默认 ./nekotool.yaml）；
//   - out：提示信息输出目标（run 传入 stderr）。
//
// 行为：
//   - 文件已存在：不做任何修改，直接返回 nil（绝不覆盖用户配置）；
//   - 文件不存在：创建父目录（0700）并以 0600 权限写入默认模板，打印一行提示；
//   - 其他 stat 错误（如权限不足）：返回错误。
//
// 返回 created 便于调用方与测试确认是否真的创建了文件。
func ensureConfig(path string, out io.Writer) (created bool, err error) {
	_, statErr := os.Stat(path)
	if statErr == nil {
		return false, nil
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		return false, fmt.Errorf("stat config %q: %w", path, statErr)
	}
	dir := dirOf(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return false, fmt.Errorf("create config dir %q: %w", dir, err)
		}
	}
	if err := os.WriteFile(path, []byte(defaultConfigTemplate), 0o600); err != nil {
		return false, fmt.Errorf("write default config %q: %w", path, err)
	}
	fmt.Fprintf(out, "nekotool: config %q not found, generated a default template; review it before production use\n", path)
	return true, nil
}
