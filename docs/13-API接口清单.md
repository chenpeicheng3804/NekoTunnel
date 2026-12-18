# API 接口清单

> 本文列出**当前代码实际暴露**的 HTTP 接口，按调用方与监听进程分组，便于联调与生成客户端。
> 设计背景与字段约束见 [API 设计](09-API设计.md)。

## 1. 服务入口

| 服务 | 默认监听 | 接口前缀 | 响应风格 |
|---|---|---|---|
| `neko-server` | `:8080` | `/api/v1/`、`/healthz`、`/readyz` | 统一信封 `{code,message,data,request_id}` |
| `neko-tunnel` 面板 | `:8082`（构建注入） | `/api/panel/` | 纯 JSON，错误为 `{"error":"..."}` |

面板 API 无独立鉴权，不应直接暴露到公网；通过 nginx/内网限制访问。

## 2. 通用约定

### 2.1 `neko-server` 统一响应

```json
{
  "code": 0,
  "message": "ok",
  "data": {},
  "request_id": "7f3c1a2e-9b44-4c1d-8f0a-1e2d3c4b5a6f"
}
```

- `code = 0` 表示成功；非 0 见第 8 节。
- `request_id` 优先取请求头 `X-Request-Id`，缺省由服务端生成。
- `data` 可能为 `null`。

### 2.2 `neko-tunnel` 面板响应

成功直接返回业务对象；失败返回 HTTP 4xx/404 并附：

```json
{ "error": "enabled boolean required" }
```

### 2.3 鉴权

| 接口分组 | 鉴权方式 |
|---|---|
| 节点 API（`/api/v1/nodes/*`） | SM2 信封 + 时间戳（±30s），见 [接口协议](03-接口协议.md) |
| 网关 API（`/api/v1/proxies/*`、`/api/v1/pool/*`） | 请求头 `X-Neko-Key: <api_key>` |
| 管理 API（`/api/v1/admin/*`） | 请求头 `Authorization: Bearer <admin_token>` |
| 运维 API（`/healthz`、`/readyz` 等） | 无应用鉴权，依赖内网/nginx 限制 |
| 面板 API（`/api/panel/*`） | 无应用鉴权，依赖面板监听地址与网络隔离 |

仅当 TCP 来源命中 `trusted_proxies` 时才采信 `X-Real-IP`、`X-Forwarded-For` 首段（且必须是合法 IP），否则直接使用 TCP 对端地址。

## 3. 节点 API（`neko-client`）

### 3.1 一步注册

```http
POST /api/v1/nodes/register
Content-Type: application/json
```

请求体为 SM2 信封（`msg` 为密文 base64；调试时可直传明文 JSON）：

```json
{
  "export_ip": "198.51.100.20",
  "province": 440000,
  "city": 440300,
  "protocols": ["http", "socks5"],
  "timestamp": 1765968000
}
```

`export_ip` 留空时取客户端 IP。成功响应 `data` 为 frp 连接信息：

```json
{
  "code": 0,
  "message": "ok",
  "data": {
    "server_addr": "192.0.2.10",
    "server_port": 7000,
    "token": "...",
    "frp_public_addr": "192.0.2.10",
    "instance_id": "frps-e0745cae472c",
    "tls": false,
    "protocol": "tcp",
    "node_id": "nd_xxx",
    "remote_port": 18000
  },
  "request_id": "..."
}
```

重复注册（同出口 IP）返回 HTTP 200 但 `code = 2001`，`data` 为已有节点结果。

### 3.2 心跳

```http
POST /api/v1/nodes/{id}/heartbeat
```

SM2 信封内业务体：

```json
{
  "export_ip": "198.51.100.20",
  "stats": { "active_conns": 12, "bytes_tx": 1024, "bytes_rx": 2048 }
}
```

成功：`data = {"status":"active"}`。节点不存在：HTTP 404 / `code = 2003`。

### 3.3 注销

```http
DELETE /api/v1/nodes/{id}
```

成功：`data = null`。节点不存在返回 404 / `code = 2003`。

### 3.4 查询 frp 配置（兼容旧流程）

```http
GET /api/v1/nodes/config?export_ip=198.51.100.20
```

成功：`data` 为 frp 连接信息 map；缺少 `export_ip` 返回 400 / `code = 1001`。

### 3.5 查询出口 IP

```http
GET /api/v1/system/myip
```

成功：`data = {"ip":"198.51.100.20"}`；来源可信时取代理头，否则取 TCP 对端地址。

## 4. 代理与出口池 API（`neko-tunnel`）

以下接口均需请求头 `X-Neko-Key: <api_key>`。

### 4.1 查询代理列表

```http
GET /api/v1/proxies?city=110100&province=110000&protocol=http
```

查询参数可省略；返回：

```json
{
  "code": 0,
  "message": "ok",
  "data": {
    "items": [
      {
        "id": "p_xxx",
        "node_id": "nd_xxx",
        "export_ip": "198.51.100.20",
        "endpoint": "198.51.100.20:18000",
        "province": 110000,
        "city": 110100,
        "protocols": ["http", "socks5"],
        "health_score": 88,
        "expires_at": 1765968600
      }
    ],
    "total": 1,
    "page": 1,
    "page_size": 1
  },
  "request_id": "..."
}
```

### 4.2 代理详情

```http
GET /api/v1/proxies/{id}
```

成功：`data` 为代理对象；不存在或已过期返回 404 / `code = 4002`。

### 4.3 出口池增量变更

```http
GET /api/v1/pool/changes?since=0
```

返回：

```json
{
  "version": 42,
  "changes": [{ "op": "upsert", "proxy": { "id": "p_xxx", "endpoint": "..." } }],
  "has_more": false
}
```

`since >= version` 时 `changes` 为空数组。

### 4.4 出口池快照

```http
GET /api/v1/pool/snapshot
```

返回 `{"version": 42, "items": [...]}`。

### 4.5 质量反馈

```http
POST /api/v1/proxies/{id}/feedback
Content-Type: application/json

{ "result": "fail", "reason": "connect timeout" }
```

成功返回 `data = null`。

## 5. 管理与运维 API

### 5.1 管理接口

均需 `Authorization: Bearer <admin_token>`。

| 方法 | 路径 | 返回 `data` |
|---|---|---|
| GET | `/api/v1/admin/nodes` | 节点数组 |
| GET | `/api/v1/admin/stats` | `{"nodes": 12}` |
| GET | `/api/v1/admin/stats/proxy-map` | `{"proxies": [...]}` |
| POST | `/api/v1/admin/proxies/cleanup` | `{"task_id":"cleanup-1","status":"running"}` |

### 5.2 运维接口

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/healthz` | `{"status":"up"}` |
| GET | `/readyz` | Redis 可用时 `{"status":"ready"}`，否则 503 / `code = 5002` |
| GET | `/api/v1/system/info` | `{"module":"neko-server"}` |
| GET | `/api/v1/system/myip` | `{"ip":"..."}` |

## 6. 面板 API（`neko-tunnel`）

### 6.1 出口列表

```http
GET /api/panel/exits
```

```json
{
  "items": [
    {
      "id": "e1",
      "endpoint": "198.51.100.20:18000",
      "province": 0,
      "city": 0,
      "score": 88,
      "enabled": true,
      "active_conns": 2
    }
  ],
  "total": 1
}
```

### 6.2 出口启停

```http
POST /api/panel/exits/{id}/enabled
Content-Type: application/json

{ "enabled": false }
```

成功：`{"id":"e1","enabled":false}`。缺少 `enabled` 返回 400；未启用出口控制返回 404。
状态以 Redis 集合 `nekotunnel:tunnel:exits:disabled` 为真相源，并经 Pub/Sub 广播。

### 6.3 统计概览

```http
GET /api/panel/stats
```

```json
{
  "requests": 1200,
  "failures": 3,
  "active": 8,
  "domains": { "example.com": 900 }
}
```

### 6.4 同步状态

```http
GET /api/panel/status
```

返回 `{"version":42,"connected":true}`。

### 6.5 手动同步

```http
POST /api/panel/sync
```

成功：`{"triggered":true}`；未注入同步触发器返回 404。用于 `neko-server` 后启动时在面板手动重新连接；后台也会按 `poll_interval` 自动重试。

### 6.6 访问控制规则

```http
GET /api/panel/access
POST /api/panel/access
Content-Type: application/json

{
  "whitelist": ["10.0.0.0/8"],
  "blacklist": ["10.0.0.1"],
  "bypass": ["localhost", ".example.com"]
}
```

白名单仅作免密名单；黑名单优先拒绝；`bypass` 为目标绕过名单。校验失败返回 400。

### 6.7 运行日志

```http
GET /api/panel/logs?category=all&level=IMPORTANT&q=timeout&limit=300
```

| 参数 | 取值 |
|---|---|
| `category` | `all` / `access` / `proxy` / `register` |
| `level` | 空 / `IMPORTANT` / `INFO` / `WARNING` / `ERROR` / `CRITICAL` |
| `q` | 正文子串，大小写不敏感 |
| `limit` | 默认 200，上限 1000 |

返回：

```json
{
  "items": [
    {
      "time": "2026-12-17 16:33:15",
      "category": "access",
      "level": "WARNING",
      "message": "[失败] 客户端 ... 原因 dial failed"
    }
  ],
  "total": 1,
  "counts": { "access": 1, "proxy": 0, "register": 0 }
}
```

### 6.8 代理运行配置

```http
GET /api/panel/proxy-config
POST /api/panel/proxy-config
Content-Type: application/json
```

配置分四组：

| 分组 | 字段 |
|---|---|
| 来源设置 | `api_url`、`proxy_user`、`proxy_password` |
| 出口轮换 | `selection_mode`（`cycle` / `loadbalance`）、`exit_lifetime`、`exit_request_limit`、`exit_wait_timeout` |
| 可用性检测 | `check_url`、`check_on_use`、`check_concurrency` |
| 性能与并发 | `max_concurrent`、`max_concurrent_per_exit`、`auto_expand` |

示例请求：

```json
{
  "selection_mode": "cycle",
  "exit_lifetime": "0s",
  "exit_request_limit": 0,
  "exit_wait_timeout": "0s",
  "check_url": "",
  "check_on_use": false,
  "check_concurrency": 4,
  "max_concurrent": 0,
  "max_concurrent_per_exit": 0,
  "auto_expand": false
}
```

- `GET` 对凭证回显 `******`；`POST` 遇到 `******` 保留 Redis 中的原值。
- 配置以 Redis key `nekotunnel:tunnel:proxy:config` 为真相源，写后广播并经 30 秒定时兜底同步。
- 校验失败返回 400 且保留原配置。

## 7. 业务错误码

| code | 含义 |
|---|---|
| 0 | 成功 |
| 1001 | 参数错误 |
| 1002 | 鉴权失败 |
| 1003 | 时间戳超窗 |
| 1004 | 限流 |
| 2001 | 节点已注册（幂等返回） |
| 2002 | 容量已满 |
| 2003 | 节点不存在或已注销 |
| 2004 | 出口 IP 冲突 |
| 3001 | 端口池耗尽 |
| 3002 | frps 不可用 |
| 4001 | 无可用代理 |
| 4002 | 代理不存在或已过期 |
| 5001 | 内部错误 |
| 5002 | 依赖不可用（如 Redis） |

> 面板 API 不使用上述业务码，直接以 HTTP 状态码与 `error` 字段表达失败。
