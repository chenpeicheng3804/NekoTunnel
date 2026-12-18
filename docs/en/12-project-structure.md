# Project Structure

This document describes the complete directory structure, module responsibilities, and current status of NekoTunnel.

**Status markers**: `[existing]` = generated; `[planned]` = not yet coded. All directories and files are currently implemented, so every status is `[existing]`.

## 1. Directory Overview

```text
NekoTunnel/
├── README.md                          [existing] project home and documentation index
├── README.en.md                       [existing] English README
├── RULES.md                           [existing] mandatory implementation rules
├── AGENTS.md                          [existing] coding-assistant guide
├── LICENSE                            [existing] open-source license (MIT)
├── go.mod / go.sum                    [existing] single module (client / server / neko-tunnel / nekotool)
├── Makefile                           [existing] build and test entry points
├── nekotool.yaml                      [existing] build config (only config file, committable, placeholders only)
├── nekotool.local.yaml                [existing] local build config template, not committed
├── .gitignore                         [existing] excludes keys / bin / *.local.yaml / .env
│
├── cmd/                               [existing] four executable entry points (each with main_test.go)
│   ├── neko-client/
│   │   ├── main.go                    exit-node process: local proxy + registration + heartbeat
│   │   └── buildinfo.go               build-time injected variables (BuildConfigJSON / version)
│   ├── neko-server/
│   │   ├── main.go                    central process: assembles store/registry/backend/api
│   │   ├── buildinfo.go               build-time injected variables
│   │   ├── backend.go                 api.Backend composition layer (registry + store + frps selection)
│   │   ├── frpsstore.go               frps node registry (Redis register/renew/list)
│   │   ├── runtime.go                 runtime resolution of frp token/address/port
│   │   └── nodestore.go               registry.Store Redis adapter + Lua port pool
│   ├── neko-tunnel/                   gateway process, binary neko-tunnel
│   │   ├── main.go                    exit pool + syncer + proxy + panel
│   │   ├── buildinfo.go               build-time injected variables
│   │   ├── adapters.go                panel providers and exit dialer adapters
│   │   └── web/
│   │       └── index.html             panel frontend (packed with embed.FS)
│   └── nekotool/
│       ├── main.go                    command dispatch and config loading
│       ├── keygen.go                  SM2 key-pair generation
│       ├── build.go                   go build -ldflags wrapper + verify
│       ├── inject.go                  config serialization and injection
│       └── sm2.go                     PEM encode/decode, permission checks, fingerprints
│
├── internal/                          [existing] shared code for all four programs (with tests)
│   ├── config/                        parse and validate injected BuildConfigJSON
│   ├── crypto/                        SM2 encrypted envelope
│   ├── frp/                           frpc / frps wrappers, port-pool interaction
│   ├── proxy/                         proxy listener and relay: client local HTTP / gateway dual protocol
│   ├── pool/                          exit pool, ready queue, health scoring, auto-expansion
│   ├── sync/                          API incremental fetch + Redis Pub/Sub notifications
│   ├── access/                        authentication, IP allow/deny lists, bypass list
│   ├── stats/                         access records, domain statistics
│   ├── panel/                         panel backend API + embedded static assets
│   ├── registry/                      registration, heartbeat, deregistration, TTL timing wheel
│   ├── store/                         Redis state layer, in-memory cache, Pub/Sub
│   └── api/                           API v1 handlers
│
├── deploy/                            [existing] deployment and operations assets
│   ├── docker-compose.yml             Redis + server + neko-tunnel orchestration
│   ├── Dockerfile.server              neko-server image (packs only prebuilt binary)
│   ├── Dockerfile.tunnel              neko-tunnel image (for orchestration)
│   ├── nginx/
│   │   └── nekotunnel.conf            API Layer-7 aggregation, real-IP forwarding, myip migration
│   └── bench/                         benchmark tools (conn10k / register / heartbeat)
│       ├── main.go                    three benchmark subcommands
│       └── main_test.go               benchmark tool tests
│
├── scripts/                           [existing]
│   └── check-injection.sh             injection check (wrapper around nekotool verify)
│
└── docs/                              [existing] project documentation
    ├── 01-架构设计.md ... 13-API接口清单.md   Chinese documentation
    └── en/                            [existing] English documentation
        ├── 01-architecture.md ... 13-api-reference.md
```

> **There is no `deploy/config/` directory**: runtime services do not read configuration files. Build-time parameters are centralized in the root `nekotool.yaml`.

## 2. Executable Programs

| Program | Entry point | Artifact | Description |
|---|---|---|---|
| neko-client | `cmd/neko-client` | `bin/neko-client` | Deployed on each exit node; starts local proxy + frpc + registration/heartbeat |
| neko-server | `cmd/neko-server` | `bin/neko-server` | Deployed centrally; frps + registry + query API |
| neko-tunnel | `cmd/neko-tunnel` | `bin/neko-tunnel` | Deployed on the gateway; dual-protocol entry + exit pool + panel |
| nekotool | `cmd/nekotool` | `bin/nekotool` | Build-time tool, not deployed to runtime environments |

Build relationships:

```mermaid
flowchart LR
    C[nekotool.yaml] --> N[nekotool]
    K[nekotool keygen] --> Keys[keys/ key pair]
    Keys --> N
    N --> BC[build client]
    N --> BS[build server]
    N --> BT[build tunnel]
    BC --> Client[neko-client]
    BS --> Server[neko-server]
    BT --> Gateway[neko-tunnel]
```

## 3. internal Module Responsibilities

| Directory | Consumers | Responsibility | Related doc |
|---|---|---|---|
| `internal/config` | client / server / tunnel | Parse and validate injected `BuildConfigJSON` | [Configuration Reference](04-configuration.md) |
| `internal/crypto` | client / server / nekotool | SM2 envelope encryption/decryption, timestamp validation, key generation | [Protocol Reference](03-protocol.md) |
| `internal/frp` | client / server | frpc/frps startup, token + TLS, port-pool interaction | [Architecture Design](01-architecture.md) |
| `internal/proxy` | client / tunnel | Proxy listener and relay: client local HTTP, gateway dual-protocol single port; implementation separated by role | [High-performance Design](07-performance.md) · [Tunnel Go Refactor](10-tunnel-go-refactor.md) |
| `internal/pool` | tunnel | Exit pool, ready queue, health scoring, auto-expansion | Same as above |
| `internal/sync` | tunnel | API incremental fetch + Redis Pub/Sub version notifications | Same as above |
| `internal/access` | tunnel | Authentication, IP allow/deny lists, bypass list | Same as above |
| `internal/stats` | tunnel | Access records, domain statistics, async writes | Same as above |
| `internal/panel` | tunnel | Panel backend API, frontend packed with `embed.FS` | Same as above |
| `internal/registry` | server | Register/heartbeat/deregister, 60-second timeout cleanup, timing wheel | [Protocol Reference](03-protocol.md) |
| `internal/store` | server / tunnel | Redis state layer, in-memory cache + Pub/Sub invalidation | [Distributed Deployment](08-distributed-deployment.md) |
| `internal/api` | server | API v1 handlers | [API Design](09-api-design.md) |

`cmd/neko-tunnel/web` contains gateway frontend static assets (reusing ProxyCat), packed into the binary by `main.go` through `embed.FS`.

## 4. Module Boundaries

All four programs belong to one Go module:

- All reusable code is centralized in the root `internal/` directory and imported by the four programs as needed.
- `internal/proxy` serves both client and gateway: the client uses a local HTTP proxy, while the gateway uses an HTTP/SOCKS5 dual-protocol entry point; implementation is separated by role.
- `internal/crypto` is shared by client / server / nekotool, giving a single SM2 implementation.
- `internal/config` provides unified parsing of `BuildConfigJSON`; all three services share a consistent configuration structure.

The original cross-module protocol-synchronization problem has been eliminated.

## 6. Configuration and Key Persistence Principles

| Content | Location | Handling |
|---|---|---|
| `nekotool.yaml` | Project root | Committable, placeholders only |
| `nekotool.local.yaml` | Project root | Local truth, not committed |
| SM2 private key | `keys/sm2_private.pem` | Generated on the build machine, mode 0600, not committed |
| Complete service configuration | `BuildConfigJSON` | Injected by `nekotool build`; not read from files at runtime |
| Runtime config files | Do not exist | Config changes require rebuilding the binary |

## 7. Directory-to-task Mapping

| Directory | Related tasks |
|---|---|
| `cmd/neko-server` / `internal/{api,store,registry,frp}` | P0-1, P0-4, P0-5, P0-8 to P0-11 |
| `cmd/neko-client` / `internal/{proxy,crypto}` | P0-3, P0-7 |
| `cmd/nekotool` / `nekotool.yaml` | P0-13, P0-14 |
| `cmd/neko-tunnel/` | P0-12, P1-12, P1-13 |
| `deploy/nginx` | P1-10 |
| `deploy/bench` | P1-9 |

The full task list is in [Migration Plan](06-migration-plan.md).
