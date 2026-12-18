# Component Guide

> The descriptions of reference implementations in this document are only for aligning protocol and business semantics. The NekoTunnel implementation follows [High-performance Design](07-performance.md) and **does not reuse hot-path code from the references**.

## 1. Client · neko-client

**Reference**: `https://github.com/fatedier/frp`  
**Target path**: `cmd/neko-client/`  
**Language**: Go

### 1.1 Startup Flow

Based on the frp client reference implementation, the current sequence is:

1. `defer recover` — on panic, call `HttpClientDeleteServer()` to deregister server-side data.
2. Register `SIGINT / SIGTERM` handlers — deregister then call `os.Exit(1)`.
3. `geoip.GetProxyGeoIP("", "", "")` — probe the local exit IP and province/city codes, and validate non-empty values.
4. `internal.NewProxyServer()` — start a goproxy HTTP proxy on `127.0.0.1:<random port>` with Basic authentication.
5. `geoip.GetProxyGeoIP("127.0.0.1:"+port, AuthKey, AuthPwd)` — verify that the exit works through the local proxy.
6. `HttpClientRegisterServer(p)` — send an SM2-encrypted request and obtain `ServerInfo` (frps address, token, remote port).
7. `go RunFrpc(localPort, s)` — start frpc in TCP mode with token authentication and TLS.
8. `HttpClientRegisterProxy(p, s)` — register the proxy in the server-side Redis directory.
9. Per-minute ticker — **currently logs only**; no real heartbeat is sent. NekoTunnel changes this to a real request every 20 seconds; nodes with no heartbeat for 60 seconds are removed.

### 1.2 Key Source Mapping

| Feature | Reference function | Reference file |
|---|---|---|
| Local HTTP proxy | `NewProxyServer` / `NewProxyServerNoAuth` | `internal/goproxy.go` |
| Basic authentication | `checkBasicAuth` / `handleHTTPRequest` / `handleHTTPSConnect` | `internal/goproxy.go` |
| frpc startup | `RunFrpc` | `internal/frp.go` |
| Registration server query | `HttpClientRegisterServer` | `internal/httpClient.go` |
| Proxy registration | `HttpClientRegisterProxy` / `HttpClientRegisterProxyNew` | `internal/httpClient.go` |
| Heartbeat / deregistration | `HttpClientHeartbeat` / `HttpClientDeleteServer` | `internal/httpClient.go` |
| SM2 encryption/decryption | `Message.GeneralEncrypt` / `GeneralDecrypt` | `internal/sm2.go` |
| Exit IP / region | `geoip.GetProxyGeoIP` | `utils/geoip` |

### 1.3 Current Constraints

- **HTTP proxy only**: goproxy handles HTTP/CONNECT only; there is no SOCKS5 listener.
- **Heavy hardcoding**: domain, SM2 keys, `AuthKey/AuthPwd`, and authentication logic are all in `internal/config.go`.
- **Coarse error handling**: on failure it sleeps for 5 hours and then panics; there is no backoff retry.
- **No heartbeat**: the ticker only logs, so the server-side TTL cannot be renewed. It must be changed to a real request every 20 seconds; otherwise the node is removed after 60 seconds.

### 1.4 Refactoring Points

1. Inject the API domain and SM2 public key at build time with `-ldflags -X`; validate non-empty values at startup and forbid runtime override in production.
2. Abstract `config.Config` and inject other runtime parameters from environment variables/YAML.
3. Add a SOCKS5 listener to the local proxy (either a second port alongside goproxy or a unified gateway).
4. Change the heartbeat to actually call `HttpClientHeartbeat()` every 20 seconds, with backoff on failure.
5. Route both `defer recover` and signal handling through a common `Shutdown()`: deregister first, close frpc second, exit last.

---

## 2. Server · neko-server

**Reference**: `https://github.com/fatedier/frp`  
**Target path**: `cmd/neko-server/`  
**Language**: Go (gin)

> **Important gap**: the proxy-query reference only provides proxy query APIs. The registration APIs and frps required by the client live in the frp server reference. `neko-server` must merge both, otherwise clients cannot register.

### 2.1 Reference Mapping

| Capability | Actual reference | Needed in neko-server |
|---|---|---|
| Redis initialization `InitRedis` | Shared reference | Yes |
| frps startup `RunFrps` | frp server reference | **Yes, must be merged** |
| GetRegisterServer / RegisterProxy / ClientHeartbeat / DeleteClient | frp server reference | **Yes, must be merged** |
| `getproxy/{city}` query | Proxy query reference | Yes |
| ProxyList / ProxyMap | Proxy query reference | Yes |
| `deleteAll` health check | Proxy query reference | Yes |

### 2.2 Proxy-query Reference Startup Flow

1. `NewServerRedis(addr, localIP, redisAddr)` — set the service address.
2. `InitRedis(...)` — connect to Redis.
3. `gin.Default()` + `NoRoute / NoMethod → Api301`.
4. Register routes (see the table below).
5. `r.Run()`.

### 2.3 Existing Routes in the Proxy-query Reference

| Method | Path | Handler | Description |
|---|---|---|---|
| GET | `/api/v1/getproxy/*city` | `GetCityIp` | Query proxy by city code, falling back to province |
| GET | `/api/admin/v1/ProxyList` | `ProxyListAll` | All proxy entries |
| GET | `/api/admin/v1/deleteAll` | `deleteAll` | Asynchronously clean up unavailable proxies |

### 2.4 Routes to Merge from the frp Server Reference

| Method | Path | Handler | Description |
|---|---|---|---|
| POST | `/api/v1/sm2/GetRegisterServer` | `GetRegisterServer` | Send frps address / token / port |
| POST | `/api/v1/sm2/RegisterProxy` | `RegisterProxy` | Register a proxy |
| POST | `/api/v1/sm2/ClientHeartbeat` | `ClientHeartbeat` | Heartbeat renewal |
| GET/POST | `/api/v1/sm2/myip` | `GetOutIp` | Get exit IP |
| DELETE | `/api/v1/sm2/DeleteClient` | `DeleteClient` | Deregister client |
| GET/POST | `/api/v1/prod/getproxy/*city` | `LocalIpGetProxy` | Local-IP proxy |
| GET | `/api/admin/v1/ProxyMap` | `ProxyMap` | Proxy mapping overview |

### 2.5 Current Constraints

- Hardcoded addresses: sample public address, internal address, `RedisAddr`.
- `ProxyListAll` hardcodes routing by `ClientIP`.
- Admin APIs have no authentication; `deleteAll` can be called by anyone.
- Heartbeats have no TTL semantics; lost nodes cannot be removed automatically.

### 2.6 Refactoring Points

1. Merge frps and registration routes from the frp server reference into a single server process.
2. Externalize configuration: frps port/token, Redis address, service address, allocated port range.
3. Introduce a dynamic port allocator and issue a free `RemotePort` at registration.
4. Add TTL to proxy records, renew it on heartbeat, and delete on timeout.
5. Add authentication to admin APIs (token or SM2 signature).
6. **Make the API stateless**: all state lives in Redis; each process keeps only a short-TTL cache, supporting multiple instances behind nginx.
7. **Global port pool**: atomic allocation with Redis Lua avoids port conflicts when multiple instances register concurrently. See [Distributed Deployment](08-distributed-deployment.md).

---

## 3. Gateway · neko-tunnel

**Reference**: `https://github.com/honmashironeko/ProxyCat`  
**Target path**: `cmd/neko-tunnel/`  
**Binary**: `neko-tunnel`  
**Language**: Go (full refactor; no Python runtime)  
**Configuration**: no runtime config file; injected at build time by `nekotool`

### 3.1 Core Modules

| Module | Responsibility |
|---|---|
| `internal/proxy` | Single-port HTTP/SOCKS5 dual-protocol listener, zero-copy relay |
| `internal/pool` | Exit pool, load distribution, failure attribution, auto-expansion, health scoring |
| `internal/sync` | API incremental fetch + Redis Pub/Sub notification |
| `internal/access` | Exit authentication, IP allow/deny lists, bypass list |
| `internal/stats` | Access records, domain statistics, logs |
| `internal/panel` | Web panel backend, static assets packed with `embed.FS` |
| `cmd/neko-tunnel/web/` | Frontend static assets (adapted from ProxyCat) |

### 3.2 Existing Capabilities

- Accept HTTP and SOCKS5 on the same port
- Three proxy sources: `local` (local list), `api` (remote API), `pool` (built-in pool)
- Concurrent multi-exit usage with load distribution
- Failure-ratio removal and automatic expansion during peaks
- Exit authentication, IP allow/deny lists, bypass list
- Web panel with dark/light themes and Chinese/English UI
- One-command Docker deployment running as a non-root user

### 3.3 Integration with NekoTunnel

After the Go refactor, exit state synchronization uses **API incremental fetch + lightweight Redis Pub/Sub notifications** instead of reading Redis business data directly:

```yaml
sync:
  api_url: http://<neko-server>/api/v1
  api_key: ${NEKO_API_KEY}
  poll_interval: 5s
  pubsub_enabled: true
  redis_addr: ${NEKO_REDIS_ADDR}
  redis_db: ${NEKO_REDIS_DB}
  pubsub_channel: ${NEKO_PUBSUB_CHANNEL:-nekotunnel:changes}
```

Key points:

1. The control plane fetches normalized DTOs from `GET /api/v1/pool/changes?since=`.
2. Redis Pub/Sub carries only a version number; on receipt, the gateway triggers an incremental fetch and does not read business data.
3. Data-plane exit selection is entirely based on the local in-memory pool with no external lookups.
4. The panel adds views for "NekoServer connection status" and "online exit nodes".

See [Tunnel Go Refactor](10-tunnel-go-refactor.md) for the full decisions and implementation.

---

## 4. Responsibility Summary

| Concern | neko-client | neko-server | neko-tunnel |
|---|---|---|---|
| Local proxy listener | ✅ | — | — |
| Exit IP / region probe | ✅ | — | — |
| frp tunnel | frpc side | frps side | — |
| Register / heartbeat / deregister | Initiator | Receiver + storage | — |
| Proxy directory storage | — | ✅ Redis | — |
| Proxy list query | — | ✅ | Consumer |
| Unified proxy entry point | — | — | ✅ |
| Exit pool / health scoring | — | — | ✅ |
| Web panel | — | — | ✅ |
