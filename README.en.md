# NekoTunnel

> **Read before implementation: [RULES.md](RULES.md)** — mandatory project rules covering configuration injection, heartbeats, APIs, the data plane, and acceptance criteria.

SOCKS5 proxy pool × frp NAT traversal — one tunnel, unlimited exits.

NekoTunnel registers distributed exit nodes with a central server through frp tunnels. The gateway then aggregates them into a unified proxy entry point, providing HTTP/SOCKS5 dual-protocol proxying with region-aware routing.

> **Status: implemented.** All three services and the build CLI are in place. Business configuration is injected at build time by `nekotool`; runtime proxy configuration and access rules use Redis as the source of truth.
>
> **Implementation stance:** reference projects are used only to align protocol and business semantics; none of their hot-path code is reused. All hot paths were redesigned for high performance. See [High-performance Design](docs/en/07-performance.md).

## Architecture Overview

```mermaid
flowchart LR
    subgraph ExitNode["Exit node · neko-client"]
        C1[HTTP/SOCKS5 local proxy]
        C2[Exit IP / region probe]
        C3[Register + heartbeat]
        C4[frpc]
        C1 --> C2 --> C3 --> C4
    end

    subgraph Center["Central node · distributed"]
        N[Nginx API aggregation]
        S1[neko-server-1]
        S2[neko-server-N]
        R[(Redis shared state)]
        F[frps node group]
        N --> S1
        N --> S2
        S1 --> R
        S2 --> R
    end

    subgraph Gateway["Tunnel gateway · neko-tunnel"]
        T1[HTTP/SOCKS5 listener]
        T2[Proxy pool + health scoring]
        T3[Web admin panel]
        T1 --> T2 --> T3
    end

    C4 -- direct to assigned frps --> F
    C3 -- SM2 encrypted registration --> N
    R -- proxy list API --> T2
```

## Component Responsibilities

| Component | Source directory | Reference project | Language | Responsibility |
|---|---|---|---|---|
| Client | `cmd/neko-client` | [frp](https://github.com/fatedier/frp) | Go | Exit node: local proxy, region probe, registration, frpc tunnel, heartbeat |
| Server | `cmd/neko-server` | [frp](https://github.com/fatedier/frp) | Go | Central node: frps, registry, Redis directory, proxy query API |
| Gateway | `cmd/neko-tunnel` | [ProxyCat](https://github.com/honmashironeko/ProxyCat) | Go | Gateway: dual-protocol listener, proxy pool rotation, health scoring, Web panel |

## Core Features

- **Dual-protocol entry** — accepts HTTP and SOCKS5 on one port; the exit path first issues HTTP CONNECT to the exit's local proxy, then relays raw TLS bytes
- **Region-aware routing** — selects exits by province/city code with cycle and health-score-weighted modes
- **Dynamic registration** — exits register automatically on startup and deregister on shutdown, with Redis TTL fallback
- **Tunnel traversal** — frp TCP tunnels with token authentication and TLS; no public IP required on the exit node
- **Distributed aggregation** — stateless multi-instance API, nginx Layer-7 aggregation, Redis shared state, independently scalable frps
- **Health rotation** — rotates exits by live load and failure ratio; unhealthy exits are removed and recover automatically
- **Runtime configuration** — proxy configuration and access rules prefer Redis, fall back to injected values, and write back; Pub/Sub plus a 30-second timer provide fallback synchronization
- **Unified operations** — Web panel with same-page stat card filtering, exit enable/disable, proxy configuration, access control, and live log copying

## Quick Build and Deployment

### 1. Build

The build machine requires Go 1.23+ and GNU Make. Run from the repository root:

```bash
# Build-time variables for a minimal single-host validation; replace them for production
export NEKO_API_DOMAIN='http://127.0.0.1:8080'
export NEKO_PROXY_PASS='<proxy-password>'
export NEKO_ADMIN_TOKEN='<admin-token>'
export NEKO_API_KEY='<api-key>'
export NEKO_REDIS_PASSWORD='<redis-password>'
export NEKO_REDIS_USERNAME='default'
export NEKO_TRUSTED_PROXIES='127.0.0.1/32'

# Build nekotool, generate missing keys, and build all three services
make
make verify
```

Artifacts: `bin/neko-client-<goos>-<goarch>` (per the platform list in `nekotool.yaml`), `bin/neko-server`, `bin/neko-tunnel`, and `bin/nekotool`.

> `NEKO_REDIS_USERNAME=default` is only for minimal validation without Redis ACLs. Production should use a read-only `tunnel_sub` account and a separate writable account. Set `NEKO_TRUSTED_PROXIES` to the actual nginx CIDR in production. Real values may also be kept in the untracked `nekotool.local.yaml`.

### 2. Single-host Startup (Minimal Validation)

```bash
# 1) Redis: use the same password as NEKO_REDIS_PASSWORD; skip if Redis is already running locally
docker run -d --name neko-redis -p 6379:6379 redis:7-alpine \
  redis-server --requirepass "$NEKO_REDIS_PASSWORD"

# 2) Central server: API :8080, frps :7000
./bin/neko-server

# 3) Tunnel gateway: proxy :1080, Web panel :8081
./bin/neko-tunnel

# 4) Exit client: Linux amd64 example; choose the artifact for your platform
./bin/neko-client-linux-amd64
```

> `neko-tunnel` does not need to wait for `neko-server`. While disconnected, the panel shows "Disconnected"; the background retries at `poll_interval`, and the panel also has a "Reconnect" action. For multi-host deployment, set `NEKO_API_DOMAIN` to a server address reachable by clients. The server's frps public address can be overridden at startup with `NEKO_FRP_PUBLIC_ADDR`.

### 3. Verify

```bash
curl -x http://127.0.0.1:1080 https://api.ipify.org
curl -x socks5://127.0.0.1:1080 https://api.ipify.org
```

Web panel: `http://127.0.0.1:8081`. For the full deployment sequence, Docker Compose, distributed aggregation, and acceptance checklist, see [Deployment Guide](docs/en/05-deployment.md) and [Distributed Deployment](docs/en/08-distributed-deployment.md).

Build-time configuration is documented in [nekotool.yaml](nekotool.yaml). Docker Compose mounts the host's `/etc/localtime` and `/etc/timezone` read-only.

## Documentation

| Document | Contents |
|---|---|
| [Architecture Design](docs/en/01-architecture.md) | System topology, data flows, component interactions, network and port planning |
| [Component Guide](docs/en/02-components.md) | Responsibilities, source mapping, and key flows of the three services |
| [Protocol Reference](docs/en/03-protocol.md) | Registration protocol, proxy query APIs, SM2 encryption, frp configuration |
| [Configuration Reference](docs/en/04-configuration.md) | Service configuration fields, environment variables, and sample files |
| [Deployment Guide](docs/en/05-deployment.md) | Requirements, deployment order, Docker Compose, acceptance checks |
| [Migration Plan](docs/en/06-migration-plan.md) | P0/P1/P2 task list, milestones, and acceptance criteria |
| [High-performance Design](docs/en/07-performance.md) | Performance goals, bottlenecks, zero-copy/multiplexing/in-memory index decisions |
| [Distributed Deployment](docs/en/08-distributed-deployment.md) | Stateless multi-instance API, nginx aggregation, global port pool, independent frps scaling |
| [API Design](docs/en/09-api-design.md) | v1 resource APIs, unified responses, error codes, auth, incremental changes, legacy-path migration map |
| [Tunnel Go Refactor](docs/en/10-tunnel-go-refactor.md) | Go refactor plan, API + Pub/Sub decisions, capability alignment, configuration migration |
| [Build CLI](docs/en/11-build-cli.md) | nekotool: SM2 key generation, build-time injection, verification |
| [Project Structure](docs/en/12-project-structure.md) | Full directory tree, module responsibilities, build relationships, module boundaries, no-runtime-write principle |
| [API Reference](docs/en/13-api-reference.md) | Implemented endpoints, request/response examples, authentication, and panel APIs |

## Design Principles

1. **References only** — reuse protocol semantics, not reference implementations; redesign all hot paths
2. **Performance first** — zero-copy relay, tunnel reuse, in-memory indexes, timing wheels; see the high-performance design document
3. **Stateless and horizontally scalable** — the API layer holds no authoritative state; Redis is the only source of truth, aggregated by nginx
4. **Build-time configuration injection** — the three services have no runtime config files; complete configuration is fixed by `nekotool` at build time; only `nekotool` itself uses `nekotool.yaml`
5. **Clear protocols** — registration, tunnel, and proxy protocols are independent with explicit boundaries
6. **Failure containment** — heartbeat + TTL + active probing provide three layers of fallback to avoid zombie exits
7. **Clear boundaries** — the server registers only v1 APIs and keeps no legacy compatibility layer; legacy clients must migrate or be translated by nginx

## Credits

This project is developed and maintained by the **CodeBuddy AI Assistant (Tencent Hunyuan Hy)**, including architecture changes, configuration persistence, panel interactions, proxy path fixes, and documentation.

Protocol and business semantics reference the following public projects (without reusing their hot-path code):

- [frp](https://github.com/fatedier/frp) — NAT traversal
- [ProxyCat](https://github.com/honmashironeko/ProxyCat) — tunnel gateway and proxy pool implementation
