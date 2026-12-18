# Protocol Reference (Legacy Protocol and Compatibility Layer)

> **See [API Design](09-api-design.md) for the current API specification.** This document records the paths, encryption format, and business semantics of the source system, mainly for compatibility-layer implementation and migration. All new features follow the current API design.

## 1. Protocol Layers

| Layer | Protocol | Participants | Purpose |
|---|---|---|---|
| Control plane | HTTPS + JSON + SM2 | client ↔ nginx ↔ server | registration, heartbeat, deregistration, configuration delivery |
| Data plane | frp TCP (TLS + token) | client ↔ load-selected frps | proxied traffic tunneled directly, bypassing nginx |
| Query plane | HTTP + JSON | tunnel → nginx → server | fetch available proxy list |
| Proxy plane | HTTP CONNECT / SOCKS5 | user → tunnel | business traffic entry point |

> **nginx aggregation constraint**: the control plane and query plane are aggregated through nginx Layer-7 routing into a **single API entry point**; stateless backend instances can handle requests arbitrarily. nginx must preserve `X-Real-IP` / `X-Forwarded-For`, and the server trusts headers only from nginx. The client IP is used for registration idempotency, heartbeat renewal, and `myip`. Each server runs its own frps and registers it in Redis. The registration response returns the load-balanced frps address, port, token, and `instance_id`; the client then connects directly to the data plane. See [Distributed Deployment](08-distributed-deployment.md).

## 2. SM2 Encrypted Envelope

All control-plane APIs use a common envelope:

```json
{
  "Msg": "<SM2 ciphertext>"
}
```

Encryption flow (`Message.GeneralEncrypt`):

```text
business struct → json.Marshal → SM2.Encrypt -> put into Msg field
```

Decryption flow (`Message.GeneralDecrypt`):

```text
take Msg → SM2.Decrypt → json.Unmarshal → business struct
```

> In the current implementation, plaintext `error` / `upperlimit` / `ok` are returned directly as `Msg` without encryption. The new version should standardize on the encrypted envelope while keeping compatibility parsing for old clients.

## 3. Data Structures

### ClientInfo (client → server)

```go
type ClientInfo struct {
    Province  uint16 `json:"province,omitempty"`
    City      uint16 `json:"city,omitempty"`
    Ip        string `json:"ip,omitempty"`
    AuthKey   string `json:"AuthKey,omitempty"`
    AuthPwd   string `json:"AuthPwd,omitempty"`
    Timestamp int64  `json:"Timestamp,omitempty"`
}
```

### ServerInfo (server → client)

```go
type ServerInfo struct {
    ServerAddr  string `json:"serveraddr,omitempty"`  // frps address
    ServerPort  int    `json:"serverport,omitempty"`  // frps port
    Token       string `json:"token,omitempty"`       // frp authentication token
    ClientProxy string `json:"ip,omitempty"`          // client exit IP
    Port        int    `json:"port,omitempty"`        // allocated remote port
}
```

### IpProxyServer (proxy entry)

```go
type IpProxyServer struct {
    Province    uint16 `json:"province,omitempty"`
    City        uint16 `json:"city,omitempty"`
    Server      string `json:"Server,omitempty"`      // frps exposed address
    ProxyServer string `json:"ProxyServer,omitempty"` // real exit IP
    // AuthKey / AuthPwd / Ltime are internal and not serialized
}
```

## 4. Control-plane APIs

### 4.1 Get Registration Server Information

```http
POST /api/v1/sm2/GetRegisterServer
Content-Type: application/json

{"Msg": "<SM2(ClientInfo)>"}
```

Response:

```json
{"Msg": "<SM2(ServerInfo)>"}
```

Server validation:

- `AuthKey` / `AuthPwd` match
- `Timestamp` differs from current time by no more than 30 seconds
- `Province` / `City` are non-zero, `Ip` is non-empty
- Client IP is not blacklisted
- Exit IP is not already registered

Error responses: `{"Msg":"error"}` / HTTP `444`.

### 4.2 Register Proxy

```http
POST /api/v1/sm2/RegisterProxy
Content-Type: application/json

{"Msg": "<SM2(IpProxyServer)>"}
```

Response code semantics:

| Msg | Meaning | Client behavior |
|---|---|---|
| `ok` | Registration succeeded | Continue running |
| `upperlimit` | Capacity full | Retry with backoff |
| `error` | Invalid parameters or exit conflict | Check configuration |

### 4.3 Heartbeat

```http
POST /api/v1/sm2/ClientHeartbeat
```

Request body (after decrypting the SM2 envelope):

```json
{
  "export_ip": "113.xx.xx.xx",
  "timestamp": 1765852860
}
```

Response (plain text): `ok` / `error`.

**Liveness rules (must be changed in NekoTunnel server/client)**:

| Item | Value | Description |
|---|---|---|
| Client heartbeat interval | 20 seconds | Must be below the timeout threshold, leaving three retry windows |
| Server timeout threshold | 60 seconds | No heartbeat for one minute means lost |
| Redis record TTL | 60 seconds | Renewed on every heartbeat, matching the timeout threshold |
| Liveness basis | Last heartbeat time | Does not depend on port probing; heartbeat is the only liveness signal |

Timeout cleanup actions:

1. Delete the exit's records from `exportIpProxyMap` / `ipProxyMap` / `cityProxyMap` / `provinceProxyMap`.
2. Release the assigned frp remote port back to the global port pool.
3. Publish a change over Pub/Sub so gateways incrementally remove the exit.
4. Record lost-node logs and metrics.

> **The client must change**: the reference ticker only logs and never calls this API. If that behavior is retained, the node is removed 60 seconds after registration. The heartbeat must actually issue a request, retry with backoff on failure, and never stop sending after a single failure.

> **Automatic reconnection**: after a heartbeat failure (connection refused, timeout, or 404 because the node has been cleaned up), the client re-probes the exit IP and re-registers. On success, it continues heartbeats with the new `node_id` and frpc configuration; until then it retries with backoff. In addition, **when the frpc session fails consecutively up to the threshold (default 3)**, re-registration is triggered as well. A typical case is that the registered frps node has gone offline (`connection refused`); the client must not keep using the old address, but must re-register so the server load-balances to new frps information and rebuilds the session (RULES H9). Transient jitter resets the failure counter as long as the session was ever established.

> **Compatibility note**: legacy clients send a heartbeat every minute, exactly equal to the timeout threshold, risking false removal. During the compatibility window, either raise the legacy client frequency or relax the server threshold by client version; the primary rule remains 60 seconds.

### 4.4 Deregistration

```http
DELETE /api/v1/sm2/DeleteClient
```

The server looks up the exit IP by `ClientIP`, deletes the corresponding proxy record, releases the port, and publishes a change event. Deregistration and timeout cleanup share the same logic.

### 4.5 Get Exit IP

```http
GET|POST /api/v1/sm2/myip
```

Response: plain-text IP. Depends on nginx normalizing `X-Forwarded-For` to the last address.

## 5. Query-plane APIs

### 5.1 Query Proxy by City

```http
GET /api/v1/getproxy/{city}
```

`city` is a uint16 city code such as `4401`. Lookup order:

1. `cityProxyMap[city]`
2. `provinceProxyMap[CityTypeToProvince[city]]`
3. empty object `{}`

Example response:

```json
{
  "province": 440000,
  "city": 440100,
  "Server": "1.2.3.4:18080",
  "ProxyServer": "113.xx.xx.xx"
}
```

### 5.2 Proxy List

```http
GET /api/admin/v1/ProxyList
```

> Current state: hardcoded routing by `ClientIP`. NekoTunnel must authenticate and then return a unified list.

### 5.3 Proxy Map

```http
GET /api/admin/v1/ProxyMap
```

The response contains four mappings: `exportIpProxyMap`, `ipProxyMap`, `provinceProxyMap`, and `cityProxyMap`.

### 5.4 Clean Up Unavailable Proxies

```http
GET /api/admin/v1/deleteAll
```

Asynchronously probes ports and deletes unavailable proxies, with concurrency control (only one task at a time).

## 6. frp Tunnel Protocol

Client frpc configuration (from `RunFrpc`):

```yaml
serverAddr: <ServerInfo.ServerAddr>
serverPort: <ServerInfo.ServerPort>
auth:
  method: token
  token: <ServerInfo.Token>
transport:
  protocol: tcp
  tls: true
proxies:
  - name: <ServerInfo.Port>
    type: tcp
    localIP: 127.0.0.1
    localPort: <local proxy port>
    remotePort: <ServerInfo.Port>
```

Key points:

- One exit node corresponds to one TCP tunnel / one remote port.
- The tunnel name is the remote port for easier operations.
- Token authentication + TLS encryption prevent man-in-the-middle attacks.

## 7. Compatibility Strategy

| Scenario | Handling |
|---|---|
| Legacy client plaintext response | New server accepts both plaintext and encrypted envelopes |
| Legacy client without heartbeat | Keep port-probe-based `deleteAll` as a fallback |
| Legacy server without TTL | Client heartbeat can degrade to logging only, without affecting registration |
| City code compatibility | Keep `uint16` codes and province fallback logic |

## 8. Security Improvements

| Item | Current state | Target |
|---|---|---|
| SM2 keys | Hardcoded in source | Injected at build time by `nekotool` |
| Timestamp window | 30 seconds | Keep and make configurable |
| Admin API | No authentication | Add token or signature validation |
| Plaintext error responses | Present | Standardize on encrypted envelopes with a compatibility switch |
