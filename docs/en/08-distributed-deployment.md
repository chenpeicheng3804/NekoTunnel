# Distributed Deployment

## 1. Goals

- Scale `neko-server` horizontally with a stateless API tier.
- Aggregate HTTP APIs through nginx Layer-7 routing into a **single entry point**; clients configure only this address.
- Each server runs its own independent frps, registers its connection information in Redis after startup, and renews it periodically.
- At registration, the API selects a target frps instance by load and returns that instance's address/port/token.
- All state is centralized in Redis; any instance can handle any request.
- frps scales with server instances, sharing registration and tunnel pressure.

## 2. Architecture

```mermaid
flowchart TB
    Client[neko-client / neko-tunnel] -->|HTTP API| Nginx

    subgraph LB["Access layer"]
        Nginx[Nginx :80/:443]
    end

    subgraph API["API tier · stateless, horizontally scalable"]
        S1[neko-server-1]
        S2[neko-server-2]
        S3[neko-server-N]
    end

    Nginx --> S1 & S2 & S3

    subgraph State["State layer"]
        Redis[(Redis cluster)]
        FRPSReg[frps node registry]
        PortPool[Port pool isolated per instance]
        PubSub[Pub/Sub invalidation notifications]
    end

    S1 & S2 & S3 --> Redis
    Redis --- FRPSReg
    Redis --- PortPool
    Redis --- PubSub

    subgraph FRP["frps tier · one per server"]
        F1[frps-A:7000]
        F2[frps-B:7000]
        F3[frps-C:7000]
    end

    S1 --- F1
    S2 --- F2
    S3 --- F3
    S1 & S2 & S3 -->|register/renew own info| FRPSReg
    Client -->|direct to selected frps| F1 & F2 & F3
```

## 3. Why frps Is Not Aggregated Through nginx

| Approach | Feasible | Problem |
|---|---|---|
| nginx stream forwarding frps `:7000` | Yes | Forwards only the control connection; frp `remotePort` is a dynamic instance-local port, so nginx cannot know which instance owns it and cannot forward proxy traffic |
| Dynamically configuring nginx upstream per remotePort | Theoretically | Ports change with registrations; requires live config changes and reloads, which is complex and unscalable |
| **Issue the frps instance address at registration; client connects directly** | **Recommended** | Control plane goes through nginx, data plane connects directly; clear responsibilities and independent scaling |

Conclusion: **nginx aggregates only HTTP APIs**. The registration flow returns the frps address and port the client should connect to; the client establishes the tunnel directly with that instance.

## 4. Multi-instance Registration Flow

```mermaid
sequenceDiagram
    participant C as neko-client
    participant N as Nginx
    participant S as any neko-server
    participant R as Redis / port pool
    participant F as assigned frps

    C->>N: POST /api/v1/nodes/register
    N->>S: forward (with real IP)
    S->>R: read online frps list and node counts per instance
    R-->>S: frps list
    S->>S: select least-loaded instance (try next if ports exhausted)
    S->>R: atomically allocate remote_port in that instance's pool
    R-->>S: allocation result
    S-->>N: node_id + selected frps address/port/token
    N-->>C: registration response

    C->>F: direct connection and tunnel setup
    C->>N: POST /api/v1/nodes/{id}/heartbeat
    N->>S: forward (any instance)
    S->>R: renew TTL by node_id
    S->>R: publish change over Pub/Sub
```

Key points:

- The client knows only nginx's unified API address; it does not know the number of backend instances or the target frps.
- Each server writes its frps information to `nekotunnel:frps:node:<instance_id>` at startup (TTL 30s, renewed every 10s); it is removed automatically after the instance goes down.
- Selection uses the smallest current node count per instance; ties are broken by sorting on `instance_id` for predictability.
- Ports are allocated atomically in the selected instance's pool `nekotunnel:portpool:<instance_id>:nodes`; when exhausted, the next candidate is used.
- Registration is idempotent by exit IP (global reverse lookup); repeated registration returns the same node and its owning frps.

## 5. Stateless API Design

| Concern | Design |
|---|---|
| Authoritative state | Redis is the **only source of truth**; instances hold no authoritative data in process |
| In-memory index | Reduced to a local cache with short TTL, invalidated by Redis Pub/Sub |
| Port allocation | Redis Lua scripts allocate/recycle atomically; every 10s a **global** reconciliation scans all instances' port-pool sets and cleans ports for dead nodes, so an offline instance does not leak ports forever; freshly allocated but not-yet-persisted ports are protected by pending markers |
| Heartbeat | Client reports every 20 seconds; any instance can renew by node_id in Redis; no heartbeat for 60 seconds means removal |
| Deregistration | Delete by node_id or exit IP; does not depend on the instance that handled the request |
| Registration idempotency | Exit IP reverse lookup is a global key; repeated registration returns the same node |
| Instance identity | Each server/frps has a unique `NEKO_INSTANCE_ID` for frps registry and port-pool isolation |

> **Relationship to high-performance design**: the "in-memory hot index" in [High-performance Design](07-performance.md) can only be a cache in a multi-instance deployment, never the only state. Cache hit rate and consistency are provided by Pub/Sub + short TTL.

Multi-server / multi-frps deployments must also satisfy:

- Each `neko-server` enables its own embedded frps by default; token, public address, and port may differ per instance.
- All servers share one API entry (nginx Layer-7 aggregation); clients configure only `NEKO_API_DOMAIN` to that entry and do not need to know specific instances.
- Each server writes its frps address, port, token, and port range to `nekotunnel:frps:node:<instance_id>` after startup, renews every 10s (TTL 30s), and actively deletes it on graceful shutdown.
- At registration, the API reads the online frps list, selects the least-loaded instance by mounted-node count, and switches candidates automatically when a port pool is exhausted; the response returns the selected frps address, port, token, and `instance_id`.
- Instance ID prefers explicit `NEKO_INSTANCE_ID`; when empty, a stable `frps-<12hex>` ID is derived from `(frps address, port)`. Port pools are isolated per instance (`nekotunnel:portpool:<instance_id>:nodes`), so different frps instances can reuse the same `remote_port_range`; exit IP reverse lookup is a global key for idempotency.
- All instances connect to the same Redis DB for nodes, frps registry, proxy directory, and change notifications.
- Node lookup by ID/IP, listing, and deregistration by IP all read Redis and do not rely on the local memory of the instance handling the request.
- The port pool is allocated with Redis Lua and reconciled globally on a timer: every online server scans all instances' `nekotunnel:portpool:<instance_id>:nodes` sets and converges them against live nodes, without requiring the owning instance to be online. This prevents stale ports from permanent residue. `pending` markers protect ports allocated but not yet persisted to a node. When a set becomes empty, Lua atomically deletes the `:nodes` key itself, so empty sets from historical instances do not remain in Redis forever (they are recreated on the next allocation).

## 6. nginx Configuration

```nginx
upstream nekotunnel_api {
    least_conn;
    server 192.0.2.11:8080 max_fails=3 fail_timeout=10s;
    server 192.0.2.12:8080 max_fails=3 fail_timeout=10s;
    server 192.0.2.13:8080 max_fails=3 fail_timeout=10s;
    keepalive 64;
}

server {
    listen 80;
    server_name rpa-tools.example.com;

    location ~ ^/(healthz|readyz|metrics)$ {
        proxy_pass http://nekotunnel_api;
        proxy_set_header Host $host;
    }

    location /api/ {
        proxy_pass http://nekotunnel_api;
        proxy_http_version 1.1;
        proxy_set_header Connection "";

        # Real-IP forwarding: server uses c.ClientIP() to identify clients and exit IPs
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;

        proxy_connect_timeout 3s;
        proxy_read_timeout 30s;
    }
}
```

Key constraints:

1. **Forward the real IP** — registration, heartbeat, deregistration, and `myip` all depend on the client IP.
2. **Trust boundary** — nginx must set `X-Real-IP`, overriding client-supplied values; the server trusts proxy headers only from nginx.
3. **No session affinity** — the API is stateless; `ip_hash` is unnecessary. `least_conn` or round-robin is sufficient.
4. **Health checks** — `max_fails` + `fail_timeout`, combined with server `/healthz`.
5. **Connection reuse** — `keepalive` + `proxy_http_version 1.1` reduces connection overhead.

### Special Handling for myip

The reference implementation handled the legacy path `/api/v1/sm2/myip` specially by taking the last address in `X-Forwarded-For`. The current interface is `/api/v1/system/myip`; the server registers only this v1 path. If legacy clients must be supported, perform path translation at nginx rather than registering legacy routes on the server:

```nginx
location ~ ^/(api/v1/sm2/myip|api/v1/system/myip)$ {
    set $last_forwarded $http_x_forwarded_for;
    if ($last_forwarded ~ ",\s*([^,]+)$") {
        set $last_forwarded $1;
    }
    proxy_set_header X-Forwarded-For $last_forwarded;
    proxy_pass http://nekotunnel_api;
}
```

## 7. Failures and Consistency

| Scenario | Handling |
|---|---|
| One API instance down | nginx health check removes it and forwards requests to other instances |
| Instance restart | No local authoritative state; cache is rebuilt from Redis after restart |
| Redis primary failure | Fail over to replica; registrations fail during failover and clients retry with backoff |
| Port allocation conflict | Lua atomic allocation; switch to the next candidate when the target instance's pool is exhausted |
| Heartbeats hitting different instances | State is in Redis; renewal is by node_id and instance-independent |
| Dirty cache reads | Pub/Sub invalidation + short TTL fallback |
| frps instance down | Registry TTL (30s) expires and it is no longer selected; existing tunnels disconnect and exit nodes are removed by the 60-second heartbeat timeout |
| Registry read failure | Fall back to local frps as the only candidate to keep single-node registration available |
| nginx single point of failure | Deploy two nginx instances with VIP / DNS round-robin |

## 8. Scaling Steps

1. Start a new `neko-server` instance with the same Redis and a unique `NEKO_INSTANCE_ID`.
2. Confirm `/healthz` is healthy and `nekotunnel:frps:node:<instance_id>` is written to Redis.
3. Add the instance to the nginx `upstream`.
4. Observe request distribution, error rate, Redis connections, and mounted-node counts per frps.
5. The new instance automatically brings up frps and registers it; subsequent registrations are load-balanced to the new frps without manual port-pool changes.

For scaling down, remove the instance from upstream first, wait for existing heartbeats to migrate, then stop the instance.

## 9. Distributed Acceptance Checklist

| # | Check | Expected |
|---|---|---|
| 1 | All multi-instance APIs accessible | Each instance's `/healthz` returns 200 |
| 2 | nginx aggregation works | Requests to the unified address are distributed to multiple instances |
| 3 | Real IP correct | Server logs show the real client IP, not nginx IP |
| 4 | Registration idempotent | Repeated registration of the same exit does not create duplicate records |
| 5 | Unique ports | Concurrent registrations have no port conflicts |
| 6 | Heartbeats across instances | Heartbeats hitting different instances do not cause false removals |
| 7 | Instance failure transparent | API remains available after stopping one instance |
| 8 | Cache consistency | After registration, other instances can immediately find the exit |
| 9 | frps auto-registration | A new server's frps appears in the registry after startup |
| 10 | frps selected by load | Registrations spread across instances and node counts converge |
| 11 | Port-pool isolation | Different instances can reuse the same remote_port without conflict |
| 12 | frps failure removal | A stopped frps is not selected within 30 seconds |
| 13 | myip correct | Returns the real exit IP, not nginx IP |

## 10. Additional Configuration

| Config item | Environment variable | Description |
|---|---|---|
| Instance ID | `NEKO_INSTANCE_ID` | Unique identity; derived automatically from the frps endpoint when empty |
| Trusted proxy CIDR | `NEKO_TRUSTED_PROXIES` | Trust real-IP headers only from nginx sources |
| Redis logical DB | `NEKO_REDIS_DB` | Redis DB number, default `0`; server and tunnel must match |
| Redis Pub/Sub channel | `NEKO_PUBSUB_CHANNEL` | Cache-invalidation notification channel |
| Cache TTL | `NEKO_CACHE_TTL` | Local cache lifetime, default `5s` |
| Port-pool key | `NEKO_PORT_POOL_KEY` | Redis key name for the global port pool |
| Health-check path | `NEKO_HEALTH_PATH` | Default `/healthz` |
