# Configuration Reference

## 1. Configuration Injection

Business configuration is injected into the binaries at build time; runtime services do not read configuration files.

| Component | Config source | Runtime overrides |
|---|---|---|
| neko-client | `nekotool` build-time injection | None |
| neko-server | `nekotool` build-time injection | `NEKO_FRP_TOKEN`, `NEKO_FRP_PUBLIC_ADDR`, `NEKO_FRP_BIND_PORT`, `NEKO_INSTANCE_ID` |
| neko-tunnel | `nekotool` build-time injection | None |
| nekotool | `nekotool.yaml` | `${VAR}` placeholders from the build environment |

> Runtime proxy configuration and access rules are an exception: Redis is the source of truth. On startup, values are loaded from Redis first; if no valid value exists, the injected value is used as a fallback and written back to Redis. See [Build CLI](11-build-cli.md) and RULES C16/C17.

## 2. Injection Mechanism

Each runtime service declares the following package-level variables in its `main` package:

```go
var (
    BuildConfigJSON = ""
    BuildVersion    = "dev"
    BuildTime       = "unknown"
)
```

`nekotool` serializes the service configuration into compact JSON and injects it via `-ldflags -X`:

```text
-X 'main.BuildConfigJSON={...}'
-X 'main.BuildVersion=v1.0.0'
-X 'main.BuildTime=2026-12-18T09:00:00Z'
```

Constraints:

- `-X` applies only to package-level `string` variables, not `const`.
- Runtime services are in package `main`, so the target must be `main.<Var>`; a full import path is invalid for main packages.
- Keys are injected as PEM/base64 strings inside JSON; no runtime file reads.
- Version and build time are injected together for `/api/v1/system/info` and logs.

## 3. neko-client Injected Fields

| Field | Type | Required | Description |
|---|---|---|---|
| `api_domain` | string | Yes | API domain; must be a valid URL |
| `sm2_public_key` | string | Yes | SM2 public key (PEM base64); clients hold only the public key |
| `proxy_user` | string | No | Gateway proxy auth username; unused by the client's local proxy, retained for legacy config compatibility |
| `proxy_password` | string | No | Same as above; unused by the client's local proxy |
| `local_addr` | string | No | Default `127.0.0.1`; local-only listener |
| `port_range` | string | No | For example `20000-20100`; random port when omitted |
| `heartbeat_interval` | duration | No | Default `20s`; must be below the server's 60-second timeout |
| `register_retries` | int | No | Default `3`; retry with backoff |
| `log_level` | string | No | Default `info` |

## 4. neko-server Injected Fields

| Field | Type | Required | Description |
|---|---|---|---|
| `sm2_private_key` | string | Yes | Decrypt client requests |
| `sm2_public_key` | string | Yes | Encrypt responses; same source as the client public key |
| `frp_bind_addr` | string | No | Default `0.0.0.0` |
| `frp_bind_port` | int | No | Default `7000`; runtime `NEKO_FRP_BIND_PORT` can override (1-65535) |
| `frp_token` | string | No | Priority: runtime `NEKO_FRP_TOKEN` > injected value > random `crypto/rand` value at startup; each frps instance is independent and the client receives it in the registration response (RULES A6) |
| `frp_public_addr` | string | No | Startup priority: runtime `NEKO_FRP_PUBLIC_ADDR` > injected value > first non-loopback IPv4; can be overridden by a public VIP/domain. If it contains a port, only the host is used; the port comes from `NEKO_FRP_BIND_PORT` / `frp_bind_port` (RULES C14) |
| `remote_port_range` | string | No | Default `18000-19000` |
| `redis_addr` | string | Yes | Redis address |
| `redis_password` | string | No | Redis password |
| `redis_db` | int | No | Default `0` |
| `proxy_user` | string | Yes | Must match the client |
| `proxy_password` | string | Yes | Must match the client |
| `heartbeat_timeout` | duration | No | Default `60s`; timeout removes the node |
| `proxy_ttl` | duration | No | Default `60s`, matching the timeout |
| `timestamp_skew` | duration | No | Default `30s`; anti-replay window |
| `admin_token` | string | Yes | Admin API authentication |
| `api_key` | string | Yes | Gateway API key; must match `neko-tunnel.api_key`, otherwise gateway sync returns 401 |
| `max_exits` | int | No | Default `1000` |
| `blacklist` | []string | No | IP blacklist |
| `instance_id` | string | No | frps instance ID for frps registry and port-pool isolation; can be overridden at runtime by `NEKO_INSTANCE_ID`; when empty or the legacy placeholder `server-1`, a stable unique ID is derived from `(frps address, port)` |
| `trusted_proxies` | string | Yes | Trusted reverse-proxy CIDRs/IPs, separated by commas or whitespace. `X-Real-IP` / `X-Forwarded-For` are honored only when the TCP peer matches; otherwise `RemoteAddr` is used |
| `cache_ttl` | duration | No | Default `5s` |
| `pubsub_channel` | string | No | Default `nekotunnel:changes`; can be overridden by `NEKO_PUBSUB_CHANNEL` |
| `health_path` | string | No | Default `/healthz` |

> Instance-related fields such as `trusted_proxies` are fixed at build time. Set the actual nginx CIDR; do not use an overly broad default. `instance_id` can be overridden by `NEKO_INSTANCE_ID` so different frps instances can share a binary.
>
> Exception: `frp_token` / `frp_public_addr` / `frp_bind_port` can be set per server with `NEKO_FRP_TOKEN` / `NEKO_FRP_PUBLIC_ADDR` / `NEKO_FRP_BIND_PORT`. `instance_id` can be overridden by `NEKO_INSTANCE_ID`. Each server has an independent frps, and the API selects one by load at registration and returns its information.
>
> If `instance_id` is empty or the historical placeholder `server-1`, the server derives a stable `frps-<12hex>` ID from `(frps public address, listen port)` with SHA-256 at startup: it remains stable across restarts of the same instance (keeping port-pool and node ownership continuity) and differs naturally across instances (avoiding registry-key and port-pool contention). A random ID per start is not used, because it would orphan old port pools without a reconciliation process and leak them. Set `NEKO_INSTANCE_ID` explicitly when a fixed semantic ID is required.

## 5. neko-tunnel Injected Fields

Service directory: `cmd/neko-tunnel/`; binary name: `neko-tunnel`.

| Field | Type | Required | Description |
|---|---|---|---|
| `listen_addr` | string | No | Default `:1080`, shared by HTTP and SOCKS5 |
| `pool_source` | string | No | `local` / `api` / `pool`, default `api` |
| `api_url` | string | Yes | NekoServer API base URL |
| `api_key` | string | Yes | Gateway authentication credential |
| `proxy_user` | string | Yes | Exit authentication; must match the server |
| `proxy_password` | string | Yes | Must match the server |
| `whitelist` | []string | No | First-stage **credential-bypass** IP/CIDR list: matches skip username/password auth; IPs outside the list may still connect but must authenticate |
| `blacklist_cidr` | []string | No | First-stage admission blacklist IP/CIDR; matches are rejected and take priority over credential bypass |
| `bypass` | []string | No | Destination domains/IPs that bypass the exit and connect directly |
| `panel_addr` | string | No | Default `:8081` |
| `language` | string | No | `zh` / `en` |
| `theme` | string | No | `light` / `dark` / `auto` |
| `poll_interval` | duration | No | Default `5s` |
| `pubsub_enabled` | bool | No | Default `true` |
| `redis_addr` | string | No | Redis address (shared by exit-pool subscription and rule persistence) |
| `redis_db` | int | No | Redis logical database, default `0`; server and tunnel must use the same value |
| `redis_username` | string | No | Read-only account dedicated to exit-pool Pub/Sub, for example `tunnel_sub` |
| `redis_password` | string | No | Password for the read-only subscription account |
| `access_redis_username` | string | No | Writable account dedicated to access-rule persistence; when empty, the default user is used. **Do not** use the read-only `tunnel_sub` |
| `access_redis_password` | string | No | Writable account password; when empty, falls back to `redis_password` (only appropriate for the default user) |
| `pubsub_channel` | string | No | Default `nekotunnel:changes`; can be overridden by `NEKO_PUBSUB_CHANNEL` |

> First-stage admission checks only the blacklist (matches are rejected). The whitelist only decides whether credentials are required in the first stage; IPs outside it may still connect with credentials. Both are evaluated against the client's TCP peer IP. The destination bypass list applies when dialing an exit.

### Runtime Configuration Load Order (Common Development Rule)

Tunnel mutable configuration follows RULES C16/C17:

1. **Redis first**: on startup, read the dedicated key (no TTL). If a record exists, it overrides the `go build` injected initial value.
2. **Injected fallback + write-back**: if the key is missing, unreadable, corrupt JSON, or fails validation, there is no valid config; use the injected initial value and **immediately write it to Redis** to repair the source of truth as a starting point for all instances.
3. **Panel write-back**: panel changes update memory first, then write Redis and publish over Pub/Sub; if persistence fails, roll back memory so the update is not lost on the next reload.
4. **Multi-instance sync**: other instances reload after receiving the broadcast; a 30-second timer reloads as a fallback for lost Pub/Sub messages.
5. **Bootstrap exception**: Redis connection basics such as `redis_addr` / `redis_username` / `redis_password` / `redis_db` remain build-injected under C1-C3 and do not participate in Redis-first loading; otherwise the tunnel cannot connect to Redis in the first place.

Two configuration classes currently follow this pattern:

| Configuration | Redis key | Broadcast channel | Panel provider |
|---|---|---|---|
| Access-control lists | `nekotunnel:tunnel:access:rules` | `nekotunnel:tunnel:access:changes` | `accessProvider` |
| Proxy runtime parameters | `nekotunnel:tunnel:proxy:config` | `nekotunnel:tunnel:proxy:changes` | `proxyConfigProvider` |

Any new panel-adjustable configuration must provide a persistence store (`Load` / `Save` / `Watch`) and a panel provider; memory-only hot updates are forbidden. When Redis is unavailable, the injected initial value is used without persistence, and startup is not blocked. Credentials are stored as real values; the panel only returns masked placeholders.

### Authentication Layers (Two Independent Stages)

The system has **two independent** authentication stages with fixed boundaries:

1. **Stage 1: user → neko-tunnel (user-visible)**. Tools such as curl connect to the gateway on `:1081` and are checked against `proxy_user` / `proxy_password` (SOCKS5 username/password subnegotiation or HTTP `Proxy-Authorization: Basic`). **The whitelist affects only this stage**: a source IP in `whitelist` skips credential validation (RULES N15).
2. **Stage 2: neko-tunnel → frp / neko-client (internal)**. The gateway connects to the frps remote port using exit information; the frp tunnel authenticates between frps/frpc with the token issued at registration. The end-side neko-client local proxy binds to `127.0.0.1` and accepts only local connections forwarded by frpc, intentionally without authentication. This stage is handled internally by the services; **users do not configure it and the whitelist has no effect** (RULES N10).

**Whitelisted IPs skip stage-1 authentication**: before SOCKS5 method negotiation and HTTP Basic validation, the gateway checks the client's TCP peer IP against `whitelist`. On a match it allows access directly (SOCKS5 negotiates `NO AUTH`; HTTP does not require `Proxy-Authorization`). IPs outside the list, or an empty list, still require credentials but **are admitted** (not rejected for being outside the list); supplying `--proxy-user` is enough. Trusted internal CIDRs can therefore be added to the whitelist for credential-free access while external clients use credentials. Hot updates take effect immediately (RULES N15).

Reason: `curl --proxy-user` sends credentials only to the gateway it connects to directly; HTTP requests tunneled through SOCKS5 do not carry `Proxy-Authorization`. If the exit local proxy also required Basic authentication, the gateway would pass stage 1 but the exit would return `HTTP/0.0 407 Proxy Authentication Required`, appearing as "the password is correct but the connection fails". For the same reason, the gateway removes inbound `Proxy-Authorization` headers when forwarding ordinary HTTP requests so the tunnel end does not authenticate twice.

### Runtime Logs (`log_dir`)

`log_dir` specifies the runtime log directory (default `logs`; server and tunnel write their own files). Three log classes are written asynchronously in batches without blocking the proxy data plane:

| File | Writer | Example |
|---|---|---|
| `access.log` | neko-tunnel | `2026-12-17 13:57:40 INFO [Success] client 192.0.2.10 upstream http://198.51.100.20:18000 target edge.microsoft.com:443 CONNECT 320ms status 200` |
| `proxy.log` | neko-tunnel | `[Exit selection] client dial edge.microsoft.com:443 selected exit e1(198.51.100.20:18000) health 88`, `[Exit failure] ...` |
| `register.log` | neko-server | `[Success] node nd1 registered exitIP=... frps=frps-xxxx remote=18000`, `[Success] node nd1 deregistered` |

Failed access logs are `WARNING [Failure] ... reason <error>`. Successful heartbeats are not written to `register.log` (every 20s × exit count would create excessive volume); only registration, deregistration, and heartbeat anomalies are recorded. Files rotate automatically above 10 MB, retaining three copies.

The panel's "Runtime Logs" page reads these three log classes through `GET /api/panel/logs`:

| Parameter | Description |
|---|---|
| `category` | `all` / `access` / `proxy` / `register`, default `all` |
| `level` | `IMPORTANT` (non-INFO) / `INFO` / `WARNING` / `ERROR` / `CRITICAL` (currently equivalent to ERROR); empty means all |
| `q` | Case-insensitive substring of the log message |
| `limit` | Maximum number of entries, default 200, maximum 1000 |

The response contains `items`, `total`, and `counts` (entry counts for `access`/`proxy`/`register`, used for panel category badges). Only the tail of each log file is read (at most 512 KB per file) and returned in chronological order. Categories are validated against an allowlist; callers cannot specify file paths or delete logs. The panel offers three views: "Realtime Logs / Access Statistics / Access Record Details", with category/level switching, search, pause auto-refresh, and export of the current result. The latter two are parsed from `access.log`. Realtime logs support copying via the row button, arrow-key selection, Enter or Ctrl+C to copy the selected row, and Esc to cancel; when the user manually selects text, Ctrl+C keeps the browser default behavior. The panel reads files under the current process's `log_dir`; if neko-server and neko-tunnel are deployed on different hosts or use different log directories, `register.log` is not visible in this panel.

### Proxy Runtime Configuration (Panel Hot Update)

The panel "Proxy Configuration" page maps to `GET/POST /api/panel/proxy-config` and has four parameter groups, separate from the build-time read-only `config.Config`:

| Group | Parameters | Effect |
|---|---|---|
| Source settings | `api_url` / `proxy_user` / `proxy_password` | Written to runtime config immediately after save; syncer and proxy authentication rebuild on restart. The password is returned as `******`, and writing that placeholder keeps the original value |
| Exit rotation | `selection_mode` (`cycle` / `loadbalance`), `exit_lifetime`, `exit_request_limit`, `exit_wait_timeout` | Immediate: weighted mode selects by health score; lifetime-expired exits are skipped for the current round and counters reset; when no exit is available, requests queue for the wait duration |
| Availability checks | `check_url` / `check_concurrency` / `check_on_use` | `check_on_use` takes effect immediately (exits with health below 30 are skipped); the first two are reserved for future delivery, while current health judgment uses actual dial success/failure feedback |
| Performance and concurrency | `max_concurrent` / `max_concurrent_per_exit` / `auto_expand` | Immediate: when global concurrency is full, connections wait up to 2 seconds; per-exit limits can be ignored by auto-expansion |

The source of truth is Redis key `nekotunnel:tunnel:proxy:config` (no TTL): the first startup writes injected values; later startups load from Redis and override injected values. Panel writes are broadcast over `nekotunnel:tunnel:proxy:changes`; other instances reload after subscription, with a 30-second timer as a fallback for lost Pub/Sub messages. When Redis is unavailable, the injected value is used without persistence and startup is not blocked. Credentials are stored with real values (the panel returns only `******`); ensure Redis authentication is enabled and access is restricted. Validation failures return 400 and preserve the original value.

### Exit Enable/Disable (Panel)

The panel "Exit List" can enable or disable a single exit through `POST /api/panel/exits/{id}/enabled` with body `{"enabled": true|false}`. Per RULES C16/C17 and N18, the disabled state uses Redis set `nekotunnel:tunnel:exits:disabled` as source of truth, broadcasts over `nekotunnel:tunnel:exits:changes`, and has a 30-second timer fallback. Disabled exits do not enter the ready queue; a new exit whose ID is in the set remains disabled; persistence failure rolls back memory. When Redis is unavailable, enable/disable degrades to memory only and startup is not blocked.

The stat cards on the panel "Overview" and "Exit List" pages follow the same filtering pattern as runtime logs: clicking a card filters details on the current page, the card is highlighted as "filtering", and clicking again or pressing `Esc` clears the filter. Overview can switch between domain traffic heat, total request ranking, success-rate summary, failure logs, and active-exit details. Exit List filters the current table by enabled, disabled, or active connections, and can be combined with the search box.

### Access-list Hot Update

The panel's "Access Control" section on `:8082` can edit whitelist/blacklist/bypass lists online and applies changes immediately without restart, through `GET/POST /api/panel/access`. Validation failures return 400 and preserve the original rules. The blacklist is the highest-priority admission red line; the whitelist is only a credential-bypass list, so matched clients skip username/password authentication, while IPs outside it, or an empty list, are still admitted but must authenticate (RULES N15).

Rules use **Redis as source of truth** and survive restarts (RULES N14):

- Storage key `nekotunnel:tunnel:access:rules` (no TTL), change channel `nekotunnel:tunnel:access:changes`;
- **Account separation**: rule reads/writes use `access_redis_username` / `access_redis_password` (requiring GET/SET/PUBLISH/SUBSCRIBE); the read-only `tunnel_sub` is only for exit-pool Pub/Sub. Mixing them produces "Ping succeeds and reads work, but writes do not", appearing as the key never appearing in Redis;
- Startup load: Redis rules override injected `whitelist`/`blacklist_cidr`/`bypass` initial values; if no rule exists, injected values are written to Redis as the starting point for all instances;
- Hot update: panel writes Redis and broadcasts; all tunnel instances reload in-memory rules after subscription, with a 30-second timer fallback for lost Pub/Sub messages to ensure eventual consistency;
- Degradation: when the Redis address is empty or connection fails, injected values plus in-memory-only hot updates are used without blocking gateway startup (consistent with the exit-sync Redis failure policy).

### Request Shape Through Gateway SOCKS5

A curl request through the gateway's SOCKS5 CONNECT tunnel is pure TCP passthrough: curl treats the proxy as transport only, so it sends an **origin-form** request inside the tunnel (`GET / HTTP/1.1` plus `Host: host`, with Host **not** including the port). The ordinary HTTP branch of the exit local proxy must add the default HTTP port 80 before dialing (RULES N11). Otherwise `net.Dial("tcp", "host")` fails due to the missing port and returns `502 Bad Gateway` (standard `HTTP/1.1` status lines are now written so curl does not parse `HTTP/0.0` as status code 0). When dialing the frps remote port directly, curl uses the client's SOCKS5 branch and the CONNECT target includes the full port, so it is unaffected — this explains "direct port 18000 works, gateway 1081 returns 502". The CONNECT method branch also adds port 443 to portless addresses.

**HTTPS (TLS) case**: gateway SOCKS5 CONNECT and HTTP CONNECT share the same dial path: after obtaining `host:443`, `exitDialer.Dial` connects to the exit Endpoint (frp mapping, ending at the client's credential-free HTTP proxy), **must first send `CONNECT host:443 HTTP/1.1` and read a 2xx response**, then relay the TLS ClientHello over the resulting transparent TCP tunnel. If CONNECT is skipped and raw bytes are forwarded, the exit local proxy parses the TLS binary as an invalid HTTP request and closes the connection, surfacing as `SSL_ERROR_SYSCALL` or `unexpected eof while reading`; ordinary HTTP requests happen to be parseable by that proxy, so only HTTPS fails (RULES N11). The exit ready queue is only a hint for selection; when a token is lost or points to a disabled exit, the gateway rescans all exits before deciding that "no exit is available" (RULES N19).

## 6. nekotool Configuration File

The only configuration file is in the repository root:

```yaml
# nekotool.yaml
version: v1.0.0

keys:
  dir: ./keys
  public_name: sm2_public.pem
  private_name: sm2_private.pem

output_dir: ./bin

services:
  client:
    binary: neko-client
    source: ./cmd/neko-client
    config:
      api_domain: https://rpa-tools.example.com
      proxy_user: ${NEKO_PROXY_USER}
      proxy_password: ${NEKO_PROXY_PASS}
      heartbeat_interval: 20s
      log_level: info

  server:
    binary: neko-server
    source: ./cmd/neko-server
    config:
      # frp_token can be overridden per server at runtime with NEKO_FRP_TOKEN.
      # frp_public_addr is not configured: prefer node-runtime NEKO_FRP_PUBLIC_ADDR, otherwise probe the NIC IP.
      # frp_bind_port defaults to 7000 and can be overridden per node with NEKO_FRP_BIND_PORT.
      # Add frp_token / frp_public_addr / frp_bind_port only when build-time defaults are required.
      redis_addr: ${NEKO_REDIS_ADDR}
      redis_db: ${NEKO_REDIS_DB}
      redis_password: ${NEKO_REDIS_PASSWORD}
      proxy_user: ${NEKO_PROXY_USER}
      proxy_password: ${NEKO_PROXY_PASS}
      admin_token: ${NEKO_ADMIN_TOKEN}
      api_key: ${NEKO_API_KEY}
      instance_id: ${NEKO_INSTANCE_ID}
      trusted_proxies: 10.0.0.0/8

  tunnel:
    binary: neko-tunnel
    source: ./cmd/neko-tunnel
    config:
      api_url: http://neko-server/api/v1
      api_key: ${NEKO_API_KEY}
      proxy_user: ${NEKO_PROXY_USER}
      proxy_password: ${NEKO_PROXY_PASS}
      redis_addr: ${NEKO_REDIS_ADDR}
      redis_db: ${NEKO_REDIS_DB}
      redis_username: tunnel_sub
      redis_password: ${NEKO_PUBSUB_PASSWORD}
      # Writable account dedicated to rule persistence, separate from the read-only subscription account
      access_redis_username: ${NEKO_ACCESS_REDIS_USERNAME}
      access_redis_password: ${NEKO_ACCESS_REDIS_PASSWORD}
```

Field descriptions:

| Field | Description |
|---|---|
| `version` | Injected version; defaults to `git describe` |
| `keys` | Key directory and filenames, shared by `keygen` and `build` |
| `output_dir` | Binary output directory |
| `services.<name>.source` | Go package path used to compose `-ldflags -X` |
| `services.<name>.config` | Complete service configuration, serialized and injected |
| `${VAR}` | Expanded from an environment variable at build time; missing variable fails the build |
| `${VAR:-default}` | Uses `default` when the variable is unset or empty; still overridable by the environment |

SM2 key paths are not written in the configuration: `nekotool` reads them automatically from `keys.dir` and injects as required (client public key, server key pair, no SM2 key in the gateway).

The repository's `nekotool.yaml` contains only `${VAR}` placeholders and may be committed. Local truth can live in `nekotool.local.yaml` (not committed) and be selected with `--config`.

**Automatic template creation**: when `keygen` / `build` / `verify` is run and the `--config` file does not exist, `nekotool` writes a default template with mode `0600` (using `${VAR:-default}` placeholders that load directly), prints one line to stderr, and never overwrites an existing file. The template contains no SM2 keys and uses `CHANGE_ME_*` password placeholders that must be overridden in production. See [Build CLI](11-build-cli.md) section 2.1 (RULES C13).

## 7. nginx Aggregation Configuration (Multi-instance Deployment)

```nginx
upstream nekotunnel_api {
    least_conn;
    server 192.0.2.11:8080 max_fails=3 fail_timeout=10s;
    server 192.0.2.12:8080 max_fails=3 fail_timeout=10s;
    keepalive 64;
}

server {
    listen 80;
    location ~ ^/(healthz|readyz|metrics)$ {
        proxy_pass http://nekotunnel_api;
        proxy_set_header Host $host;
    }
    location /api/ {
        proxy_pass http://nekotunnel_api;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}
```

Key points: the real client IP must be forwarded; server `trusted_proxies` trusts only nginx; APIs are stateless so session affinity is unnecessary. See [Distributed Deployment](08-distributed-deployment.md).

## 8. Sensitive Information Checklist

The following values must never be committed:

- SM2 private key
- frp token
- Proxy authentication username/password
- Redis password
- Admin API token
- Gateway API key
- Production IPs and domains

Sensitive items in `nekotool.yaml` use `${VAR}` placeholders, with real values supplied by build-machine environment variables. `.gitignore` excludes:

```gitignore
.env
keys/
bin/
nekotool.local.yaml
```

## 9. Configuration Migration Map

| Old source | Hardcoded content | New location |
|---|---|---|
| `internal/config.go` | `domain` | `services.client.config.api_domain` |
| `internal/config.go` | `AuthKey` / `AuthPwd` | `services.*.config.proxy_user/password` |
| `internal/config.go` | SM2 byte arrays | Generated in `keys.dir`, injected at build time |
| `internal/config.go` | `RedisAddr` / `RedisPassword` | `services.server.config.redis_*` |
| `internal/config.go` | `blackList` | `services.server.config.blacklist` |
| `internal/frp.go` | `token` / `serverPort` | `services.server.config.frp_*` |
| ProxyCat INI | `[server] listen_port` | `services.tunnel.config.listen_addr` |
| ProxyCat INI | `[proxy] source / api_url` | `services.tunnel.config.pool_source / api_url` |
| ProxyCat INI | `[panel] port / language / theme` | `services.tunnel.config.panel_addr / language / theme` |
