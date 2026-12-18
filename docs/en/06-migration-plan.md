# Migration Plan

## 1. Reference Sources (Not Implementation Blueprints)

Reference repositories are used only to align business semantics and protocol formats; the concrete implementation follows [High-performance Design](07-performance.md).

| Component | Reference | Usable material | Implementations not inherited |
|---|---|---|---|
| Client | frp client reference | Registration flow, SM2 envelope, frp configuration | goproxy, `panic + sleep(5h)`, random port probing |
| Server | frp server reference + proxy query reference | Route semantics, Redis fields, frps | Full mapping scans, per-entry TTL checks |
| Gateway | [ProxyCat](https://github.com/honmashironeko/ProxyCat) | Dual-protocol semantics, health-score model | Python single-process data plane |

## 2. Key Gap

> **Must be resolved first**: the proxy-query reference contains only three query APIs: `getproxy` / `ProxyList` / `deleteAll`. The registration APIs required by clients (`GetRegisterServer`, `RegisterProxy`, `ClientHeartbeat`, `DeleteClient`, `myip`) and frps live in the frp server reference.

**Decision**: use the frp server reference as the backbone for `neko-server` (frps + all registration APIs), then merge in the query and cleanup logic from the proxy-query reference to form a single server process.

## 3. Work Breakdown

### P0 — Must Complete

| # | Task | Source | Target | Acceptance |
|---|---|---|---|---|
| P0-1 | Merge server capabilities | frp server reference + proxy query reference | `cmd/neko-server` | One process provides frps, registration APIs, and query APIs |
| P0-2 | Externalize configuration | `internal/config.go` etc. | `internal/config` | No production addresses, keys, or credentials in code |
| P0-3 | Client SOCKS5 support | goproxy | `internal/proxy` | Local proxy handles the SOCKS5 handshake |
| P0-4 | Dynamic port allocation | `getFreePort()` | `internal/registry` | Free port issued at registration without conflicts |
| P0-5 | Real heartbeat | `HttpClientHeartbeat` | `internal/registry` | Client sends real requests every 20 seconds; server removes nodes and releases ports after 60 seconds without heartbeat |
| P0-6 | Admin API authentication | none | `internal/api` | Admin requests without a token are rejected |
| P0-7 | High-performance data plane | Reference proxy implementation | `internal/proxy` | Custom dual-protocol single-port listener, zero-copy relay, buffer pool; no goproxy; client and gateway implementations separated by role |
| P0-8 | Server state layer | Full Redis mappings | `internal/store` | Redis is the only source of truth; in-memory indexes are reduced to short-TTL caches |
| P0-9 | Stateless API | Single-instance in-process state | `cmd/neko-server` | Any instance can handle any request; no state lost on restart |
| P0-10 | Global port pool | `getFreePort()` | `internal/registry` | Redis Lua atomic allocation; no conflicts across instances |
| P0-11 | API v1 refactor | Mixed legacy paths | `internal/api` | Resource-oriented APIs per [API Design](09-api-design.md); server registers no legacy compatibility routes |
| P0-12 | Gateway Go refactor | ProxyCat Python | `cmd/neko-tunnel/` | All-Go dual-protocol listener and relay; binary named `neko-tunnel` |
| P0-13 | Full build-time config injection | Runtime config files | all three services | All configuration fixed at build time by `nekotool`; no runtime config files or env overrides |
| P0-14 | Build CLI | Hand-written `-ldflags` | `cmd/nekotool` | Config-driven keygen / build client / build server / build tunnel / build all / verify |

### P1 — Important

| # | Task | Source | Target | Acceptance |
|---|---|---|---|---|
| P1-1 | Graceful shutdown | Signal handlers | `Shutdown()` | No stale exits remain after normal exit |
| P1-2 | Error handling | `panic + sleep(5h)` | Backoff retry + structured logs | Network errors do not block for long periods |
| P1-3 | TTL and fallback probing | none | Redis TTL + `deleteAll` | Exits disappear automatically after a client is killed |
| P1-4 | Gateway API integration | ProxyCat `api` source | `cmd/neko-tunnel/` | Gateway consumes proxies returned by NekoServer |
| P1-5 | Unified authentication | Per-service implementations | Shared credential configuration | Services interoperate with consistent credentials |
| P1-6 | Docker orchestration | ProxyCat Dockerfile | `deploy/` | One command starts Redis + server + tunnel |
| P1-7 | Timing-wheel heartbeat | Per-entry TTL | `internal/registry` | O(1) expiry detection |
| P1-8 | Tunnel multiplexing | One TCP per exit | `internal/frp` | Connection pool + yamux; multiple sessions per connection |
| P1-9 | Performance baseline | none | `deploy/bench/` | Meets targets in [High-performance Design](07-performance.md) with observable metrics |
| P1-10 | nginx aggregation config | none | `deploy/nginx/` | upstream + real-IP forwarding + health checks |
| P1-11 | Cache invalidation | none | `internal/store` | Pub/Sub invalidation + short TTL; consistent multi-instance caches |
| P1-12 | Incremental exit-pool sync | Full fetch | `internal/api` | Version number + Pub/Sub incremental changes; gateway syncs on demand |
| P1-13 | Gateway state sync | Direct-Redis idea | `internal/sync` | API increments + Pub/Sub version notifications; no Redis business-data reads |

### P2 — Optimization

| # | Task | Description |
|---|---|---|
| P2-1 | Web panel enhancements | Show online exit nodes and server connection status |
| P2-2 | Unified monitoring | Log aggregation and metrics exposure |
| P2-3 | Capacity and rate limiting | Limit by region/node to prevent overload |
| P2-5 | Canary switch | Hot switch among `local` / `api` / `pool` sources |

## 4. Target Code Structure

```text
NekoTunnel/
├── cmd/
│   ├── neko-client/main.go
│   ├── neko-server/main.go
│   ├── neko-tunnel/main.go    # ProxyCat Go refactor, binary neko-tunnel
│   └── nekotool/main.go
├── internal/
│   ├── config/
│   ├── crypto/
│   ├── frp/
│   ├── proxy/             # proxy listener and relay (client/gateway separated by role)
│   ├── pool/
│   ├── sync/
│   ├── access/
│   ├── stats/
│   ├── panel/
│   ├── registry/
│   ├── store/
│   └── api/
├── deploy/
│   └── docker-compose.yml
└── docs/
```

## 5. Milestones

```mermaid
gantt
    title NekoTunnel Implementation Milestones
    dateFormat YYYY-MM-DD
    section Foundation
    M1 Docs finalized :done, m1, 2026-12-16, 1d
    section P0
    M2 Server merge + config externalization :m2, 2026-12-17, 3d
    M3 Client protocol + heartbeat :m3, 2026-12-20, 3d
    M4 Gateway integration :m4, 2026-12-23, 2d
    section P1
    M5 Fault tolerance + deployment orchestration :m5, 2026-12-25, 3d
    section P2
    M6 Panel + monitoring enhancements :m6, 2026-12-28, 3d
```

> Dates are suggested; follow the actual development pace.

## 6. Task Dependencies

```mermaid
flowchart LR
    A[P0-1 Server merge] --> B[P0-10 Global port pool]
    A --> C[P0-6 API authentication]
    B --> D[P0-5 Heartbeat + TTL]
    A --> F[P0-2 Config externalization]
    F --> G[P0-3 SOCKS5]
    G --> P[P0-7 High-performance data plane]
    A --> Q[P0-8 State layer]
    Q --> U[P0-9 Stateless API]
    D --> R[P1-7 Timing wheel]
    P --> E[P1-4 Gateway integration]
    U --> E
    R --> E
    E --> K[P1-8 Tunnel multiplexing]
    E --> H[P1-6 Docker orchestration]
    U --> V[P1-10 nginx aggregation]
    Q --> W[P1-11 Cache invalidation]
    U --> X[P0-11 API v1]
    X --> Y[P1-12 Incremental sync]
    G --> Z[P0-12 Gateway Go]
    Z --> E
    Y --> AA[P1-13 Gateway sync]
    AA --> E
    V --> E
    W --> E
    K --> L[P1-9 Performance benchmark]
    H --> L
```

## 7. Risks and Mitigations

| Risk | Impact | Mitigation |
|---|---|---|
| Server source split across two cmd projects | Route/init conflicts during merge | Build a route inventory first, migrate one by one, keep original files |
| Hardcoded SM2 keys | Unsafe deployment | Externalize in P0, then rotate keys |
| SOCKS5 client implementation cost | Delays P0 | Two-port approach is acceptable first: HTTP goproxy + separate SOCKS5 listener |
| Legacy client compatibility | Upgrade-time call failures | Migrate clients to new APIs, or translate at nginx |
| Redis data-structure changes | Old data invalidated | Dual-write transition or migration script |
| High-performance design cost | Longer delivery cycle | Phase the data plane: dual protocol + zero-copy first, then multiplexing and index optimization |
| Performance targets missed | Scale ceiling | Use benchmark baseline and tune item by item per [High-performance Design](07-performance.md) |
| Multi-instance state inconsistency | Dirty cache reads, exit misjudgment | Redis source of truth + Pub/Sub invalidation + short TTL |
| Port allocation conflicts | Duplicate tunnel ports | Redis Lua atomic allocation, retry on allocation failure |
| Legacy paths during API migration | Legacy clients get 404 | Server keeps only v1 APIs; compatibility translation belongs at nginx |
| Gateway Go refactor workload | Longer delivery cycle | Phased migration: proxy and exit pool first, then sync and panel, with canary replacement |

## 8. Definition of Done

- All P0 acceptance checks pass; the three services complete one end-to-end register → query → forward → deregister flow.
- All P1 acceptance checks pass; after killing a client, exits are removed within 60 seconds and gateways remove them within 1 second.
- Performance benchmarks meet the targets in [High-performance Design](07-performance.md) section 2 with no memory leaks.
- All 10 items in the [Distributed Deployment](08-distributed-deployment.md) acceptance checklist pass.
- API v1 acceptance passes; legacy paths return 404, and legacy clients are migrated or translated at nginx.
- The gateway runs fully in Go with no Python dependency; the data plane performs no external state lookups.
- All 16 items in the deployment guide checklist pass.
- No hardcoded keys or production addresses remain in the repository.
