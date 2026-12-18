# API Reference

> This document lists the HTTP interfaces **actually exposed by the current code**, grouped by caller and listening process, to support integration and client generation.
> Design background and field constraints are in [API Design](09-api-design.md).

## 1. Service Entry Points

| Service | Default listener | API prefix | Response style |
|---|---|---|---|
| `neko-server` | `:8080` | `/api/v1/`, `/healthz`, `/readyz` | Unified envelope `{code,message,data,request_id}` |
| `neko-tunnel` panel | `:8081` (build-injected) | `/api/panel/` | Plain JSON; errors are `{"error":"..."}` |

Panel APIs have no independent authentication and must not be exposed directly to the public internet; restrict access with nginx or a private network.

## 2. Common Conventions

### 2.1 neko-server Unified Response

```json
{
  "code": 0,
  "message": "ok",
  "data": {},
  "request_id": "7f3c1a2e-9b44-4c1d-8f0a-1e2d3c4b5a6f"
}
```

- `code = 0` means success; non-zero codes are listed in section 8.
- `request_id` prefers the `X-Request-Id` request header; the server generates one when absent.
- `data` may be `null`.

### 2.2 neko-tunnel Panel Response

Success returns the business object directly. Failure returns HTTP 4xx/404 with:

```json
{ "error": "enabled boolean required" }
```

### 2.3 Authentication

| API group | Authentication |
|---|---|
| Node APIs (`/api/v1/nodes/*`) | SM2 envelope + timestamp (±30s), see [Protocol Reference](03-protocol.md) |
| Gateway APIs (`/api/v1/proxies/*`, `/api/v1/pool/*`) | Header `X-Neko-Key: <api_key>` |
| Admin APIs (`/api/v1/admin/*`) | Header `Authorization: Bearer <admin_token>` |
| Operational APIs (`/healthz`, `/readyz`, etc.) | No application auth; relies on private network / nginx restrictions |
| Panel APIs (`/api/panel/*`) | No application auth; relies on panel listen address and network isolation |

`X-Real-IP` and the first value of `X-Forwarded-For` are honored only when the TCP peer matches `trusted_proxies` and the header value is a valid IP; otherwise the TCP peer address is used directly.

## 3. Node APIs (neko-client)

### 3.1 One-step Registration

```http
POST /api/v1/nodes/register
Content-Type: application/json
```

The body is an SM2 envelope (`msg` is base64 ciphertext; plaintext JSON is accepted for debugging):

```json
{
  "export_ip": "198.51.100.20",
  "province": 440000,
  "city": 440300,
  "protocols": ["http", "socks5"],
  "timestamp": 1765968000
}
```

If `export_ip` is empty, the client IP is used. On success, `data` contains frp connection information:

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

Repeated registration of the same exit IP returns HTTP 200 with `code = 2001` and `data` containing the existing node result.

### 3.2 Heartbeat

```http
POST /api/v1/nodes/{id}/heartbeat
```

Business body inside the SM2 envelope:

```json
{
  "export_ip": "198.51.100.20",
  "stats": { "active_conns": 12, "bytes_tx": 1024, "bytes_rx": 2048 }
}
```

Success: `data = {"status":"active"}`. Missing node: HTTP 404 / `code = 2003`.

### 3.3 Deregistration

```http
DELETE /api/v1/nodes/{id}
```

Success: `data = null`. Missing node returns 404 / `code = 2003`.

### 3.4 Query frp Configuration (legacy flow compatibility)

```http
GET /api/v1/nodes/config?export_ip=198.51.100.20
```

Success: `data` is a map of frp connection information. Missing `export_ip` returns 400 / `code = 1001`.

### 3.5 Query Exit IP

```http
GET /api/v1/system/myip
```

Success: `data = {"ip":"198.51.100.20"}`; proxy headers are used only for trusted sources, otherwise the TCP peer address is returned.

## 4. Proxy and Exit-pool APIs (neko-tunnel)

All endpoints below require header `X-Neko-Key: <api_key>`.

### 4.1 Query Proxy List

```http
GET /api/v1/proxies?city=110100&province=110000&protocol=http
```

Query parameters are optional. Response:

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

### 4.2 Proxy Details

```http
GET /api/v1/proxies/{id}
```

Success: `data` is the proxy object. Missing or expired returns 404 / `code = 4002`.

### 4.3 Incremental Exit-pool Changes

```http
GET /api/v1/pool/changes?since=0
```

Response:

```json
{
  "version": 42,
  "changes": [{ "op": "upsert", "proxy": { "id": "p_xxx", "endpoint": "..." } }],
  "has_more": false
}
```

When `since >= version`, `changes` is an empty array.

### 4.4 Exit-pool Snapshot

```http
GET /api/v1/pool/snapshot
```

Returns `{"version": 42, "items": [...]}`.

### 4.5 Quality Feedback

```http
POST /api/v1/proxies/{id}/feedback
Content-Type: application/json

{ "result": "fail", "reason": "connect timeout" }
```

Success returns `data = null`.

## 5. Admin and Operational APIs

### 5.1 Admin APIs

All require `Authorization: Bearer <admin_token>`.

| Method | Path | Returned `data` |
|---|---|---|
| GET | `/api/v1/admin/nodes` | Node array |
| GET | `/api/v1/admin/stats` | `{"nodes": 12}` |
| GET | `/api/v1/admin/stats/proxy-map` | `{"proxies": [...]}` |
| POST | `/api/v1/admin/proxies/cleanup` | `{"task_id":"cleanup-1","status":"running"}` |

### 5.2 Operational APIs

| Method | Path | Description |
|---|---|---|
| GET | `/healthz` | `{"status":"up"}` |
| GET | `/readyz` | `{"status":"ready"}` when Redis is available; otherwise 503 / `code = 5002` |
| GET | `/api/v1/system/info` | `{"module":"neko-server"}` |
| GET | `/api/v1/system/myip` | `{"ip":"..."}` |

## 6. Panel APIs (neko-tunnel)

### 6.1 Exit List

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

### 6.2 Enable/Disable Exit

```http
POST /api/panel/exits/{id}/enabled
Content-Type: application/json

{ "enabled": false }
```

Success: `{"id":"e1","enabled":false}`. Missing `enabled` returns 400; if exit control is not injected, returns 404.
The source of truth is Redis set `nekotunnel:tunnel:exits:disabled`, broadcast over Pub/Sub.

### 6.3 Statistics Overview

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

### 6.4 Sync Status

```http
GET /api/panel/status
```

Returns `{"version":42,"connected":true}`.

### 6.5 Manual Sync

```http
POST /api/panel/sync
```

Success: `{"triggered":true}`; returns 404 if no sync trigger is injected. Used for manual reconnection from the panel when `neko-server` starts later; the background also retries at `poll_interval`.

### 6.6 Access-control Rules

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

The whitelist is a credential-bypass list only; the blacklist takes priority for rejection; `bypass` is the destination bypass list. Validation failures return 400.

### 6.7 Runtime Logs

```http
GET /api/panel/logs?category=all&level=IMPORTANT&q=timeout&limit=300
```

| Parameter | Values |
|---|---|
| `category` | `all` / `access` / `proxy` / `register` |
| `level` | empty / `IMPORTANT` / `INFO` / `WARNING` / `ERROR` / `CRITICAL` |
| `q` | Case-insensitive message substring |
| `limit` | Default 200, maximum 1000 |

Response:

```json
{
  "items": [
    {
      "time": "2026-12-17 16:33:15",
      "category": "access",
      "level": "WARNING",
      "message": "[failure] client ... reason dial failed"
    }
  ],
  "total": 1,
  "counts": { "access": 1, "proxy": 0, "register": 0 }
}
```

### 6.8 Proxy Runtime Configuration

```http
GET /api/panel/proxy-config
POST /api/panel/proxy-config
Content-Type: application/json
```

Configuration has four groups:

| Group | Fields |
|---|---|
| Source settings | `api_url`, `proxy_user`, `proxy_password` |
| Exit rotation | `selection_mode` (`cycle` / `loadbalance`), `exit_lifetime`, `exit_request_limit`, `exit_wait_timeout` |
| Availability checks | `check_url`, `check_on_use`, `check_concurrency` |
| Performance and concurrency | `max_concurrent`, `max_concurrent_per_exit`, `auto_expand` |

Example request:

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

- `GET` returns `******` for credentials; `POST` with `******` keeps the original value in Redis.
- The source of truth is Redis key `nekotunnel:tunnel:proxy:config`; writes are broadcast and synchronized with a 30-second timer fallback.
- Validation failures return 400 and preserve the original config.

## 7. Business Error Codes

| code | Meaning |
|---|---|
| 0 | Success |
| 1001 | Invalid parameter |
| 1002 | Authentication failed |
| 1003 | Timestamp outside window |
| 1004 | Rate limited |
| 2001 | Node already registered (idempotent return) |
| 2002 | Capacity full |
| 2003 | Node missing or deregistered |
| 2004 | Exit IP conflict |
| 3001 | Port pool exhausted |
| 3002 | frps unavailable |
| 4001 | No available proxy |
| 4002 | Proxy missing or expired |
| 5001 | Internal error |
| 5002 | Dependency unavailable (for example Redis) |

> Panel APIs do not use these business codes; failures are expressed directly with HTTP status codes and the `error` field.
