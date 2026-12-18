# High-performance Design

## 1. Design Stance

**Reference implementations are used only for business semantics and protocol formats; they are not implementation blueprints for NekoTunnel.**

- Protocols may be reused: registration flow, SM2 envelope, frp configuration, Redis field semantics.
- All hot paths are redesigned; technical debt from references is not inherited.
- The goal is low latency, high concurrency, and low resource usage, not the smallest possible migration diff.

Items explicitly not inherited:

| Reference implementation | Reason not to inherit |
|---|---|
| goproxy as local proxy | HTTP-layer parsing overhead and no native SOCKS5 |
| `panic + sleep(5h)` error handling | Slow recovery and long process downtime |
| `getFreePort()` random probing | Conflict retries and uncontrolled allocation |
| Full Redis mapping scans | O(N) queries degrade linearly as node count grows |
| Per-entry TTL checks | Heartbeat and expiry overhead grows with node count |
| Python single-process asyncio data plane | GIL limits in CPU-heavy scenarios |

## 2. Performance Targets (Proposed, to be Confirmed)

| Metric | Target | Notes |
|---|---|---|
| Concurrent connections per gateway | ≥ 10,000 | Long-lived tunnel scenario |
| Added forwarding latency | P99 ≤ 1 ms | Excludes exit-node network latency |
| Throughput per exit | ≥ 100 Mbps | Limited by the exit link |
| Server registration QPS | ≥ 1,000 | Batch node onboarding |
| Exit scale response | ≤ 1 s | Gateway removal/recovery after server detects loss, excluding the 60-second heartbeat detection window |
| Heartbeat expiry detection | O(1) | Timing wheel, not traversal |
| Gateway memory | ≤ 512 MB @ 10k connections | Includes buffer pool and connection state |
| Port allocation | O(1), zero-conflict retry | Bitmap + atomic operation |

> These are design targets; actual values must be confirmed with benchmark results and the deployment environment.

## 3. Architecture-level Decisions

| # | Decision | Rationale |
|---|---|---|
| D1 | **Unified Go across the stack** | No GIL overhead in forwarding or control plane; ProxyCat is fully refactored in Go and deployed as one binary |
| D2 | **Zero-copy relay + buffer pool** | Fewer allocations and syscalls; `splice` optimization on Linux |
| D3 | **Tunnel connection multiplexing** | One frp connection carries multiple sessions, reducing TCP handshakes and connection count |
| D4 | **In-memory hot index (cache) + Redis as sole source of truth** | Redis is authoritative across instances; in-memory indexes are short-TTL caches invalidated by Pub/Sub |
| D5 | **Timing-wheel heartbeat** | O(1) expiry detection without scanning every record |
| D6 | **Fine-grained locks / lock-free structures** | `sync.Map`, `atomic.Value`, avoiding global lock contention |
| D7 | **Batch writes** | Redis pipeline reduces round trips |

## 4. High-performance Approach by Component

### 4.1 Client · neko-client

| Concern | Approach |
|---|---|
| Local proxy | Custom single-port SOCKS5 + HTTP dual-protocol listener, routed by first byte, **not goproxy** |
| Data relay | `splice(2)` on Linux / `io.CopyBuffer` + `sync.Pool` for reusable buffers |
| Exit probing | Concurrent batch queries, asynchronous initiation, degrade on timeout |
| Registration | Exponential backoff with jitter to avoid mass simultaneous onboarding |
| Heartbeat | 20-second event-driven reporting with backoff on failure, without blocking the data plane |
| Tunnel | frpc connection pool + yamux multiplexing; multiple sessions per connection |
| Logging | zerolog asynchronous writes; no logging on hot paths |
| Shutdown | `Shutdown()` orchestrates deregistration → tunnel close → listener stop |

### 4.2 Server · neko-server

| Concern | Approach |
|---|---|
| Proxy directory | Redis is authoritative; in-memory index (`sync.Map`) is a short-TTL cache invalidated by Pub/Sub |
| Port allocation | Redis Lua global port pool with O(1) atomic allocation; in-instance bitmap cache accelerates lookups |
| Heartbeat | Timing wheel manages TTL; expiry callback deletes index entries directly |
| Redis writes | Pipeline batch commits instead of one round trip per record |
| Query APIs | Prebuilt city/province indexes returning in-memory objects; avoid `KEYS` full scans |
| Authentication | Cache SM2 decryption results per session to avoid repeated decryption |
| HTTP | gin release mode, access log disabled, separate rate limits for admin APIs |
| Capacity | Atomic counter for registration capacity with fast rejection when full |

### 4.3 Gateway · neko-tunnel

| Concern | Approach |
|---|---|
| Data plane | Go implements all forwarding core; zero GIL and zero-copy relay |
| Control plane | Go implements state sync and panel backend; frontend static assets reused |
| Exit selection | Ready queue (O(1) to take an available exit), not traversal of a scored list |
| Health scoring | Incremental updates with windowed aggregation instead of full recomputation |
| Failure attribution | Sliding-window atomic counters per exit |
| State sync | Incremental fetch from the server instead of full polling |
| Panel | Reads data-plane state through internal APIs, without sharing memory |

### 4.4 Tunnel Layer · frp

| Concern | Approach |
|---|---|
| Multiplexing | yamux; one TCP connection carries multiple sessions |
| Protocol | TCP + TLS by default; QUIC / KCP optional for high-latency links |
| Handshake | Authenticate once with token and reuse within the session |
| Compression | Configurable toggle, traded against link bandwidth |
| Connection count | Target one long-lived connection per exit node, not one per request |

## 5. Technology Comparison

| Scenario | Reference approach | High-performance approach | Trade-off |
|---|---|---|---|
| Local proxy | goproxy | Custom dual-protocol listener | More development, lower latency, controllable features |
| Data-plane language | Python asyncio | Go | No GIL, higher connection density |
| Proxy directory | Full Redis mappings | Redis source of truth + in-memory cache | More memory, lower query latency, multi-instance consistency |
| Port allocation | Random + probing | Bitmap + atomic | More deterministic, fewer conflicts |
| Heartbeat expiry | Per-entry TTL | Timing wheel | O(N) → O(1) |
| Tunnel connections | One TCP per exit | Connection pool + yamux | Fewer connections and less handshake overhead |

## 6. Performance Validation

### 6.1 Benchmark Scenarios

1. **Proxy forwarding** — 10k concurrent long connections with sustained transfer; measure throughput and P99 latency.
2. **Registration storm** — N clients register simultaneously; measure server QPS and error rate.
3. **Heartbeat scale** — heartbeats from 10k exit nodes; measure expiry-detection time and CPU.
4. **Failure removal** — batch-kill clients; measure time from failure to removal.
5. **Memory baseline** — steady-state memory usage at 10k connections.

### 6.2 Observability Metrics

- Throughput (Mbps), connection count, P50/P99 latency
- Memory per connection, GC pause time
- Registration QPS, heartbeat processing time
- Exit-removal latency, false-removal rate

### 6.3 Acceptance Gates

- Meet all targets in section 2.
- No memory leak during benchmarks (steady-state memory fluctuation < 10%).
- End-to-end removal: server detects loss within 60 seconds after heartbeat stops; gateway removes the exit within 1 second after detection; false-removal rate is zero.

## 7. Open Questions

| Item | Needs confirmation |
|---|---|
| Scale | Number of exit nodes and maximum concurrent connections per gateway |
| Targets | Whether the values in section 2 need adjustment |
| Environment | Deployment machine type, network link (bandwidth / RTT), cross-region or not |
| Panel assets | Whether the existing ProxyCat `web/` directory can be reused directly |
| Compatibility | Whether legacy client plaintext protocol must be supported |
