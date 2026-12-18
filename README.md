# NekoTunnel

> **实现前必读：[RULES.md](RULES.md)** — 项目强制规则清单（配置注入、心跳、API、数据通道、验证口径）。

SOCKS5 代理池 × frp 内网穿透 —— 一条隧道，无限出口。

NekoTunnel 将分布在各地的出口节点，通过 frp 隧道注册到中心服务端，再由隧道网关聚合成统一代理入口，对外提供 HTTP / SOCKS5 双协议代理与按地域调度能力。

> **当前状态：文档阶段。** 代码尚未实现，本文档描述目标架构与实施计划。
>
> **实现立场：** 来源仓库仅作业务语义与协议参考，不作为实现蓝本；所有热路径按高性能目标重新设计，详见 [高性能设计](docs/07-高性能设计.md)。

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

| 组件 | 代码目录 | 来源仓库 | 语言 | 职责 |
|---|---|---|---|---|
| 客户端 | `cmd/neko-client` | [frp](https://github.com/fatedier/frp) | Go | 出口节点：起本地代理、探测地域、注册、frpc 穿透、心跳 |
| 服务端 | `cmd/neko-server` | [frp](https://github.com/fatedier/frp) | Go | 中心节点：frps、注册中心、Redis 目录、代理查询 API |
| 隧道端 | `cmd/neko-tunnel/` | [ProxyCat](https://github.com/honmashironeko/ProxyCat) | Go | 网关：双协议监听、代理池轮换、健康评分、Web 面板 |

## 核心能力（目标）

- **双协议入口** — 同一端口接受 HTTP 与 SOCKS5 请求，兼容主流工具
- **地域调度** — 按省/市编码选取出口，支持随机与优先级策略
- **动态注册** — 出口节点上线自动注册，下线自动注销，Redis TTL 兜底
- **隧道穿透** — frp TCP 隧道，token 认证 + TLS，无需公网出口 IP
- **分布式汇聚** — API 无状态多实例，nginx 七层汇聚，Redis 共享状态，可独立扩容 frps
- **健康轮换** — 按实时负载与失败占比轮换出口，坏出口自动淘汰与恢复
- **统一运维** — Web 面板管理配置、出口、名单与日志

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
| [API 设计](docs/09-API设计.md) | v1 资源化接口、统一响应、错误码、鉴权、增量变更、旧接口兼容映射 |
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
7. **平滑迁移** — 三端可独立运行，先兼容旧协议，再逐步切换

## 来源与致谢

本项目由 **CodeBuddy AI 助手（Tencent Hunyuan Hy）** 进行开发实现与持续维护，包括架构改造、配置持久化、面板交互、代理链路修复与文档整理。

协议与业务语义参考以下公开项目（不复用其热路径代码）：

- [frp](https://github.com/fatedier/frp) — 内网穿透能力
- [ProxyCat](https://github.com/honmashironeko/ProxyCat) — 隧道网关与代理池实现
