# Architecture Design

## 1. System Topology

```mermaid
flowchart TB
    User[User / business tool] -->|HTTP / SOCKS5| Tunnel

    subgraph Tunnel["Tunnel gateway neko-tunnel (Go)"]
        Listen[Dual-protocol listener :1080]
        Pool[Exit pool / health scoring]
        Panel[Web panel]
        Listen --> Pool
        Panel --> Pool
    end

    subgraph LB["Access layer"]
        Nginx[Nginx :80/:443]
    end

    subgraph Server["Central node neko-server (Go) · stateless multi-instance"]
        API1[API instance 1 :8080]
        APIN[API instance N :8080]
        Redis[(Redis shared state)]
        API1 <--> Redis
        APIN <--> Redis
    end

    subgraph FRP["frps node group · independently scalable"]
        Frps[frps :7000 × M]
    end

    Nginx --> API1
    Nginx --> APIN

    subgraph Client["Exit node neko-client (Go) × N"]
        Proxy[Local proxy random port]
        Frpc[frpc]
        Probe[IP / region probe]
        Proxy --> Probe --> Frpc
    end

    Pool -->|fetch proxy list via nginx| Nginx
    Frpc -->|direct to assigned frps :remote_port| Frps
    Frps -->|forward to local_port| Proxy
```

## 2. Core Data Flows

### 2.1 Exit Node Registration

```mermaid
sequenceDiagram
    participant C as neko-client
    participant N as Nginx
    participant S as any neko-server
    participant R as Redis / port pool
    participant F as assigned frps

    C->>C: start local proxy (random port)
    C->>C: probe exit IP / province-city code
    C->>N: POST /api/v1/nodes/register (SM2 encrypted)
    N->>S: forward (preserve real IP)
    S->>R: atomically allocate (frps_addr, remote_port)
    S-->>C: node_id + frp configuration
    C->>F: frpc direct connection (token + TLS)
    C->>N: POST /api/v1/nodes/{id}/heartbeat
    N->>S: forward
    S->>R: renew TTL by exit IP
```

### 2.2 Proxy Consumption

```mermaid
sequenceDiagram
    participant U as User
    participant T as neko-tunnel
    participant S as neko-server
    participant C as neko-client

    T->>S: GET getproxy/{city}
    S-->>T: proxy address + auth info
    T->>T: validate / add to pool / health score
    U->>T: request (HTTP or SOCKS5)
    T->>C: forward through frp tunnel to exit node
    C-->>T: response (real exit IP)
    T-->>U: response
```

### 2.3 Heartbeat and Deregistration

- **Normal exit**: the client calls `DeleteClient` to deregister, then closes frpc.
- **Abnormal exit**: `defer recover` and signal handlers trigger deregistration.
- **Heartbeat renewal**: the client reports every 20 seconds; the server uses the last heartbeat time as the only liveness signal.
- **Lost-node cleanup**: if no heartbeat arrives for more than 60 seconds, the node is considered lost: the proxy mapping is deleted, the frp port is released, and Pub/Sub notifies gateways to remove the exit.
- **Gateway fallback**: a failed gateway probe temporarily removes the exit without waiting for the server timeout.

## 3. Component Interaction Matrix

| From \ To | neko-client | neko-server | neko-tunnel |
|---|---|---|---|
| neko-client | — | register / heartbeat / deregister (SM2 over HTTPS) | no direct interaction |
| neko-server | sends ServerInfo (including frp token) | — | provides proxy list API |
| neko-tunnel | forwards traffic through frp tunnel | fetches proxy list | — |

> Key design: **clients and the tunnel gateway do not communicate directly**. All control-plane interactions go through the server; the data plane goes through the frp tunnel.

## 4. Port Planning

| Port | Component | Protocol | Description |
|---|---|---|---|
| 80/443 | Nginx | HTTP/HTTPS | Unified API entry point, Layer-7 aggregation to backend instances |
| 8080 | neko-server (HTTP API) | HTTP | Backend instance; exposed only to nginx |
| 7000 | frps node group | TCP | frp server listener; independently scalable |
| 6379 | Redis | TCP | Shared state and global port pool |
| 1080 | neko-tunnel | HTTP / SOCKS5 | Unified proxy entry point (configurable) |
| Random | neko-client local proxy | HTTP | Local listener on the exit node, bound to `127.0.0.1` only |
| Dynamically allocated | neko-server frps | TCP | One remote port per exit node |

## 5. State and Data Model

Redis is the **only source of truth** and is shared by all instances. It maintains four mapping types and one global port pool:

| Key type | Content | Purpose |
|---|---|---|
| `exportIpProxyMap` | exit IP → proxy info | Deduplication and reverse lookup |
| `ipProxyMap` | proxy address → full info | Single proxy details |
| `provinceProxyMap` | province code → proxy list | Province-level routing |
| `cityProxyMap` | city code → proxy list | City-level routing |
| `portPool` | frps instance → available/used ports | Global atomic allocation to avoid cross-instance conflicts |

Each instance may keep only a short-TTL in-process cache (invalidated by Pub/Sub); it must never be treated as authoritative state.

Core proxy entry fields:

```json
{
  "province": 440000,
  "city": 440100,
  "server": "1.2.3.4:18080",
  "proxy_server": "actual exit IP",
  "auth_key": "username",
  "auth_pwd": "password"
}
```

Every record carries a **TTL**, renewed by heartbeat, and expires automatically on timeout.

## 6. Security Boundaries

| Boundary | Protection | Current status |
|---|---|---|
| client ↔ server | SM2 encryption + timestamp | Implemented; embedded keys still need externalization |
| frpc ↔ frps | token authentication + TLS | Implemented; configuration externalization pending |
| Proxy authentication | HTTP Basic / SOCKS5 username and password | Implemented; unification pending |
| Server admin API | Authentication | **Missing; to be added in P0** |
| Blacklist | IP blacklist | Available; configuration pending |

## 7. Fault Tolerance

| Failure scenario | Handling mechanism |
|---|---|
| Exit node down | No heartbeat for 60 seconds → server cleanup → Pub/Sub → gateway removes it within 1 second |
| frp tunnel interruption | For transient jitter, frpc retries the original address with backoff; after consecutive failures reach the threshold, the client re-registers to obtain new frps information and rebuilds the session; gateway probe failures temporarily remove the exit |
| Redis restart | Client heartbeat rebuilds mappings; gateway falls back to local cache |
| Server unavailable | Registration retries with backoff; gateway uses cached proxy list |
| One API instance down | nginx health check removes it and shifts traffic to other instances |
| frps node down | Tunnels on that node disconnect, exit heartbeats stop, and TTL expiry removes the exits |
| Exit quality degradation | Gateway removes it by failure ratio and returns it to the pool after recovery |

## 8. Evolution Path

1. **Compatibility phase** — the three services keep running independently on their current protocols; only configuration is externalized.
2. **Integration phase** — the tunnel gateway consumes the server proxy-list API, closing the control loop.
3. **Distribution phase** — stateless API, nginx Layer-7 aggregation, global port pool, independently scalable frps.
4. **Unification phase** — unified authentication, deployment, and monitoring.
