# API 设计（v1）

> 本文是 NekoTunnel 新版 API 的权威规范。旧接口语义与加密格式见 [接口协议](03-接口协议.md)，兼容映射见第 10 节。

## 1. 重新规划的原因

| 现状问题                                        | 新方案                                   |
|-------------------------------------------------|------------------------------------------|
| 路径混杂（`sm2`、`admin/v1`、`server/v1` 并存） | 统一 `/api/v1/` + 资源化命名             |
| `GetRegisterServer` + `RegisterProxy` 两步注册  | 合并为一步注册，响应携带全部隧道配置     |
| GET / POST 语义混用                             | 按 HTTP 方法语义严格区分                 |
| 全量拉取代理列表                                | 增量变更接口，网关按需同步               |
| 鉴权方式不统一                                  | 按角色分三类凭证，网关层统一校验         |
| 无统一响应结构                                  | 统一 `{code, message, data, request_id}` |
| 按 `ClientIP` 硬编码分流                        | 由鉴权身份与参数决定，去掉 IP 特判       |
| 无版本策略                                      | `/api/v1/` 前缀，旧路径走兼容层          |

## 2. 设计原则

1. **资源化** — 路径表示资源（`nodes` / `proxies` / `pool`），HTTP 方法表示动作
2. **角色隔离** — 节点、网关、管理、运维四类接口分组，权限不同
3. **无状态** — 任意 API 实例可处理任意请求，状态在 Redis
4. **增量优先** — 网关消费以增量变更为主，全量查询为辅
5. **幂等安全** — 注册、心跳、反馈接口均幂等
6. **兼容过渡** — 旧路径保留映射，不要求客户端同步升级

## 3. API 总览

| 分组       | 前缀                            | 使用方           | 鉴权                    |
|------------|---------------------------------|------------------|-------------------------|
| 节点 API   | `/api/v1/nodes`                 | neko-client      | SM2 信封 + 时间戳       |
| 代理 API   | `/api/v1/proxies`               | neko-tunnel      | API Key（`X-Neko-Key`） |
| 出口池 API | `/api/v1/pool`                  | neko-tunnel      | API Key                 |
| 地域 API   | `/api/v1/regions`               | 网关 / 管理面板  | API Key                 |
| 管理 API   | `/api/v1/admin`                 | 运维 / 面板      | Bearer Token            |
| 运维 API   | `/healthz` `/readyz` `/metrics` | nginx / 监控系统 | 内网限制                |

## 4. 通用约定

### 4.1 请求头

| Header                          | 必填         | 说明                              |
|---------------------------------|--------------|-----------------------------------|
| `Content-Type`                  | 是           | `application/json`                |
| `X-Request-Id`                  | 否           | 调用方追踪 ID，服务端生成并回显   |
| `X-Neko-Key`                    | 网关接口必填 | 网关 API Key                      |
| `Authorization`                 | 管理接口必填 | `Bearer <admin_token>`            |
| `X-Real-IP` / `X-Forwarded-For` | nginx 注入   | 真实客户端 IP，服务端仅信任 nginx |

### 4.2 统一响应

```json
{
  "code": 0,
  "message": "ok",
  "data": {},
  "request_id": "7f3c1a2e-9b44-4c1d-8f0a-1e2d3c4b5a6f"
}
```

- `code = 0` 成功；非 0 见错误码表
- `data` 为业务数据，失败时可为 `null`
- `request_id` 用于全链路追踪，所有日志携带

### 4.3 错误码

| 范围 | 码   | 含义                           |
|------|------|--------------------------------|
| 通用 | 0    | 成功                           |
| 通用 | 1001 | 参数错误                       |
| 通用 | 1002 | 鉴权失败                       |
| 通用 | 1003 | 时间戳过期 / 重放              |
| 通用 | 1004 | 请求过于频繁                   |
| 节点 | 2001 | 节点已注册（幂等返回已有结果） |
| 节点 | 2002 | 注册容量已满                   |
| 节点 | 2003 | 节点不存在或已注销             |
| 节点 | 2004 | 出口 IP 冲突                   |
| 隧道 | 3001 | 端口池耗尽                     |
| 隧道 | 3002 | frps 节点不可用                |
| 代理 | 4001 | 无可用代理                     |
| 代理 | 4002 | 代理已失效                     |
| 系统 | 5001 | 内部错误                       |
| 系统 | 5002 | 依赖不可用（Redis 等）         |

### 4.4 分页

列表接口统一使用 `page` / `page_size`：

```json
{
  "data": {
    "items": [],
    "page": 1,
    "page_size": 20,
    "total": 137
  }
}
```

### 4.5 幂等

| 接口     | 幂等键                            |
|----------|-----------------------------------|
| 注册节点 | `export_ip`                       |
| 心跳     | `node_id` + `export_ip`           |
| 质量反馈 | `request_id`（可选）              |
| 分配端口 | 内部Lua保证，重复请求返回同一端口 |

## 5. 节点 API（neko-client）

### 5.1 注册节点（一步完成）

```http
POST /api/v1/nodes/register
Content-Type: application/json

{
  "node": {
    "export_ip": "113.xx.xx.xx",
    "province": 440000,
    "city": 440100,
    "protocols": ["http", "socks5"],
    "local_port": 23108,
    "client_version": "1.0.0"
  },
  "timestamp": 1765852800
}
```

> 请求体仍以 SM2 信封承载，字段为加密后的业务 JSON；此处展示解密后的结构。

响应：

```json
{
  "code": 0,
  "data": {
    "node_id": "nd_7f3c1a2e",
    "frp": {
      "server_addr": "frps-a.example.com",
      "server_port": 7000,
      "remote_port": 18080,
      "token": "<frp-token>",
      "tls": true,
      "protocol": "tcp"
    },
    "proxy_auth": {
      "user": "<user>",
      "password": "<password>"
    },
    "heartbeat_interval": 20,
    "expires_at": "2026-12-16T17:00:00Z"
  }
}
```

要点：
- 服务端原子分配 `(frps_addr, remote_port)`，客户端拿响应后直连该 frps
- 重复注册返回同一 `node_id` 与端口（`code = 2001`，`data` 仍填充）
- 注册成功即写入 Redis，网关立即可见

### 5.2 心跳

```http
POST /api/v1/nodes/{node_id}/heartbeat

{
  "export_ip": "113.xx.xx.xx",
  "stats": {
    "active_conns": 12,
    "bytes_tx": 1048576,
    "bytes_rx": 2097152
  },
  "timestamp": 1765852860
}
```

响应：

```json
{
  "code": 0,
  "data": {
    "status": "active",
    "expires_at": "2026-12-16T17:01:00Z"
  }
}
```

- 按 `node_id` 续期 Redis TTL，任意实例处理均可
- `stats` 为可选，用于后续按负载调度

**存活判定**：服务端以最后一次心跳时间为唯一依据。客户端按注册响应中的 `heartbeat_interval`（20 秒）上报，服务端超时阈值 60 秒，与 Redis TTL 一致。超过 60 秒未收到心跳即判定失联，自动执行清理：删除代理映射、释放 frp 端口、Pub/Sub 发布变更供网关摘除。客户端必须真正发起心跳请求，单次失败需退避重试而非停止发送。详见 [接口协议](03-接口协议.md) 4.3。

### 5.3 注销

```http
DELETE /api/v1/nodes/{node_id}
```

响应：`{"code":0,"message":"ok"}`

- 服务端释放端口、删除代理映射、发布变更事件
- 已注销节点再次调用返回 `2003`

### 5.4 查询节点配置（兼容旧流程）

```http
GET /api/v1/nodes/config?export_ip=113.xx.xx.xx
```

供旧版两步注册客户端过渡使用，返回与 5.1 相同的 `frp` 与 `proxy_auth` 字段。

### 5.5 获取出口 IP（兼容 myip）

```http
GET /api/v1/system/myip
```

响应：`{"code":0,"data":{"ip":"113.xx.xx.xx"}}`

无代理头时回退到 TCP 对端 `RemoteAddr`，便于直连/本地联调；生产经 nginx 时由 nginx 覆盖 `X-Real-IP` 并提供真实出口 IP。注册请求 `export_ip` 为空时也按同一顺序兜底。

## 6. 代理与出口池 API（neko-tunnel）

### 6.1 查询代理列表

```http
GET /api/v1/proxies?city=4401&protocol=socks5&status=active&page=1&page_size=50
```

响应：

```json
{
  "code": 0,
  "data": {
    "items": [
      {
        "id": "px_2a91be",
        "node_id": "nd_7f3c1a2e",
        "endpoint": "frps-a.example.com:18080",
        "protocols": ["http", "socks5"],
        "region": { "province": 440000, "city": 440100 },
        "auth": { "user": "<user>", "password": "<password>" },
        "health": { "score": 95, "latency_ms": 12 },
        "expires_at": "2026-12-16T17:00:00Z"
      }
    ],
    "page": 1,
    "page_size": 50,
    "total": 137
  }
}
```

过滤参数：

| 参数        | 说明                         |
|-------------|------------------------------|
| `city`      | 市编码，省级降级由服务端处理 |
| `province`  | 省编码                       |
| `protocol`  | `http` / `socks5`            |
| `status`    | `active` / `degraded`        |
| `min_score` | 最低健康分                   |

### 6.2 代理详情

```http
GET /api/v1/proxies/{proxy_id}
```

### 6.3 出口池增量变更（推荐）

```http
GET /api/v1/pool/changes?since=12345
```

响应：

```json
{
  "code": 0,
  "data": {
    "version": 12352,
    "changes": [
      { "op": "upsert", "proxy": { "...": "..." } },
      { "op": "delete", "proxy_id": "px_2a91be" }
    ],
    "has_more": false
  }
}
```

- `version` 为服务端单调递增版本号，网关下次带上
- `since = 0` 返回全量，用于冷启动
- 变更由 Redis Pub/Sub + 版本号持久化保证，实例无关
- 网关轮询间隔建议 5s；有 `has_more` 时立即续拉

> **与 Redis 的边界**：网关不直接读取 Redis 业务数据。API 层从 Redis 组装 DTO 并经本接口提供；Redis Pub/Sub 频道 `nekotunnel:changes` 仅推送变更版本号，网关收到后触发本接口拉取。详见 [隧道端 Go 重构](10-隧道端Go重构.md)。

### 6.4 出口池快照

```http
GET /api/v1/pool/snapshot
```

返回当前全量代理与版本号，用于网关冷启动或服务重建缓存。

### 6.5 质量反馈

```http
POST /api/v1/proxies/{proxy_id}/feedback

{
  "result": "failure",
  "reason": "connect_timeout",
  "latency_ms": 0
}
```

- `result`：`success` / `failure`
- `reason`：`connect_timeout` / `auth_failed` / `reset` / `slow`
- 服务端按出口维度聚合滑动窗口，反馈影响健康分与淘汰决策

## 7. 地域 API

```http
GET /api/v1/regions
```

返回省/市编码与名称列表，供面板与调度策略使用。

```http
GET /api/v1/regions/{code}/proxies
```

等价于 `GET /api/v1/proxies?city={code}`，便于按地域层级调用。

## 8. 管理 API

需 `Authorization: Bearer <admin_token>`。

| 方法   | 路径                               | 说明                               |
|--------|------------------------------------|------------------------------------|
| GET    | `/api/v1/admin/nodes`              | 节点列表（分页、状态过滤）         |
| GET    | `/api/v1/admin/nodes/{node_id}`    | 节点详情（含统计）                 |
| DELETE | `/api/v1/admin/nodes/{node_id}`    | 强制下线节点                       |
| GET    | `/api/v1/admin/proxies`            | 代理列表                           |
| DELETE | `/api/v1/admin/proxies/{proxy_id}` | 删除代理                           |
| POST   | `/api/v1/admin/proxies/cleanup`    | 清理不可用代理（替换 `deleteAll`） |
| GET    | `/api/v1/admin/ports/pool`         | 端口池使用概况                     |
| GET    | `/api/v1/admin/stats`              | 总览：节点数、出口数、成功率       |
| GET    | `/api/v1/admin/stats/proxy-map`    | 代理映射（替换 `ProxyMap`）        |
| GET    | `/api/v1/admin/config`             | 读取运行配置                       |
| PATCH  | `/api/v1/admin/config`             | 更新运行配置（热生效项）           |
| GET    | `/api/v1/admin/instances`          | 在线 API 实例列表（分布式观测）    |

清理接口改为 POST + 异步任务，返回任务 ID：

```json
{
  "code": 0,
  "data": { "task_id": "task_9c3f", "status": "running" }
}
```

## 9. 运维 API

| 路径                      | 说明                    | 响应      |
|---------------------------|-------------------------|-----------|
| `GET /healthz`            | 存活探针                | 200 / 503 |
| `GET /readyz`             | 就绪探针，检查 Redis    | 200 / 503 |
| `GET /metrics`            | Prometheus 指标         | 文本      |
| `GET /api/v1/system/info` | 版本、实例 ID、启动时间 | JSON      |

nginx 健康检查使用 `/healthz`/`/readyz`，不经过鉴权。

## 10. 鉴权与安全

| 角色 | 凭证              | 传递方式          | 校验点              |
|------|-------------------|-------------------|---------------------|
| 节点 | SM2 信封 + 时间戳 | 请求体            | 服务端解密 + 时间窗 |
| 网关 | API Key           | `X-Neko-Key`      | nginx / 服务端      |
| 管理 | Bearer Token      | `Authorization`   | 服务端              |
| 运维 | 网络隔离          | 内网 / nginx 限制 | nginx               |

补充约束：

- nginx 必须覆盖客户端传入的 `X-Real-IP`，防止伪造
- 服务端 `NEKO_TRUSTED_PROXIES` 指定可信 nginx CIDR；只有来源命中时才采信代理头，否则回退 `RemoteAddr`，代理头必须是合法 IP
- 管理接口限流，防止 `cleanup` 被刷
- 网关 API Key 与节点 SM2 密钥分开管理，避免横向越权

## 11. 兼容映射与迁移

> 当前 `neko-server` 已移除旧路径兼容路由（包括 `/api/v1/sm2/*`），下表仅作迁移对照；客户端必须调用新接口。

| 旧接口                               | 新接口                               | 迁移方式                     |
|--------------------------------------|--------------------------------------|------------------------------|
| `POST /api/v1/sm2/GetRegisterServer` | `GET /api/v1/nodes/config`           | 保留旧路径，内部转发         |
| `POST /api/v1/sm2/RegisterProxy`     | `POST /api/v1/nodes/register`        | 兼容层两步合并               |
| `POST /api/v1/sm2/ClientHeartbeat`   | `POST /api/v1/nodes/{id}/heartbeat`  | 旧路径按出口 IP 反查 node_id |
| `DELETE /api/v1/sm2/DeleteClient`    | `DELETE /api/v1/nodes/{id}`          | 同上                         |
| `GET\|POST /api/v1/sm2/myip`         | `GET /api/v1/system/myip`            | 保留旧路径                   |
| `GET /api/v1/getproxy/{city}`        | `GET /api/v1/proxies?city={city}`    | 兼容层转换响应结构           |
| `GET /api/admin/v1/ProxyList`        | `GET /api/v1/admin/proxies`          | 去掉 ClientIP 硬编码分流     |
| `GET /api/admin/v1/ProxyMap`         | `GET /api/v1/admin/stats/proxy-map`  | 响应包统一结构               |
| `GET /api/admin/v1/deleteAll`        | `POST /api/v1/admin/proxies/cleanup` | 旧路径保留，内部转 POST      |

迁移要求：

1. 客户端直接调用新接口，不再依赖服务端兼容层
2. 如仍有旧客户端，可在 nginx 层做路径转换，服务端不注册旧路径
3. 转换只做请求体/响应体适配，业务逻辑保持单一入口
4. 旧路径返回 404 属预期行为

## 12. 版本演进

- 所有新接口以 `/api/v1/` 为前缀
- 破坏性变更升级 `/api/v2/`，v1 至少保留一个发布周期
- 非破坏性字段新增不升版本，通过 `data` 扩展
- 废弃接口在响应头返回 `Deprecation: true` 与 `Sunset` 日期
