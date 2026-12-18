# API Design (v1)

> This document is the authoritative specification for the NekoTunnel v1 API. Legacy interface semantics and encryption formats are described in [Protocol Reference](03-protocol.md); migration mapping is in section 11.

## 1. Rationale for the Redesign

| Current problem | New approach |
|---|---|
| Mixed paths (`sm2`, `admin/v1`, `server/v1` coexist) | Unified `/api/v1/` with resource-oriented naming |
| Two-step `GetRegisterServer` + `RegisterProxy` registration | One-step registration returning all tunnel configuration |
| Mixed GET / POST semantics | Strict HTTP method semantics |
| Full proxy-list fetch | Incremental-change API for on-demand gateway sync |
| Inconsistent authentication | Three credential classes by role, validated uniformly |
| No unified response structure | Unified `{code, message, data, request_id}` |
| Hardcoded routing by `ClientIP` | Determined by authenticated identity and parameters; no IP special cases |
| No version policy | `/api/v1/` prefix; legacy routes are not registered by the server |

## 2. Design Principles

1. **Resource-oriented** — paths represent resources (`nodes` / `proxies` / `pool`); HTTP methods represent actions.
2. **Role separation** — node, gateway, admin, and operational APIs are grouped with different permissions.
3. **Stateless** — any API instance can handle any request; state lives in Redis.
4. **Incremental first** — gateways primarily consume incremental changes; full queries are secondary.
5. **Idempotent and safe** — registration, heartbeat, and feedback APIs are idempotent.
6. **Clear compatibility boundary** — the server registers only v1 routes; legacy translation belongs at nginx or requires client migration.

## 3. API Overview

| Group | Prefix | Consumer | Authentication |
|---|---|---|---|
| Node API | `/api/v1/nodes` | neko-client | SM2 envelope + timestamp |
| Proxy API | `/api/v1/proxies` | neko-tunnel | API Key (`X-Neko-Key`) |
| Exit-pool API | `/api/v1/pool` | neko-tunnel | API Key |
| Region API | `/api/v1/regions` | gateway / admin panel | API Key |
| Admin API | `/api/v1/admin` | operations / panel | Bearer Token |
| Operational API | `/healthz` `/readyz` `/metrics` | nginx / monitoring | network restriction |

## 4. Common Conventions

### 4.1 Request Headers

| Header | Required | Description |
|---|---|---|
| `Content-Type` | Yes | `application/json` |
| `X-Request-Id` | No | Caller trace ID; server generates and echoes it |
| `X-Neko-Key` | Required for gateway APIs | Gateway API key |
| `Authorization` | Required for admin APIs | `Bearer <admin_token>` |
| `X-Real-IP` / `X-Forwarded-For` | Injected by nginx | Real client IP; server trusts only nginx |

### 4.2 Unified Response

```json
{
  "code": 0,
  "message": "ok",
  "data": {},
  "request_id": "7f3c1a2e-9b44-4c1d-8f0a-1e2d3c4b5a6f"
}
```

- `code = 0` means success; non-zero values are listed below.
- `data` holds business data and may be `null` on failure.
- `request_id` is used for end-to-end tracing and is present in all logs.

### 4.3 Error Codes

| Scope | Code | Meaning |
|---|---|---|
| Common | 0 | Success |
| Common | 1001 | Invalid parameter |
| Common | 1002 | Authentication failed |
| Common | 1003 | Timestamp expired / replay |
| Common | 1004 | Too many requests |
| Node | 2001 | Node already registered (idempotent result returned) |
| Node | 2002 | Registration capacity full |
| Node | 2003 | Node not found or deregistered |
| Node | 2004 | Exit IP conflict |
| Tunnel | 3001 | Port pool exhausted |
| Tunnel | 3002 | frps node unavailable |
| Proxy | 4001 | No available proxy |
| Proxy | 4002 | Proxy expired |
| System | 5001 | Internal error |
| System | 5002 | Dependency unavailable (Redis, etc.) |

### 4.4 Pagination

List APIs use `page` / `page_size`:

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

### 4.5 Idempotency

| API | Idempotency key |
|---|---|
| Register node | `export_ip` |
| Heartbeat | `node_id` + `export_ip` |
| Quality feedback | `request_id` (optional) |
| Allocate port | Internal Lua guarantees repeated requests return the same port |

## 5. Node API (neko-client)

### 5.1 Register Node (one step)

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

> The request body is still carried in an SM2 envelope; the fields shown here are the decrypted business JSON.

Response:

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

Key points:

- The server atomically allocates `(frps_addr, remote_port)`; the client connects directly to that frps after receiving the response.
- Repeated registration returns the same `node_id` and port (`code = 2001`, with `data` still populated).
- Successful registration writes to Redis immediately, making the exit visible to gateways.

### 5.2 Heartbeat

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

Response:

```json
{
  "code": 0,
  "data": {
    "status": "active",
    "expires_at": "2026-12-16T17:01:00Z"
  }
}
```

- Renews the Redis TTL by `node_id`; any instance can handle it.
- `stats` is optional and intended for future load-aware scheduling.

**Liveness**: the server uses the last heartbeat time as the sole signal. Clients report at `heartbeat_interval` from the registration response (20 seconds). The server timeout is 60 seconds, matching the Redis TTL. No heartbeat for 60 seconds means lost: the proxy mapping is deleted, the frp port is released, and a Pub/Sub change lets gateways remove the exit. Clients must actually send heartbeat requests and retry with backoff after a single failure. See [Protocol Reference](03-protocol.md) section 4.3.

### 5.3 Deregistration

```http
DELETE /api/v1/nodes/{node_id}
```

Response: `{"code":0,"message":"ok"}`

- Releases the port, deletes the proxy mapping, and publishes a change event.
- Calling again for a deregistered node returns `2003`.

### 5.4 Query Node Configuration (legacy flow support)

```http
GET /api/v1/nodes/config?export_ip=113.xx.xx.xx
```

For transitional two-step legacy clients; returns the same `frp` and `proxy_auth` fields as section 5.1.

### 5.5 Get Exit IP (myip)

```http
GET /api/v1/system/myip
```

Response: `{"code":0,"data":{"ip":"113.xx.xx.xx"}}`

Without proxy headers it falls back to the TCP peer `RemoteAddr`, which is useful for direct/local development. In production nginx sets `X-Real-IP` to provide the real exit IP. When the registration request's `export_ip` is empty, the same fallback order is used.

## 6. Proxy and Exit-pool APIs (neko-tunnel)

### 6.1 Query Proxy List

```http
GET /api/v1/proxies?city=4401&protocol=socks5&status=active&page=1&page_size=50
```

Response:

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

Filter parameters:

| Parameter | Description |
|---|---|
| `city` | City code; province fallback is handled by the server |
| `province` | Province code |
| `protocol` | `http` / `socks5` |
| `status` | `active` / `degraded` |
| `min_score` | Minimum health score |

### 6.2 Proxy Details

```http
GET /api/v1/proxies/{proxy_id}
```

### 6.3 Incremental Exit-pool Changes (recommended)

```http
GET /api/v1/pool/changes?since=12345
```

Response:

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

- `version` is the server's monotonically increasing version; the gateway sends it next time.
- `since = 0` returns the full set for cold start.
- Changes are guaranteed by Redis Pub/Sub plus version persistence and are instance-independent.
- Gateway polling should be 5 seconds; fetch again immediately when `has_more` is true.

> **Redis boundary**: gateways do not read Redis business data directly. The API tier assembles DTOs from Redis and exposes them through this API; the Redis Pub/Sub channel `nekotunnel:changes` carries only change version numbers, and gateways trigger this API after receiving one. See [Tunnel Go Refactor](10-tunnel-go-refactor.md).

### 6.4 Exit-pool Snapshot

```http
GET /api/v1/pool/snapshot
```

Returns the current full proxy set and version number for gateway cold start or cache rebuild.

### 6.5 Quality Feedback

```http
POST /api/v1/proxies/{proxy_id}/feedback

{
  "result": "failure",
  "reason": "connect_timeout",
  "latency_ms": 0
}
```

- `result`: `success` / `failure`
- `reason`: `connect_timeout` / `auth_failed` / `reset` / `slow`
- The server aggregates per-exit sliding windows; feedback affects health score and removal decisions.

## 7. Region API

```http
GET /api/v1/regions
```

Returns province/city codes and names for the panel and routing policies.

```http
GET /api/v1/regions/{code}/proxies
```

Equivalent to `GET /api/v1/proxies?city={code}` for hierarchical region calls.

## 8. Admin API

Requires `Authorization: Bearer <admin_token>`.

| Method | Path | Description |
|---|---|---|
| GET | `/api/v1/admin/nodes` | Node list (pagination, status filter) |
| GET | `/api/v1/admin/nodes/{node_id}` | Node details (with stats) |
| DELETE | `/api/v1/admin/nodes/{node_id}` | Force node offline |
| GET | `/api/v1/admin/proxies` | Proxy list |
| DELETE | `/api/v1/admin/proxies/{proxy_id}` | Delete a proxy |
| POST | `/api/v1/admin/proxies/cleanup` | Clean unavailable proxies (replaces `deleteAll`) |
| GET | `/api/v1/admin/ports/pool` | Port-pool usage overview |
| GET | `/api/v1/admin/stats` | Overview: node count, exit count, success rate |
| GET | `/api/v1/admin/stats/proxy-map` | Proxy map (replaces `ProxyMap`) |
| GET | `/api/v1/admin/config` | Read runtime configuration |
| PATCH | `/api/v1/admin/config` | Update runtime configuration (hot-applicable items) |
| GET | `/api/v1/admin/instances` | Online API instance list (distributed observability) |

Cleanup uses POST + asynchronous task and returns a task ID:

```json
{
  "code": 0,
  "data": { "task_id": "task_9c3f", "status": "running" }
}
```

## 9. Operational API

| Path | Description | Response |
|---|---|---|
| `GET /healthz` | Liveness probe | 200 / 503 |
| `GET /readyz` | Readiness probe, checks Redis | 200 / 503 |
| `GET /metrics` | Prometheus metrics | text |
| `GET /api/v1/system/info` | Version, instance ID, start time | JSON |

nginx health checks use `/healthz` and `/readyz` without authentication.

## 10. Authentication and Security

| Role | Credential | Transport | Validation point |
|---|---|---|---|
| Node | SM2 envelope + timestamp | request body | server decrypt + time window |
| Gateway | API Key | `X-Neko-Key` | nginx / server |
| Admin | Bearer Token | `Authorization` | server |
| Operations | Network isolation | internal / nginx restriction | nginx |

Additional constraints:

- nginx must override client-supplied `X-Real-IP` to prevent spoofing.
- `NEKO_TRUSTED_PROXIES` specifies trusted nginx CIDRs; proxy headers are honored only when the TCP source matches; otherwise `RemoteAddr` is used. Header IP values must be valid.
- Rate-limit admin APIs to prevent `cleanup` abuse.
- Manage gateway API keys separately from node SM2 keys to avoid lateral privilege escalation.

## 11. Compatibility Mapping and Migration

> The current `neko-server` registers no legacy compatibility routes (including `/api/v1/sm2/*`). The table below is for migration reference only; clients must call the new interfaces.

| Legacy API | New API | Current migration path |
|---|---|---|
| `POST /api/v1/sm2/GetRegisterServer` | `GET /api/v1/nodes/config` | Not registered by server; migrate client or translate at nginx |
| `POST /api/v1/sm2/RegisterProxy` | `POST /api/v1/nodes/register` | One-step registration; migrate client or translate at nginx |
| `POST /api/v1/sm2/ClientHeartbeat` | `POST /api/v1/nodes/{id}/heartbeat` | Resolve node_id by exit IP in translation layer |
| `DELETE /api/v1/sm2/DeleteClient` | `DELETE /api/v1/nodes/{id}` | Same as above |
| `GET\|POST /api/v1/sm2/myip` | `GET /api/v1/system/myip` | Not registered by server; translate at nginx if needed |
| `GET /api/v1/getproxy/{city}` | `GET /api/v1/proxies?city={city}` | Translate response structure at nginx |
| `GET /api/admin/v1/ProxyList` | `GET /api/v1/admin/proxies` | Remove ClientIP hardcoding in translation |
| `GET /api/admin/v1/ProxyMap` | `GET /api/v1/admin/stats/proxy-map` | Wrap response in unified structure |
| `GET /api/admin/v1/deleteAll` | `POST /api/v1/admin/proxies/cleanup` | Translate to POST at nginx |

Migration requirements:

1. Clients call the new APIs directly and do not rely on a server compatibility layer.
2. If legacy clients remain, use nginx for path translation; the server does not register legacy paths.
3. Translation only adapts request/response bodies; business logic keeps a single entry point.
4. Legacy paths returning 404 is expected behavior.

## 12. Version Evolution

- All new APIs use the `/api/v1/` prefix.
- Breaking changes move to `/api/v2/`; v1 remains for at least one release cycle.
- Non-breaking field additions do not bump the version; extend `data`.
- Deprecated APIs return `Deprecation: true` and a `Sunset` date in response headers.
