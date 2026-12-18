# 构建 CLI · nekotool

## 0. 完整构建流程

本节给出从源码到可部署产物的完整流程；各命令细节见后续章节。

### 0.1 前置要求

| 项 | 要求 |
|---|---|
| Go | 1.23+（支持当前 `go.mod` 版本） |
| Make | GNU Make（可选，推荐用于一键构建） |
| 系统 | Linux / macOS 构建机；交叉编译固定 `CGO_ENABLED=0`，无需目标平台 C 工具链 |
| 目录 | 所有命令在仓库根目录执行 |

### 0.2 准备构建期配置

业务配置在构建期固化进二进制，运行时服务不读配置文件。仓库中 `nekotool.yaml` 只含占位符，可直接入库；真实敏感值通过环境变量注入，或复制为不入库的 `nekotool.local.yaml` 后使用 `--config ./nekotool.local.yaml`。

最小构建需准备以下环境变量（完整字段见 [配置参考](04-配置参考.md)）：

```bash
export NEKO_API_DOMAIN='https://api.example.com'      # 客户端注册 API 地址
export NEKO_PROXY_USER='neko'                         # 可选，默认 neko
export NEKO_PROXY_PASS='<proxy-password>'             # 客户端/服务端出口代理认证密码
export NEKO_ADMIN_TOKEN='<admin-token>'               # 管理接口 Bearer Token
export NEKO_API_KEY='<api-key>'                       # server 与 tunnel 互认的 X-Neko-Key
export NEKO_REDIS_ADDR='127.0.0.1:6379'               # 按实际 Redis 地址
export NEKO_REDIS_PASSWORD='<redis-password>'
export NEKO_REDIS_DB='0'                              # server 与 tunnel 必须一致
export NEKO_TUNNEL_API_URL='http://127.0.0.1:8080/api/v1'
export NEKO_TRUSTED_PROXIES='<nginx-cidr>'            # 生产填 nginx 实际网段
```

说明：

- `NEKO_REDIS_USERNAME` 默认 `tunnel_sub`，用于网关只读 Pub/Sub 账号；未配置 Redis ACL 的最小单机验证可设为 `default`。
- `NEKO_ACCESS_REDIS_USERNAME` / `NEKO_ACCESS_REDIS_PASSWORD` 为访问控制规则独立可写账号，留空时使用 Redis default 用户。
- `NEKO_FRP_TOKEN` / `NEKO_FRP_PUBLIC_ADDR` / `NEKO_FRP_BIND_PORT` / `NEKO_INSTANCE_ID` 可按 `neko-server` 节点在启动时覆盖，无需逐节点重新构建。
- Docker Compose 部署时，构建期地址应使用容器网络名，例如 `NEKO_REDIS_ADDR=redis:6379`、`NEKO_TUNNEL_API_URL=http://neko-server:8080/api/v1`，详见 [部署指南](05-部署指南.md)。

### 0.3 一键构建（推荐）

```bash
make          # 等价于 make all：构建 nekotool → 缺失时生成 SM2 密钥 → 构建三端
make verify   # 校验三端注入结果
```

`make` 的 `ensure-keys` 会在密钥缺失时执行 `nekotool --if-missing keygen`，已存在则跳过，不会覆盖；因此无需预先手动 `keygen`。

### 0.4 分步构建

不使用 Make 时可直接调用 `nekotool`：

```bash
# 1. 构建构建工具本身
go build -o ./bin/nekotool ./cmd/nekotool

# 2. 生成 SM2 密钥（已存在默认拒绝覆盖，幂等 CI 可加 --if-missing）
./bin/nekotool --config ./nekotool.yaml keygen

# 3. 构建三端（或 client / server / tunnel）
./bin/nekotool --config ./nekotool.yaml build all

# 4. 校验注入值与版本
./bin/nekotool --config ./nekotool.yaml verify
```

### 0.5 产物

```text
bin/
├── nekotool
├── neko-server
├── neko-tunnel
└── neko-client-<goos>-<goarch>   # 客户端按 platforms 生成，Windows 带 .exe
```

客户端默认平台列表见 `nekotool.yaml` 的 `services.client.platforms`，可用 `--platform` 或 `make build-client-one P=linux/arm64` 覆盖。

### 0.6 构建后部署

- 直接部署：见 [部署指南](05-部署指南.md) 第 4~7 节；构建产物携带配置与密钥，分发二进制后直接启动。
- Docker Compose 单机：先完成本节构建，再按 [部署指南](05-部署指南.md) 第 8 节准备 `deploy/.env` 并执行 `docker compose up -d --build`。
- 构建验证失败时不要部署；先运行 `make verify`，并按第 7 节核对注入摘要与版本。

## 1. 定位

`nekotool` 是 NekoTunnel 唯一的构建工具，负责：

1. 生成 SM2 密钥对
2. 依据 `nekotool.yaml` 构建全部三个服务并注入完整配置

源码位置：`cmd/nekotool/`

```text
cmd/nekotool/
├── main.go       # 命令分发与配置文件加载
├── keygen.go     # SM2 密钥对生成
├── build.go      # go build -ldflags 封装
├── inject.go     # 配置 → JSON → -X 注入
└── sm2.go        # 密钥读写与指纹计算
```

设计原则：

- **配置文件驱动** — 构建参数集中在 `nekotool.yaml`，命令行只选动作
- **敏感值不外泄** — 配置文件中敏感项用 `${VAR}` 占位，构建期展开
- **密钥内容不进命令行** — 命令行只传配置文件路径，不传密钥内容或明文
- **一处生成、三端注入** — 客户端公钥、服务端密钥对同源
- **构建即校验** — 构建后自动核对注入结果

## 2. 配置文件

`nekotool` 必须指定配置文件，默认读取项目根目录 `nekotool.yaml`：

```bash
nekotool --config ./nekotool.yaml <command>
```

完整字段见 [配置参考](04-配置参考.md) 第 6 节。核心结构：

```yaml
version: v1.0.0
keys:
  dir: ./keys
  public_name: sm2_public.pem
  private_name: sm2_private.pem
output_dir: ./bin
services:
  client: {...}
  server: {...}
  tunnel: {...}
```

行为约束：

- **配置文件不存在 → 自动生成默认模板**（见下节），已存在的文件绝不覆盖
- YAML 解析失败 → 立即退出
- `services` 下必须包含 `client`、`server`、`tunnel` 三项
- `${VAR}` 未设置 → 构建失败并列出缺失变量名；`${VAR:-default}` 未设置或为空时用默认值
- 配置中禁止出现明文私钥；检测到 PEM 私钥内容时拒绝构建

### 2.1 配置缺失时自动生成

直接运行任何需要配置的命令（`keygen` / `build` / `verify`），若 `--config`
指向的文件不存在，`nekotool` 会自动创建一份默认模板并继续：

```bash
nekotool keygen          # 没有 nekotool.yaml？自动生成后再生成密钥
nekotool build client    # 没有 nekotool.yaml？自动生成后再构建
```

生成行为（对应 RULES C13）：

- 模板以 `0600` 权限写入，父目录以 `0700` 创建；仅在 stderr 打印一行提示。
- 模板含 `client` / `server` / `tunnel` 三个服务与 client 多平台列表，可直接加载。
- 模板**不含任何 SM2 密钥**：密钥仍由 `keygen` 生成；口令字段为占位默认值
  （如 `CHANGE_ME_PROXY_PASS`），生产环境务必通过环境变量覆盖。
- 已存在的配置文件不会被覆盖；`version` 子命令与非法命令都不会触发创建。

模板统一使用 `${VAR:-default}` 语法，兼顾"开箱即用"与"环境变量可覆盖"：

| 写法 | 变量未设置 | 变量为空串 | 变量有值 |
|---|---|---|---|
| `${VAR}` | 报错，记入缺失变量列表 | 用空串 | 用变量值 |
| `${VAR:-default}` | 用 `default` | 用 `default` | 用变量值 |

例如模板中的 `proxy_password: ${NEKO_PROXY_PASS:-CHANGE_ME_PROXY_PASS}`：
未设置 `NEKO_PROXY_PASS` 时用占位值，设置后优先用环境变量值。入库的
`nekotool.yaml` 仍使用纯 `${VAR}`（无默认值），以强制 CI 显式注入所有敏感变量。

## 3. 命令总览

```text
nekotool --config <file> keygen            生成 SM2 密钥对
nekotool --config <file> --if-missing keygen  密钥缺失才生成（幂等，适合 CI/构建脚本）
nekotool --config <file> build client      构建 neko-client
nekotool --config <file> build server      构建 neko-server
nekotool --config <file> build tunnel      构建 neko-tunnel（cmd/neko-tunnel）
nekotool --config <file> build all         一次构建三个服务
nekotool --config <file> --platform linux/amd64 build client   单平台构建客户端
nekotool --config <file> verify            校验二进制注入值
nekotool version                           显示工具版本
```

全局参数：

| 参数 | 说明 |
|---|---|
| `--config` | 配置文件路径，默认 `./nekotool.yaml` |
| `--force` | 允许覆盖已存在的密钥文件（仅 `keygen` 生效） |
| `--if-missing` | `keygen` 幂等模式：密钥齐全则跳过生成、不覆盖（仅 `keygen` 生效） |
| `--verbose` | 输出详细构建命令 |
| `--quiet` | 仅输出错误 |
| `--platform` | 交叉编译目标 `GOOS/ARCH`，可重复或逗号分隔；覆盖配置 `platforms`（仅 `build`/`verify` 生效） |

## 4. 生成密钥对

```bash
nekotool --config ./nekotool.yaml keygen
```

读取 `keys.dir` 与文件名配置，输出：

```text
keys/
├── sm2_public.pem      # 0644
└── sm2_private.pem     # 0600
```

行为约束：

- 私钥权限强制 `0600`；目录权限建议 `0700`
- 已存在文件默认拒绝覆盖；加 `--force` 才覆盖
- 加 `--if-missing` 进入幂等模式：公私钥齐全时直接成功退出（不覆盖、不输出），
  只有一把或完全缺失时生成一对配对密钥并覆盖补齐；适合 CI 与 `make all` 构建脚本
- 输出摘要只显示指纹（SHA256 前 8 位），不显示密钥内容

示例输出：

```text
generated sm2 key pair
  public : ./keys/sm2_public.pem  (fingerprint: 3f9a1c7e)
  private: ./keys/sm2_private.pem (fingerprint: 8b2d4e10, mode 0600)
```

## 5. 构建服务

### 5.1 客户端

```bash
nekotool --config ./nekotool.yaml build client
```

- 源码：`services.client.source`（默认 `./cmd/neko-client`）
- 注入：客户端完整配置 + SM2 公钥 + 版本时间
- 产物：`output_dir/services.client.binary`

#### 5.1.1 客户端多平台交叉编译

出口节点分布在不同架构的机器上，`neko-client` 默认按 `services.client.platforms`
交叉编译多个平台，配置留空时只构建宿主单平台。

```yaml
services:
  client:
    binary: neko-client
    platforms:
      - linux/amd64
      - linux/arm64
      - linux/arm
      - windows/amd64
      - darwin/amd64
      - darwin/arm64
```

- 平台格式为 `GOOS/ARCH`，与 Go 官方支持的目标一致（如 `linux/arm64`、`windows/amd64`）。
- 产物带平台后缀：`neko-client-linux-amd64`、`neko-client-windows-amd64.exe`；
  单平台且未配置 `platforms` 时保持原名 `neko-client`（向后兼容）。
- 交叉编译固定设置 `CGO_ENABLED=0`，因此无需目标平台的 C 工具链；依赖均为纯 Go。
- 运行时配置在编译期注入，同一份配置会写入每个平台的二进制。

命令行 `--platform` 可临时覆盖配置中的列表，适合只构建一两个平台：

```bash
# 只构建一个平台（产物仍带后缀）
nekotool --config ./nekotool.yaml --platform linux/arm64 build client

# 一次指定多个平台（重复参数或逗号分隔均可）
nekotool --config ./nekotool.yaml \
  --platform linux/amd64 --platform linux/arm64 build client
nekotool --config ./nekotool.yaml \
  --platform linux/amd64,linux/arm64 build client
```

**常用命令速查**：

```bash
make                                                    # 默认目标 all，一键构建全部三端
make all                                                # 同上（显式写法）
make build-client-all                                   # 构建配置中的全部平台
make build-client-one P=linux/arm64                     # 仅构建单个平台
nekotool --config ./nekotool.yaml \
  --platform linux/amd64,linux/arm64 build client       # 命令行指定多个平台
```

所有 `make build*` 目标都依赖 `ensure-keys`：密钥缺失时自动调用
`nekotool --if-missing keygen` 生成，已存在则跳过（不覆盖），因此 `make all`
无需预先手动 `make keygen` 即可一键构建。

等价的 Make 目标说明：`make build-client-all` 读取 `services.client.platforms`；
`make build-client-one P=linux/arm64` 等价于执行上面的单平台 `--platform` 命令。
两种方式产出的都是带平台后缀的二进制（如 `neko-client-linux-arm64`）。

`verify` 会按相同平台列表逐个校验带后缀的产物：

```bash
nekotool --config ./nekotool.yaml verify                # 校验配置中的全部平台
nekotool --config ./nekotool.yaml --platform linux/amd64 verify  # 只校验指定平台
```

### 5.2 服务端

```bash
nekotool --config ./nekotool.yaml build server
```

- 源码：`services.server.source`（默认 `./cmd/neko-server`）
- 注入：服务端完整配置 + SM2 密钥对 + 版本时间
- 产物：`output_dir/services.server.binary`
- 私钥权限非 `0600` 时拒绝构建

### 5.3 隧道端

```bash
nekotool --config ./nekotool.yaml build tunnel
```

- 源码：`services.tunnel.source`（`./cmd/neko-tunnel`）
- 注入：网关完整配置 + 版本时间
- 产物：`output_dir/services.tunnel.binary`（`neko-tunnel`）
- 不注入 SM2 密钥，网关通过 API Key 鉴权

### 5.4 一次构建全部

```bash
nekotool --config ./nekotool.yaml build all
```

按 client → server → tunnel 顺序构建，输出：

```text
bin/
├── neko-client
├── neko-server
└── neko-tunnel
```

## 6. 注入机制

`nekotool` 将每个服务的配置序列化为紧凑 JSON，通过 `-X` 注入 `BuildConfigJSON`：

```bash
go build -ldflags "\
  -X 'main.BuildConfigJSON={\"api_domain\":\"https://...\",\"sm2_public_key\":\"...\"}' \
  -X 'main.BuildVersion=v1.0.0' \
  -X 'main.BuildTime=2026-12-16T10:30:00Z' \
" -o <output> <source>
```

要点：

- 三个运行时服务都是 `main` 包，`-X` 目标固定为 `main.<Var>`；完整 import path 对主包无效
- JSON 中的引号由工具转义，不手工拼接
- 密钥字段以 PEM base64 字符串随 JSON 注入，运行时不读文件
- 各服务启动时解析 `BuildConfigJSON`，校验失败直接退出

## 7. 校验注入结果

```bash
nekotool --config ./nekotool.yaml verify
```

对配置中所有服务产物逐一校验，输出示例：

```text
neko-client : config injected (sha256 3f9a1c7e), version v1.0.0
neko-server : config injected (sha256 8b2d4e10), version v1.0.0
neko-tunnel       : config injected (sha256 1c7e3a9f), version v1.0.0
```

同时支持原生命令核对：

```bash
go version -m ./bin/neko-client | grep BuildConfigJSON
```

校验内容：

- `-X` 注入目标必须是 `main.BuildConfigJSON` / `main.BuildVersion`
- `BuildConfigJSON` 非空且可解析
- 必填字段齐全
- SM2 公钥指纹与 `keys/` 中一致
- 版本与配置 `version` 一致

## 8. 安全约束

| 项 | 约束 |
|---|---|
| 配置文件 | 敏感项只用 `${VAR}` 占位，禁止明文密钥 |
| 密钥传递 | 命令行只传配置文件路径 |
| 日志输出 | 只打指纹与配置摘要哈希，不打明文 |
| 私钥权限 | 必须 `0600`，否则拒绝构建 |
| shell 历史 | 禁止在命令行直接传密钥内容 |
| CI 场景 | 环境变量由密钥管理服务注入 |
| 生产覆盖 | 构建后配置不可运行时覆盖 |
| 构建临时文件 | 构建后清理，不落盘密钥副本 |

## 9. CI 集成示例

```yaml
steps:
  - name: Generate keys
    run: nekotool --config nekotool.yaml keygen

  - name: Build all
    run: nekotool --config nekotool.yaml build all
    env:
      NEKO_PROXY_USER: ${{ secrets.PROXY_USER }}
      NEKO_PROXY_PASS: ${{ secrets.PROXY_PASS }}
      # frp token/对外地址无需注入：server 启动时自动生成、探测网卡 IP
      NEKO_REDIS_PASSWORD: ${{ secrets.REDIS_PASSWORD }}
      NEKO_ADMIN_TOKEN: ${{ secrets.ADMIN_TOKEN }}
      NEKO_API_KEY: ${{ secrets.API_KEY }}
      NEKO_PUBSUB_PASSWORD: ${{ secrets.PUBSUB_PASSWORD }}

  - name: Verify
    run: nekotool --config nekotool.yaml verify
```

`nekotool.yaml` 可入库（只含占位符），`nekotool.local.yaml` 与 `keys/` 不入库。

## 10. 验收

| # | 项 | 预期 |
|---|---|---|
| 1 | 配置文件必填 | 无 `--config` 时按默认路径读取；文件缺失则失败 |
| 2 | 变量展开 | `${VAR}` 全部解析；缺失变量导致构建失败 |
| 3 | 明文检测 | 配置中出现 PEM 私钥时拒绝构建 |
| 4 | keygen | 私钥权限 0600，输出仅含指纹 |
| 5 | 构建客户端 | 完整配置与公钥注入，启动解析通过 |
| 6 | 构建服务端 | 完整配置与密钥对注入，权限校验通过 |
| 7 | 构建隧道端 | neko-tunnel 产物生成，配置注入正确 |
| 8 | 三端一致 | 客户端与服务端公钥指纹相同 |
| 9 | verify | 能读出三个产物的注入摘要与版本 |
| 10 | 不可覆盖 | 运行时不读取配置文件，修改文件不影响已构建二进制 |
| 11 | 客户端多平台 | 按 `platforms` 生成各架构带后缀产物，`CGO_ENABLED=0` 生效 |
| 12 | 平台覆盖 | `--platform` 覆盖配置并去重，非法 `GOOS/ARCH` 报错 |
| 13 | 多平台 verify | 逐个校验带平台后缀产物的注入值 |
