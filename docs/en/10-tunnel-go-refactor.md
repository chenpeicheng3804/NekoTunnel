# Tunnel Go Refactor

## 1. Refactor Decision

ProxyCat is **fully refactored in Go**; no Python runtime is retained.

| Item | Original approach (ProxyCat) | New approach |
|---|---|---|
| Data-plane language | Python asyncio | Go |
| Control plane / panel | Python | Go (frontend static assets may be reused) |
| Configuration format | INI | YAML / environment variables |
| Deployment | Python + pip | Single binary + Docker |

Reasons:

1. No GIL, giving higher concurrency density for long-lived connections
2. Unified technology stack with client/server, sharing protocol and utility libraries
3. Single-binary deployment with no Python dependency or version management
4. High-performance techniques such as zero-copy relay, `sync.Pool`, and atomic counters are directly available

> ProxyCat's business semantics (dual protocol, exit pool, health scoring, lists, panel) are preserved; the implementation is fully rewritten.

## 2. Proxy Integration: Data-channel Decision

### 2.1 Comparison of Three Approaches

| Approach | Hot-path latency | Coupling | Security | Realtime | Consistency |
|---|---|---|---|---|---|
| Gateway reads Redis business data directly | Lowest | High: coupled to Redis schema | Poor: exposes Redis credentials and write risk | High: Pub/Sub available | Naturally consistent |
| Pure API polling | Low (not on hot path) | Low: DTO-oriented | Good: API Key | Weak: depends on polling interval | Good |
| **API increments + Pub/Sub notification** | **Low (not on hot path)** | **Low** | **Good** | **High (seconds)** | **Good** |

### 2.2 Recommended Approach

```mermaid
flowchart LR
    R[(Redis authoritative state)] -->|Pub/Sub: version only| T[neko-tunnel sync module]
    T -->|GET /api/v1/pool/changes?since=N| N[Nginx]
    N --> S[neko-server]
    S --> R
    T --> P[In-memory exit pool]
    P --> D[Data-plane exit selection: pure memory]
```

Layer responsibilities:

| Layer | Data source | Description |
|---|---|---|
| **Data plane** | Local in-memory exit pool | Selects exits and forwards traffic, **zero external queries** |
| **Control plane** | API incremental endpoint | `GET /api/v1/pool/changes?since=` returns normalized DTOs |
| **Realtime notification** | Redis Pub/Sub | Carries only change version numbers, not proxy details; triggers incremental fetch |

### 2.3 Why Not Read Redis Business Data Directly

1. **Storage-layer coupling** — the gateway must understand Redis key structure and field semantics; schema changes require updating every gateway instance.
2. **Expanded permissions** — the gateway must hold Redis credentials; a leak would allow direct read/write access to the proxy directory.
3. **Bypassed central policy** — region filtering, health scoring, and field compatibility would have to be reimplemented in the gateway.
4. **Loss of unified observability** — the API layer has `request_id`, rate limiting, and audit; direct Redis access has no call chain.
5. **Limited benefit** — state synchronization is not on the data-plane hot path; the extra API hop has no effect on forwarding latency.

### 2.4 Boundary Constraints

- The gateway **does not directly read** proxy business data from Redis.
- The gateway **may subscribe** to Redis Pub/Sub, but the channel carries only version numbers; the subscription account is read-only and limited to that channel.
- Proxy entries returned by the API are normalized DTOs; fields follow [API Design](09-api-design.md).
- `since = 0` triggers a full sync for cold start and cache rebuild.
- If Redis or the API is unavailable, the gateway keeps serving from its local in-memory pool and does not block the data plane.

## 3. Target Code Structure

```text
cmd/neko-tunnel/
├── main.go
├── buildinfo.go   # build-time injected variables
└── web/            # frontend static assets (reusing ProxyCat)

internal/          # gateway logic in the shared root internal package
├── proxy/         # single-port HTTP/SOCKS5 listener, zero-copy relay
├── pool/          # exit pool: ready queue, health scoring, failure attribution, auto-expansion
├── sync/          # API incremental fetch + Redis Pub/Sub notification
├── access/        # IP allow/deny lists, authentication, bypass list
├── stats/         # access records, domain statistics, logs
├── panel/         # Web panel: Go embed static assets + internal API
└── config/        # configuration loading
```

## 4. Capability Alignment

| ProxyCat capability | Go implementation | Key technique |
|---|---|---|
| HTTP / SOCKS5 on one port | `internal/proxy` | Peek first byte to distinguish protocols, one TCP listener |
| Three proxy sources | `internal/pool` | `local` / `api` / `pool`; `api` is primary after integration |
| Concurrent multi-exit use, load distribution | `internal/pool` | Atomic load counters + ready queue |
| Failure-ratio removal | `internal/pool` | Sliding-window atomic counters distinguishing jitter from bad exits |
| Automatic peak expansion | `internal/pool` | Dual-threshold hysteresis to avoid oscillation |
| Exit health scoring | `internal/pool` | Incremental updates instead of full recomputation |
| Exit authentication | `internal/access` | HTTP Basic / SOCKS5 username and password |
| IP allow/deny lists | `internal/access` | Prefix-tree matching and priority decision |
| Bypass list | `internal/access` | Destination domain / IP direct connection |
| Access records and statistics | `internal/stats` | Asynchronous batch writes, no data-plane blocking |
| Web panel | `internal/panel` | Go embed + internal API |
| Chinese/English UI and light/dark themes | `web/` | Static assets reused |

## 5. Key Implementation Points

### 5.1 Dual Protocol on One Port

```text
TCP accept -> peek first byte
├─ 0x05 -> SOCKS5 handshake
└─ other -> HTTP request line / CONNECT
```

`bufio.Reader.Peek(1)` inspects without consuming, then dispatches to the appropriate handler.

### 5.2 Zero-copy Relay

```go
// Prefer splice on Linux; fall back to io.CopyBuffer on other platforms.
// Buffers come from sync.Pool to avoid per-connection allocation.
```

### 5.3 Exit Pool

- Ready queue uses `chan *Exit`; selecting an exit is O(1).
- Load and health score use `atomic` updates.
- Failure attribution uses per-exit sliding windows with dual-threshold expansion/recovery.
- Exit capacity is bound to connection tasks and passed explicitly.

### 5.4 State Synchronization

```text
Start -> full sync with since=0 -> incremental mode
Subscribe to Redis Pub/Sub "nekotunnel:changes" -> receive version -> fetch /pool/changes?since=N
Network error -> backoff retry -> local pool keeps serving
```

## 6. Configuration Migration

INI → YAML, main mappings:

| Original INI | New configuration |
|---|---|
| `[server] listen_port` | `server.listen_addr` |
| `[proxy] source / api_url` | `pool.source` / `server.api_url` |
| `[auth] user / password` | `access.credentials` |
| `[access] whitelist / blacklist / bypass` | `access.whitelist` / `blacklist` / `bypass` |
| `[panel] port / language / theme` | `panel.addr` / `language` / `theme` |

New section:

```yaml
sync:
  api_url: http://neko-server/api/v1
  api_key: ${NEKO_API_KEY}
  poll_interval: 5s
  pubsub_enabled: true
  redis_addr: ${NEKO_REDIS_ADDR}
  redis_db: ${NEKO_REDIS_DB}
  redis_username: tunnel_sub
  redis_password: ${NEKO_PUBSUB_PASSWORD}
  # Writable account dedicated to rule persistence, separate from the read-only subscription account
  access_redis_username: ${NEKO_ACCESS_REDIS_USERNAME:-}
  access_redis_password: ${NEKO_ACCESS_REDIS_PASSWORD:-}
  pubsub_channel: ${NEKO_PUBSUB_CHANNEL:-nekotunnel:changes}
```

## 7. Web Panel

- Frontend static assets reuse ProxyCat's existing `web/` directory.
- The backend implements panel data APIs in Go and packs them into the binary with `embed.FS`.
- Panel data comes from the local exit pool and `stats` module; it does not access Redis directly.

## 8. Migration Steps

1. Implement dual-protocol listener and relay in Go, starting with a working local proxy.
2. Port the exit pool and health-scoring logic.
3. Implement state synchronization (API increments + Pub/Sub).
4. Port lists, authentication, and statistics.
5. Integrate the panel and canary-replace Python instances.
6. Remove the Python runtime after stabilization.

## 9. Acceptance

| # | Item | Expected |
|---|---|---|
| 1 | Dual protocol on one port | Both HTTP and SOCKS5 work |
| 2 | Exit-pool sync | Gateway sees a new exit within 1 second after registration |
| 3 | Removal realtime | After the server's 60-second heartbeat timeout detects a lost node, Pub/Sub tells the gateway to remove it within 1 second |
| 4 | Data-plane independence | Existing exits keep forwarding after the API is disconnected |
| 5 | Cold start | Full sync with `since=0` succeeds |
| 6 | Deployment form | Single binary runs with no Python dependency |
