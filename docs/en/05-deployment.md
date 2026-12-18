# Deployment Guide

> This guide covers requirements, build, single-host/distributed deployment order, Docker Compose, and acceptance checks. For full build-flow details, see [Build CLI](11-build-cli.md) section 0.

## 1. Requirements

| Component | Runtime | Dependencies |
|---|---|---|
| neko-server | Linux / 1C2G minimum | Go 1.23+, Redis 7+ |
| neko-client | Linux (exit node) | Go 1.23+, outbound network |
| neko-tunnel | Linux / 1C2G minimum | Go 1.23+, Docker (optional) |
| Network | — | Server needs a public IP; clients need only outbound access |

## 2. Deployment Topology

### 2.1 Minimal Single-host Validation

```text
one host
├── Redis :6379
├── neko-server :8080 (API) + :7000 (frps)
├── neko-client × 1 (local loopback exit)
└── neko-tunnel :1080 (proxy) + :8081 (panel)
```

Suitable for functional validation; all components run on the same host.

### 2.2 Production Distributed Topology

```text
Access layer
└── nginx × 2 (VIP / DNS round-robin) -> Layer-7 aggregation /api/

Central servers × N (API tier, stateless)
├── neko-server instances (:8080 exposed only to nginx)
└── shared Redis (source of truth + global port pool)

frps nodes × M (independently scalable, each with public address :7000)

Exit nodes × N (distributed, outbound only)
└── neko-client -> register via nginx -> direct to assigned frps

Gateway server (may be internal)
└── neko-tunnel -> fetch proxy list via nginx -> expose :1080
```

> frps is not aggregated through nginx: the frp `remotePort` is a dynamic instance-local port, and nginx stream cannot know its target in advance. The registration response returns the frps instance address for direct client connection. See [Distributed Deployment](08-distributed-deployment.md).

## 3. Deployment Order

```mermaid
flowchart LR
    A[0. Build machine generates keys and builds all services] --> B[1. Deploy Redis]
    B --> C[2. Deploy neko-server instances]
    C --> D[3. Deploy frps node group]
    D --> E[4. Deploy nginx and configure upstream]
    E --> F[5. Deploy neko-tunnel]
    F --> G[6. Deploy neko-client exit nodes]
    G --> H[7. Acceptance checks]
```

Key points:

1. Build before deployment: binaries contain keys and full configuration; deployment only distributes binaries.
2. `neko-tunnel` can start before `neko-server`: while disconnected, the panel shows "Disconnected", the background retries at `poll_interval`, and the panel offers a "Reconnect" action. Clients still require the server to be ready before registering.
3. When frps is embedded in `neko-server`, steps 2 and 3 are combined. Separate frps nodes are needed only for independent scaling.

## 4. Build (on the Build Machine)

Business configuration for all three services is injected at build time; runtime services do not read configuration files. The server's frp public address and listen port can be overridden per node at startup with `NEKO_FRP_PUBLIC_ADDR` / `NEKO_FRP_BIND_PORT`. See [Build CLI](11-build-cli.md) section 0 for prerequisites, variable descriptions, and step-by-step commands.

```bash
# 1. Confirm nekotool.yaml (the committed version contains only placeholders); provide secrets via env vars
export NEKO_API_DOMAIN='https://api.example.com'
export NEKO_PROXY_USER='neko'
export NEKO_PROXY_PASS='<password>'
export NEKO_ADMIN_TOKEN='<token>'
# This value is injected into server and tunnel: server validates X-Neko-Key, tunnel sends it
export NEKO_API_KEY='<key>'
export NEKO_REDIS_ADDR='<redis-addr>'
export NEKO_REDIS_PASSWORD='<redis-password>'
export NEKO_REDIS_DB='0'
export NEKO_REDIS_USERNAME='tunnel_sub' # use default for minimal validation without Redis ACLs
export NEKO_TUNNEL_API_URL='http://127.0.0.1:8080/api/v1'
export NEKO_TRUSTED_PROXIES='<nginx-cidr>'

# frp parameters do not require per-node builds: set these on each server node at runtime
# NEKO_INSTANCE_ID / NEKO_FRP_TOKEN / NEKO_FRP_PUBLIC_ADDR / NEKO_FRP_BIND_PORT.

# 2. One-shot build: build nekotool, generate keys if missing, build all services
make

# 3. Verify injected values
make verify
```

Equivalent step-by-step commands: `./bin/nekotool --config ./nekotool.yaml keygen` → `build all` → `verify`.

Artifacts:

```text
bin/
├── nekotool
├── neko-client-<goos>-<goarch>   # generated per platforms; Windows binaries have .exe
├── neko-server
└── neko-tunnel
```

> Instance-related fields such as `trusted_proxies` are fixed into the binary. `instance_id` can be overridden at runtime by `NEKO_INSTANCE_ID`, and port pools are isolated per instance.
>
> Each server enables its own frps by default. `frp_token` / `frp_public_addr` / `frp_bind_port` can be overridden per server. At registration, the single API entry selects an frps instance by load and returns its information.
>
> If `instance_id` is empty, a stable unique ID is derived from `(frps public address, listen port)`, so multiple servers can share a binary; set `NEKO_INSTANCE_ID` explicitly when a fixed semantic ID is required.
>
> For Docker Compose, build-time `NEKO_REDIS_ADDR` must be `redis:6379` and `NEKO_TUNNEL_API_URL` must be `http://neko-server:8080/api/v1`; otherwise containers still access `127.0.0.1`.

## 5. Server Deployment

Distribute `neko-server` to central nodes and start it directly; no configuration file is needed. Embedded frps starts by default, listens on `frp_bind_port`, and allocates `remote_port` values for client registrations.

```bash
./bin/neko-server
```

In multi-server mode, each instance enables its own frps and registers it in Redis; the single API entry selects one by load. `NEKO_INSTANCE_ID` may be set explicitly; when empty, a unique ID is derived from `(frps address, port)`. Clients only need `NEKO_API_DOMAIN` to point to the unified API entry.

Runtime override example:

```bash
NEKO_INSTANCE_ID=frps-a NEKO_FRP_TOKEN=token-a NEKO_FRP_PUBLIC_ADDR=server-a.example.com NEKO_FRP_BIND_PORT=7000 ./bin/neko-server
NEKO_INSTANCE_ID=frps-b NEKO_FRP_TOKEN=token-b NEKO_FRP_PUBLIC_ADDR=server-b.example.com NEKO_FRP_BIND_PORT=7000 ./bin/neko-server
```

Check after startup:

```bash
curl -s -H "Authorization: Bearer <token>" http://127.0.0.1/api/v1/admin/stats/proxy-map
```

## 6. Client Deployment

Distribute `neko-client` to each exit node and choose the artifact for the target platform (Linux amd64 example):

```bash
./bin/neko-client-linux-amd64
```

The client requires only outbound network access. For multi-host deployment, build-time `NEKO_API_DOMAIN` must be an address reachable by the client. Verify:

```bash
curl -x http://127.0.0.1:<local_port> https://api.ipify.org
```

## 7. Gateway Deployment

Distribute `neko-tunnel` to the gateway node; source is in `cmd/neko-tunnel`:

```bash
./bin/neko-tunnel
```

Verify:

```bash
curl -x socks5://127.0.0.1:1080 https://api.ipify.org
```

## 8. Docker Compose Single-host Deployment

The repository provides `deploy/docker-compose.yml` (Redis + neko-server + neko-tunnel). Images contain only binaries already built in `bin/`, so the build in section 4 must be completed first.

```bash
# 1. Set container-network addresses at build time; other variables are the same as section 4
export NEKO_REDIS_ADDR='redis:6379'
export NEKO_TUNNEL_API_URL='http://neko-server:8080/api/v1'
export NEKO_API_DOMAIN='http://<host-ip>:8080'
make
make verify

# 2. Prepare deploy/.env (not committed)
cat > deploy/.env <<'EOF'
NEKO_REDIS_PASSWORD=<redis-password>
NEKO_FRP_PUBLIC_ADDR=<host-or-public-ip>
NEKO_FRP_BIND_PORT=7000
EOF

# 3. Build images and start (timezone uses read-only host /etc/localtime and /etc/timezone mounts)
docker compose --env-file deploy/.env -f deploy/docker-compose.yml up -d --build
```

- The host needs Docker Compose v2, and `NEKO_REDIS_PASSWORD` in `deploy/.env` must match the build-time value.
- `neko-server` exposes `8080` (API) and `7000` (frps); `neko-tunnel` exposes `1080` (proxy) and `8081` (panel).
- `neko-tunnel` inside a container needs access to frps-assigned `remote_port` values (default `18000-19000`). The current Compose file does not publish that port range; add mappings for `neko-server`, or run the gateway as a host binary / use `network_mode: host`.
- Clients are normally deployed on external exit nodes and are not included in the central Compose stack.

## 9. Acceptance Checklist

| # | Check | Expected result |
|---|---|---|
| 1 | Redis connectivity | `PONG` |
| 2 | Server API alive | `/healthz` returns 200 |
| 3 | frps listening | port 7000 reachable |
| 4 | Client registration succeeds | success in logs; node appears in `/api/v1/admin/nodes` |
| 5 | frp tunnel established | remote port reachable |
| 6 | HTTP proxy works | request through 1080 returns the exit IP |
| 7 | SOCKS5 proxy works | request through SOCKS5 returns the exit IP |
| 8 | Region routing | specified city code returns an exit in that region |
| 9 | Heartbeat renewal | heartbeat every 20 seconds; TTL keeps refreshing; exits are not removed incorrectly |
| 10 | Active deregistration | exit disappears from the directory after the client stops |
| 11 | Lost-node removal | server detects and cleans up a killed client within 60 seconds; gateway removes it within 1 second |
| 12 | Panel works | Web panel shows online exits and logs |
| 13 | nginx aggregation works | requests to the unified address are distributed across instances |
| 14 | Real IP correct | server records real client IP, not nginx IP |
| 15 | Instance failure transparent | API remains available after stopping one instance |
| 16 | Globally unique ports | concurrent registrations do not conflict |

## 10. Operational Commands

| Operation | Command |
|---|---|
| List proxies | `curl -H "Authorization: Bearer <token>" http://host/api/v1/admin/proxies` |
| Show proxy map | `curl -H "Authorization: Bearer <token>" http://host/api/v1/admin/stats/proxy-map` |
| Clean unavailable proxies | `curl -X POST -H "Authorization: Bearer <token>" http://host/api/v1/admin/proxies/cleanup` |
| Show online exits | `curl -H "X-Neko-Key: <key>" http://host/api/v1/pool/snapshot` |
| List instances | `curl -H "Authorization: Bearer <token>" http://host/api/v1/admin/instances` |

## 11. Troubleshooting

| Symptom | Possible cause | Direction |
|---|---|---|
| Client registration fails | timestamp skew / key mismatch / blacklist | Check `NEKO_TIMESTAMP_SKEW`, SM2 keys, blacklist |
| frpc cannot connect / `connection refused` | frps node down / token mismatch / port not opened | After consecutive failures the client re-registers for a new frps address; if logs keep showing the same address, check whether that server is alive, port 7000 is reachable, and the issued token matches frps |
| Proxy returns 407 | Authentication mismatch | Check `NEKO_PROXY_USER/PASS` on all three services |
| Exit disappears quickly | heartbeat not actually sent / TTL too short | Check client heartbeat implementation and `NEKO_PROXY_TTL` |
| Gateway has no exits | wrong API address / incompatible fields | Check `api_url` and response structure |
| Region routing inaccurate | missing city-code mapping | Check the `CityTypeToProvince` table |

## 12. Rollback Strategy

- The three services can be rolled back independently: client rollback does not affect server data structures (fields are backward compatible).
- When changing Redis key structures, use a dual-write transition.
- The gateway retains `local` / `pool` sources as a fallback.
