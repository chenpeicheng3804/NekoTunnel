# NekoTunnel

> English version: [README.en.md](README.en.md) · [English documentation index](docs/en/)
>
> **实现前必读：[RULES.md](RULES.md)** — 项目强制规则清单（配置注入、心跳、API、数据通道、验证口径）。

SOCKS5 代理池 × frp 内网穿透 —— 一条隧道，无限出口。

NekoTunnel 将分布在各地的出口节点，通过 frp 隧道注册到中心服务端，再由隧道网关聚合成统一代理入口，对外提供 HTTP / SOCKS5 双协议代理与按地域调度能力。

> **当前状态：已实现。** 三端与构建 CLI 均已落地；业务配置由 `nekotool` 构建期注入，运行期代理配置与访问规则以 Redis 为真相源。
>
> **实现立场：** 参考项目仅用于对齐协议与业务语义，不复用其热路径代码；所有热路径按高性能目标重新设计，详见 [高性能设计](docs/07-高性能设计.md)。

## 架构总览

```mermaid
flowchart LR
    subgraph ExitNode["出口节点 · neko-client"]
        C1[本地代理 HTTP/SOCKS5]
        C2[出口 IP / 地域探测]
        C3[注册 + 心跳]
        C4[frpc]
        C1 --> C2 --> C3 --> C4
    end

    subgraph Center["中心节点 · 分布式"]
        N[Nginx API 汇聚]
        S1[neko-server-1]
        S2[neko-server-N]
        R[(Redis 共享状态)]
        F[frps 节点组]
        N --> S1
        N --> S2
        S1 --> R
        S2 --> R
    end

    subgraph Gateway["隧道网关 · neko-tunnel"]
        T1[HTTP/SOCKS5 监听]
        T2[代理池 + 健康评分]
        T3[Web 管理面板]
        T1 --> T2 --> T3
    end

    C4 -- 直连分配的 frps --> F
    C3 -- SM2 加密注册 --> N
    R -- 代理列表 API --> T2
```

## 三端职责

| 组件 | 代码目录 | 参考项目 | 语言 | 职责 |
|---|---|---|---|---|
| 客户端 | `cmd/neko-client` | [frp](https://github.com/fatedier/frp) | Go | 出口节点：起本地代理、探测地域、注册、frpc 穿透、心跳 |
| 服务端 | `cmd/neko-server` | [frp](https://github.com/fatedier/frp) | Go | 中心节点：frps、注册中心、Redis 目录、代理查询 API |
| 隧道端 | `cmd/neko-tunnel` | [ProxyCat](https://github.com/honmashironeko/ProxyCat) | Go | 网关：双协议监听、代理池轮换、健康评分、Web 面板 |

## 核心能力

- **双协议入口** — 同一端口接受 HTTP 与 SOCKS5 请求；出口链路先对出口本地代理发 HTTP CONNECT，再中继 TLS 裸字节
- **地域调度** — 按省/市编码选取出口，支持轮询与健康分加权两种模式
- **动态注册** — 出口节点上线自动注册，下线自动注销，Redis TTL 兜底
- **隧道穿透** — frp TCP 隧道，token 认证 + TLS，无需公网出口 IP
- **分布式汇聚** — API 无状态多实例，nginx 七层汇聚，Redis 共享状态，可独立扩容 frps
- **健康轮换** — 按实时负载与失败占比轮换出口，坏出口自动淘汰与恢复
- **运行期配置** — 代理配置与访问规则 Redis 优先、构建值兜底并写回，Pub/Sub + 30 秒定时兜底同步
- **统一运维** — Web 面板支持统计卡同页筛选、出口启停、代理配置、访问控制与实时日志复制

## 简易构建与部署

### 1. 构建

构建机要求 Go 1.23+ 与 GNU Make，在仓库根目录执行：

```bash
# 最小单机验证的构建期变量；生产按实际环境替换
export NEKO_API_DOMAIN='http://127.0.0.1:8080'
export NEKO_PROXY_PASS='<proxy-password>'
export NEKO_ADMIN_TOKEN='<admin-token>'
export NEKO_API_KEY='<api-key>'
export NEKO_REDIS_PASSWORD='<redis-password>'
export NEKO_REDIS_USERNAME='default'
export NEKO_TRUSTED_PROXIES='127.0.0.1/32'

# 自动构建 nekotool、补齐缺失密钥，并构建三端
make
make verify
```

产物：`bin/neko-client-<goos>-<goarch>`（按 `nekotool.yaml` 的平台列表）、`bin/neko-server`、`bin/neko-tunnel`、`bin/nekotool`。

> `NEKO_REDIS_USERNAME=default` 仅用于未配置 Redis ACL 的最小验证；生产应使用只读 `tunnel_sub` 与独立可写账号。`NEKO_TRUSTED_PROXIES` 生产应改为 nginx 实际网段。真值配置也可使用不入库的 `nekotool.local.yaml`。

### 2. 单机启动（最小验证）

```bash
# 1) Redis：密码与构建期 NEKO_REDIS_PASSWORD 一致；已有本地 Redis 可跳过
docker run -d --name neko-redis -p 6379:6379 redis:7-alpine \
  redis-server --requirepass "$NEKO_REDIS_PASSWORD"

# 2) 中心服务端：API :8080，frps :7000
./bin/neko-server

# 3) 隧道网关：代理 :1080，Web 面板 :8081
./bin/neko-tunnel

# 4) 出口客户端：Linux amd64 示例，跨平台按实际平台选择产物名
./bin/neko-client-linux-amd64
```

> `neko-tunnel` 不需要等待 `neko-server` 启动：未连接时面板显示“未连接”，后台按 `poll_interval` 自动重试，也可点击面板中的“重新连接”。跨机部署时 `NEKO_API_DOMAIN` 需改为客户端可达的服务端地址；服务端 frps 地址可通过 `NEKO_FRP_PUBLIC_ADDR` 启动时覆盖。

### 3. 验证

```bash
curl -x http://127.0.0.1:1080 https://api.ipify.org
curl -x socks5://127.0.0.1:1080 https://api.ipify.org
```

Web 面板：`http://127.0.0.1:8081`。更完整的部署顺序、Docker Compose、分布式汇聚与验收清单见 [部署指南](docs/05-部署指南.md) 和 [分布式部署](docs/08-分布式部署.md)。

构建期配置见 [nekotool.yaml](nekotool.yaml)；Docker Compose 已只读挂载宿主机 `/etc/localtime` 与 `/etc/timezone`。

## 文档导航

| 文档 | 内容 |
|---|---|
| [架构设计](docs/01-架构设计.md) | 系统拓扑、数据流、组件交互、网络与端口规划 |
| [组件说明](docs/02-组件说明.md) | 三端职责边界、源码映射、关键流程 |
| [接口协议](docs/03-接口协议.md) | 注册协议、代理查询 API、SM2 加密、frp 配置 |
| [配置参考](docs/04-配置参考.md) | 三端配置项、环境变量、样例文件 |
| [部署指南](docs/05-部署指南.md) | 环境要求、部署顺序、Docker Compose、验收检查 |
| [改造计划](docs/06-改造计划.md) | P0/P1/P2 改造清单、里程碑、验收标准 |
| [高性能设计](docs/07-高性能设计.md) | 性能目标、瓶颈分析、零拷贝/多路复用/内存索引等架构决策 |
| [分布式部署](docs/08-分布式部署.md) | 多实例无状态 API、nginx 汇聚、全局端口池、frps 独立扩展 |
| [API 设计](docs/09-API设计.md) | v1 资源化接口、统一响应、错误码、鉴权、增量变更、旧路径迁移对照 |
| [隧道端 Go 重构](docs/10-隧道端Go重构.md) | Go 重构方案、API + Pub/Sub 整合决策、能力对齐、配置迁移 |
| [构建 CLI](docs/11-构建CLI.md) | nekotool：SM2 密钥生成、客户端/服务端编译注入、校验 |
| [项目目录](docs/12-项目目录.md) | 完整目录树、模块职责、构建关系、module 边界与运行时不落盘原则 |
| [API 接口清单](docs/13-API接口清单.md) | 当前实现接口、请求/响应示例、鉴权与面板 API |

## 设计原则

1. **来源仅作参考** — 复用协议语义，不复用来源实现；热路径一律重新设计
2. **性能优先** — 零拷贝中继、隧道复用、内存索引、时间轮，目标见高性能设计文档
3. **无状态可水平扩展** — API 层不保留权威状态，Redis 为唯一真相源，nginx 统一汇聚
4. **全部配置构建注入** — 三个服务无运行时配置文件，完整配置由 `nekotool` 编译期固化；仅 `nekotool` 自身使用 `nekotool.yaml`
5. **协议清晰** — 注册协议、隧道协议、代理协议各自独立，边界明确
6. **故障收敛** — 心跳 + TTL + 主动探测三层兜底，避免僵尸出口
7. **清晰边界** — 服务端只注册 v1 接口，不保留旧路径兼容层；旧客户端由 nginx 转换或直接迁移

## 来源与致谢

本项目由 **CodeBuddy AI 助手（Tencent Hunyuan Hy）** 进行开发实现与持续维护，包括架构改造、配置持久化、面板交互、代理链路修复与文档整理。

协议与业务语义参考以下公开项目（不复用其热路径代码）：

- [frp](https://github.com/fatedier/frp) — 内网穿透能力
- [ProxyCat](https://github.com/honmashironeko/ProxyCat) — 隧道网关与代理池实现
