# NekoTunnel 编码助手指南（AGENTS.md）

本文件面向在本仓库中工作的 AI 编码助手与开发者，说明项目现状、目录边界、强制编码约定与验证流程。
它只提供"如何在此仓库工作"的导航与提醒，**完整强制规则以 [RULES.md](RULES.md) 为准**，架构背景以 [docs/](docs/) 专题文档为准。

---

## 1. 开始工作前必读

按顺序阅读，避免与既有设计冲突：

1. [RULES.md](RULES.md) — 强制规则清单（MUST / SHOULD / MAY），任何代码不得违反
2. [README.md](README.md) — 项目定位、三端职责、文档导航
3. [docs/12-项目目录.md](docs/12-项目目录.md) — 目录树、module 边界、构建关系
4. 与任务相关的专题文档（见 [文档索引](#7-文档索引)）

> 若发现 RULES.md 与专题文档冲突，以专题文档为准，并同步修正 RULES.md（RULES.md「规则维护」章节）。

---

## 2. 项目定位

SOCKS5 代理池 × frp 内网穿透：出口节点（`neko-client`）经 frp 注册到中心服务端（`neko-server`），
由隧道网关（`neko-tunnel`）聚合成统一 HTTP / SOCKS5 代理入口，并提供按地域调度与 Web 管理面板。

四个程序同属**单一 Go module**（`module nekotunnel`）：

| 程序 | 入口目录 | 角色 | 当前状态 |
|---|---|---|---|
| `neko-client` | `cmd/neko-client/` | 出口节点：本地代理 + frpc + 注册心跳 | 待实现 |
| `neko-server` | `cmd/neko-server/` | 中心节点：frps + 注册中心 + 查询 API | 待实现 |
| `neko-tunnel` | `cmd/neko-tunnel/` | 网关：双协议入口 + 出口池 + 面板 | 待实现 |
| `nekotool` | `cmd/nekotool/` | 构建期工具：生成密钥、编译注入、校验 | 待实现 |

**实现进度（以实际代码为准）**：根 `internal/` 下 12 个核心包及其测试已完成，`go test ./...` 通过；
`cmd/` 四个入口、`deploy/`、`scripts/`、`Makefile`、`nekotool.yaml` 等尚待实现。
`docs/12-项目目录.md` 中的 `[待实现]` 标记尚未随实现同步更新，判断进度请先看文件系统。

---

## 3. 目录边界（必须遵守）

```text
NekoTunnel/
├── cmd/                              四个可执行程序入口
│   ├── neko-client/
│   │   ├── main.go                    出口节点进程
│   │   └── buildinfo.go               编译期注入变量（BuildConfigJSON / 版本）
│   ├── neko-server/
│   │   ├── main.go                    中心节点进程（frps + API + frps 自注册）
│   │   ├── backend.go                 api.Backend 组合层（含 frps 负载选择）
│   │   ├── frpsstore.go               frps 节点注册表（Redis 注册/续期/列表）
│   │   ├── nodestore.go               registry.Store 的 Redis 适配 + 按实例端口池
│   │   ├── runtime.go                 frps token/地址/端口运行时解析
│   │   └── buildinfo.go               编译期注入变量
│   ├── neko-tunnel/                   网关进程，二进制 neko-tunnel
│   │   ├── main.go
│   │   ├── buildinfo.go               编译期注入变量
│   │   └── web/                       前端静态资源（复用 ProxyCat，embed.FS 打包）
│   └── nekotool/
│       ├── main.go                    命令分发与配置加载
│       ├── keygen.go                  SM2 密钥对生成
│       ├── build.go                   go build -ldflags 封装
│       ├── inject.go                  配置序列化与注入
│       └── sm2.go                     密钥读写与指纹计算
├── internal/                         四个程序共享代码（唯一位置）
│   ├── config/                        解析并校验注入的 BuildConfigJSON
│   ├── crypto/                        SM2 加解密信封
│   ├── frp/                           frpc / frps 封装、端口池交互
│   ├── proxy/                         代理监听与中继：客户端本地 HTTP / 网关双协议
│   ├── pool/                          出口池、就绪队列、健康评分、自动扩容
│   ├── sync/                          API 增量拉取 + Redis Pub/Sub 通知
│   ├── access/                        认证、IP 黑白名单、绕过名单
│   ├── stats/                         访问记录、域名统计
│   ├── panel/                         面板后端 API + embed 静态资源
│   ├── registry/                      注册、心跳、注销、TTL 时间轮
│   ├── store/                         Redis 状态层、内存缓存、Pub/Sub
│   └── api/                           API v1 handlers
├── deploy/                            docker-compose、Dockerfile、nginx、bench
├── scripts/                           运维脚本
├── docs/                              12 篇专题文档
├── nekotool.yaml                      唯一配置文件（可入库，只含 ${VAR} 占位符）
├── RULES.md                           强制规则清单
└── AGENTS.md                          本文件
```

边界规则（详见 RULES.md 第 2 节）：

- **D1** 程序入口只能放 `cmd/`，四个入口固定命名。
- **D2** 可复用代码只能在根 `internal/`；禁止 `cmd/neko-tunnel/internal/` 或任何独立 module。
- **D3** 客户端与网关共用 `internal/proxy`，按角色在实现层区分，**不拆目录、不建 `clientproxy` 包**。
- **D4** 网关前端资源放 `cmd/neko-tunnel/web/`，由 `main.go` 用 `embed.FS` 打包。
- **D5** 网关专用包（`pool` / `sync` / `access` / `stats` / `panel`）只在网关侧引用。

---

## 4. 编码约定（强制）

### 4.1 详细中文注释

RULES.md 的 **G5 / G6** 要求所有代码（含后续新增与修改）必须有**详细中文注释**，
不仅说明"是什么"，还要说明"为什么"和"怎么用"，注释不达标不得提交。
完整规范与示例见 RULES.md「代码注释规范（详细）」章节。要点：

- **包注释**：职责、系统位置、协作对象、适用场景。
- **导出符号**：以标识符名开头；说明用途、参数、返回值、错误条件、并发安全性、前置条件、副作用。
- **常量 / 变量 / 字段**：用途、单位或格式、取值或默认值来源、空值语义、字段关系。
- **分支 / 循环 / 状态转换**：为何这样判断、处理什么场景、边界条件。
- **并发 / 锁 / 原子操作**：保护什么数据、同步方式、锁顺序。
- **测试**：测试目标、前置条件、输入、预期行为、覆盖的关键分支（推荐"场景 / 前置 / 预期"三段式）。
- **禁止**：仅重复函数名的套话（如 `// Get 获取数据`）、与代码不符的描述。

### 4.2 测试配套

- 每个实现文件必须有配套测试文件（`xxx.go` → `xxx_test.go`）。
- 新增或修改行为时必须同步补充或更新测试。
- 测试注释同样遵守 4.1 的详细规范。

### 4.3 风格

- 使用 `gofmt` 统一格式；导出符号必须可被 `go vet` 检查通过。
- 热路径遵循 RULES.md 第 8 节：零拷贝中继、`sync.Pool` 缓冲区、时间轮、原子计数、O(1) 就绪队列。

---

## 5. 配置与构建注入（易错点）

这是本仓库最容易被改错的设计，务必遵守 RULES.md 第 3 节：

- 三个运行时服务（client / server / tunnel）**不读取配置文件**；client/tunnel 不接受运行时环境变量覆盖，server 仅允许 `NEKO_FRP_TOKEN` / `NEKO_FRP_PUBLIC_ADDR` / `NEKO_FRP_BIND_PORT` / `NEKO_INSTANCE_ID` 覆盖 frps token、对外地址、监听端口与实例 ID。
- 全部业务配置由 `nekotool` 通过 `-ldflags -X BuildConfigJSON` 在**编译期注入**；
  `-X` 只能注入 `string` 类型的**包级变量**（不能是 `const`），主包目标必须是 `main.<Var>`。
- 服务启动时解析并校验 `BuildConfigJSON`，失败立即退出，**不使用默认值兜底**。
- 唯一配置文件是根目录 `nekotool.yaml`，敏感项用 `${VAR}` 占位符，**禁止明文密钥**；
  本地真值可放 `nekotool.local.yaml`（不入库）。
- SM2 密钥由 `nekotool` 从 `keys.dir` 读取并注入，配置中不写密钥路径；
  私钥文件权限必须 `0600`，`keygen` 默认拒绝覆盖已有文件（需显式 `--force`）。
- `trusted_proxies` 等实例项固化进二进制；`instance_id` 可用 `NEKO_INSTANCE_ID` 运行时覆盖，留空则按 `(frps 地址, 端口)` 自动派生稳定唯一 ID（不用每次随机的 ID，以免重启后旧端口池失去对账进程）。frps 注册表与端口池按实例隔离。每个 server 默认各自启用独立 frps 并注册到 Redis，对外只有一个 API 入口，注册时按负载选中某套 frps 并把其地址/端口/token 下发给客户端（RULES A6/C14/N8/N9）。
- server 与 tunnel 的 `api_key` 必须一致；server 侧用于校验 `X-Neko-Key`，缺失时启动即失败（RULES C15）。
- 构建日志只打印指纹与摘要哈希，**禁止输出密钥明文**。

---

## 6. 关键架构约束（速查）

| 主题 | 约束 | 来源 |
|---|---|---|
| 来源仓库 | 仅作业务语义与协议参考，不复用热路径代码 | RULES G1/G2 |
| API 版本 | 统一 `/api/v1/` 前缀 + 资源化命名，统一响应 `{code,message,data,request_id}` | RULES P1/P2 |
| 真相源 | API 无状态，Redis 唯一真相源；进程内仅短 TTL 缓存 + Pub/Sub 失效 | RULES P5 |
| 注册 | 一步 `POST /api/v1/nodes/register`，按出口 IP 幂等 | RULES P3/P7 |
| 增量同步 | `GET /api/v1/pool/changes?since=N`，`since=0` 全量 | RULES P4 |
| 端口分配 | Redis Lua 原子分配，禁止随机探测 | RULES P6 |
| 心跳 | 客户端 20s 心跳；服务端 60s 未收到即判定失联并清理 | RULES H1/H3 |
| 摘除时延 | 心跳停止起 60s 内判定，判定后 1s 内网关摘除 | RULES H6 |
| 数据面 | 网关选出口只读本地内存池；Pub/Sub 只传版本号 | RULES N1/N3 |
| frps | 不经 nginx，按负载选中后下发地址/端口/token，客户端直连 | RULES N5/N9 |
| 运维探针 | `/healthz` `/readyz` `/metrics` 免鉴权，由 nginx 转发 | RULES P10 |

---

## 7. 开发工作流

在仓库根目录执行：

```bash
gofmt -w internal/ cmd/          # 格式化
go vet ./...                     # 静态检查
go test ./...                    # 全量测试（或 go test -timeout 60s ./...）
```

提交前检查清单：

- [ ] 变更代码与测试均有详细中文注释（RULES G5/G6）
- [ ] 每个实现文件有配套测试，`go test ./...` 通过
- [ ] 未引入配置文件读取或新增运行时环境变量覆盖（RULES C1；`NEKO_FRP_TOKEN` / `NEKO_FRP_PUBLIC_ADDR` / `NEKO_FRP_BIND_PORT` 例外除外）
- [ ] 未破坏单一 module 与 `internal/` 边界（RULES G3/D2/D3）
- [ ] 涉及强制规则变更时，已同步更新 RULES.md 与对应专题文档
- [ ] 部署顺序符合 RULES V1：0 构建 → 1 Redis → 2 server → 3 frps → 4 nginx → 5 tunnel → 6 client → 7 验收

---

## 8. 文档索引

| 文档 | 内容 |
|---|---|
| [RULES.md](RULES.md) | 强制规则清单（实现前必读） |
| [01-架构设计](docs/01-架构设计.md) | 系统拓扑、数据流、组件交互、端口规划 |
| [02-组件说明](docs/02-组件说明.md) | 三端职责边界、源码映射、关键流程 |
| [03-接口协议](docs/03-接口协议.md) | 注册协议、代理查询 API、SM2 加密、frp 配置 |
| [04-配置参考](docs/04-配置参考.md) | 配置项、构建注入、样例文件 |
| [05-部署指南](docs/05-部署指南.md) | 部署顺序、Docker Compose、16 项验收 |
| [06-改造计划](docs/06-改造计划.md) | P0/P1/P2 任务清单与验收标准 |
| [07-高性能设计](docs/07-高性能设计.md) | 性能目标、零拷贝、时间轮、内存索引 |
| [08-分布式部署](docs/08-分布式部署.md) | 无状态 API、nginx 汇聚、全局端口池 |
| [09-API设计](docs/09-API设计.md) | v1 接口、统一响应、鉴权、增量变更、旧路径迁移对照 |
| [10-隧道端Go重构](docs/10-隧道端Go重构.md) | Go 重构方案、API + Pub/Sub 决策 |
| [11-构建CLI](docs/11-构建CLI.md) | nekotool：密钥生成、编译注入、校验 |
| [12-项目目录](docs/12-项目目录.md) | 目录树、模块职责、构建关系、module 边界 |
| [13-API接口清单](docs/13-API接口清单.md) | 实际暴露接口、请求/响应示例、面板 API |
