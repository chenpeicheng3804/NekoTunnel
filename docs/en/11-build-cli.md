# Build CLI · nekotool

## 0. Complete Build Flow

This section gives the complete flow from source to deployable artifacts. Command details are in the following sections.

### 0.1 Prerequisites

| Item | Requirement |
|---|---|
| Go | 1.23+ (supports the current `go.mod` version) |
| Make | GNU Make (optional, recommended for one-shot builds) |
| OS | Linux / macOS build machine; cross-compilation always uses `CGO_ENABLED=0`, so no target-platform C toolchain is needed |
| Directory | Run all commands from the repository root |

### 0.2 Prepare Build-time Configuration

Business configuration is fixed into binaries at build time; runtime services do not read configuration files. The committed `nekotool.yaml` contains only placeholders. Real secrets are supplied through environment variables, or you can copy the config to an untracked `nekotool.local.yaml` and use `--config ./nekotool.local.yaml`.

Prepare these environment variables for a minimal build (full field list in [Configuration Reference](04-configuration.md)):

```bash
export NEKO_API_DOMAIN='https://api.example.com'      # client registration API address
export NEKO_PROXY_USER='neko'                         # optional, defaults to neko
export NEKO_PROXY_PASS='<proxy-password>'             # client/server exit proxy auth password
export NEKO_ADMIN_TOKEN='<admin-token>'               # admin API Bearer token
export NEKO_API_KEY='<api-key>'                       # X-Neko-Key shared by server and tunnel
export NEKO_REDIS_ADDR='127.0.0.1:6379'               # actual Redis address
export NEKO_REDIS_PASSWORD='<redis-password>'
export NEKO_REDIS_DB='0'                              # server and tunnel must match
export NEKO_TUNNEL_API_URL='http://127.0.0.1:8080/api/v1'
export NEKO_TRUSTED_PROXIES='<nginx-cidr>'            # actual nginx CIDR in production
```

Notes:

- `NEKO_REDIS_USERNAME` defaults to `tunnel_sub`, the gateway's read-only Pub/Sub account; for minimal single-host validation without Redis ACLs, set it to `default`.
- `NEKO_ACCESS_REDIS_USERNAME` / `NEKO_ACCESS_REDIS_PASSWORD` are a separate writable account for access-control rules; when empty, the Redis default user is used.
- `NEKO_FRP_TOKEN` / `NEKO_FRP_PUBLIC_ADDR` / `NEKO_FRP_BIND_PORT` / `NEKO_INSTANCE_ID` can be overridden per `neko-server` node at startup, without rebuilding each node.
- For Docker Compose, build-time addresses must use container network names, for example `NEKO_REDIS_ADDR=redis:6379` and `NEKO_TUNNEL_API_URL=http://neko-server:8080/api/v1`; see [Deployment Guide](05-deployment.md).

### 0.3 One-shot Build (Recommended)

```bash
make          # equivalent to make all: build nekotool -> generate keys if missing -> build all three services
make verify   # verify injected values in all artifacts
```

The `ensure-keys` target in `make` runs `nekotool --if-missing keygen` when keys are missing and skips otherwise without overwriting; there is no need to run `keygen` manually first.

### 0.4 Step-by-step Build

Without Make, call `nekotool` directly:

```bash
# 1. Build the build tool itself
go build -o ./bin/nekotool ./cmd/nekotool

# 2. Generate SM2 keys (existing files are rejected by default; add --if-missing for idempotent CI)
./bin/nekotool --config ./nekotool.yaml keygen

# 3. Build all three services (or client / server / tunnel)
./bin/nekotool --config ./nekotool.yaml build all

# 4. Verify injected values and version
./bin/nekotool --config ./nekotool.yaml verify
```

### 0.5 Artifacts

```text
bin/
├── nekotool
├── neko-server
├── neko-tunnel
└── neko-client-<goos>-<goarch>   # generated per platforms; Windows binaries have .exe
```

The default client platform list is in `services.client.platforms` in `nekotool.yaml`; override it with `--platform` or `make build-client-one P=linux/arm64`.

### 0.6 After the Build

- Direct deployment: see [Deployment Guide](05-deployment.md) sections 4-7. Artifacts carry configuration and keys; distribute and start the binaries.
- Docker Compose single-host: complete this build first, then prepare `deploy/.env` and run `docker compose up -d --build` as described in [Deployment Guide](05-deployment.md) section 8.
- Never deploy after a failed verification. Run `make verify` first and check injection digests and versions as described in section 7.

## 1. Purpose

`nekotool` is the only build tool for NekoTunnel. It:

1. Generates SM2 key pairs.
2. Builds all three services from `nekotool.yaml`, injecting the complete configuration.

Source: `cmd/nekotool/`.

```text
cmd/nekotool/
├── main.go       # command dispatch and config loading
├── keygen.go     # SM2 key-pair generation
├── build.go      # go build -ldflags wrapper
├── inject.go     # config -> JSON -> -X injection
└── sm2.go        # key read/write and fingerprinting
```

Design principles:

- **Config-file driven** — build parameters are centralized in `nekotool.yaml`; the CLI only selects actions.
- **No secret leakage** — sensitive values in the config use `${VAR}` placeholders and are expanded at build time.
- **No key content on the command line** — only the config path is passed; keys or plaintext are never CLI arguments.
- **Generate once, inject into three services** — client public key and server key pair come from the same source.
- **Build means verify** — injection results are checked automatically after each build.

## 2. Configuration File

`nekotool` requires a config file and defaults to the project root `nekotool.yaml`:

```bash
nekotool --config ./nekotool.yaml <command>
```

Full fields are in [Configuration Reference](04-configuration.md) section 6. Core structure:

```yaml
version: v1.0.0
keys:
  dir: ./keys
  public_name: sm2_public.pem
  private_name: sm2_private.pem
output_dir: ./bin
services:
  client: {...}
  server: {...}
  tunnel: {...}
```

Behavior constraints:

- **Missing config file → auto-generate a default template** (see below); existing files are never overwritten.
- YAML parse failure → immediate exit.
- `services` must contain `client`, `server`, and `tunnel`.
- Unset `${VAR}` → build fails and lists missing variable names; `${VAR:-default}` uses the default when the variable is unset or empty.
- Plaintext private keys in the config are forbidden; detecting PEM private-key content rejects the build.

### 2.1 Automatic Template Creation

Running any command that needs configuration (`keygen` / `build` / `verify`) when the `--config` file does not exist makes `nekotool` create a default template and continue:

```bash
nekotool keygen          # no nekotool.yaml? generate one, then keys
nekotool build client    # no nekotool.yaml? generate one, then build
```

Generation behavior (RULES C13):

- The template is written with mode `0600`, parent directories with `0700`, and prints one line to stderr only.
- The template contains all three services and the client multi-platform list, and can be loaded directly.
- The template contains **no SM2 keys**; keys are still generated by `keygen`. Password fields use placeholder defaults such as `CHANGE_ME_PROXY_PASS`, which must be overridden in production.
- Existing config files are never overwritten; the `version` subcommand and invalid commands do not trigger creation.

The template uses `${VAR:-default}` consistently to balance out-of-the-box usability with environment-variable overrides:

| Syntax | Variable unset | Variable empty | Variable has value |
|---|---|---|---|
| `${VAR}` | Error, recorded as missing | Empty string | Variable value |
| `${VAR:-default}` | `default` | `default` | Variable value |

For example `proxy_password: ${NEKO_PROXY_PASS:-CHANGE_ME_PROXY_PASS}`: if `NEKO_PROXY_PASS` is unset, the placeholder is used; if set, the environment value takes precedence. The committed `nekotool.yaml` still uses plain `${VAR}` (no defaults) to force CI to inject all sensitive variables explicitly.

## 3. Command Overview

```text
nekotool --config <file> keygen            Generate SM2 key pair
nekotool --config <file> --if-missing keygen  Generate keys only when missing (idempotent, for CI/build scripts)
nekotool --config <file> build client      Build neko-client
nekotool --config <file> build server      Build neko-server
nekotool --config <file> build tunnel      Build neko-tunnel (cmd/neko-tunnel)
nekotool --config <file> build all         Build all three services
nekotool --config <file> --platform linux/amd64 build client   Build client for one platform
nekotool --config <file> verify            Verify injected values
nekotool version                           Show tool version
```

Global flags:

| Flag | Description |
|---|---|
| `--config` | Config path, default `./nekotool.yaml` |
| `--force` | Allow overwriting existing key files (`keygen` only) |
| `--if-missing` | Idempotent `keygen`: skip when keys are complete, never overwrite (`keygen` only) |
| `--verbose` | Print detailed build commands |
| `--quiet` | Print errors only |
| `--platform` | Cross-compilation target `GOOS/ARCH`; repeatable or comma-separated; overrides `platforms` in config (`build` / `verify` only) |

## 4. Generate Key Pair

```bash
nekotool --config ./nekotool.yaml keygen
```

Reads `keys.dir` and the configured filenames and writes:

```text
keys/
├── sm2_public.pem      # 0644
└── sm2_private.pem     # 0600
```

Behavior constraints:

- Private-key mode is forced to `0600`; directory mode is recommended to be `0700`.
- Existing files are rejected by default; only `--force` allows overwrite.
- With `--if-missing`, generation is idempotent: if both public and private keys exist, it exits successfully without output or overwrite; if one or both are missing, it generates a matching pair and fills the gap. Suitable for CI and `make all`.
- Output shows only fingerprints (first 8 characters of SHA256), never key content.

Example output:

```text
generated sm2 key pair
  public : ./keys/sm2_public.pem  (fingerprint: 3f9a1c7e)
  private: ./keys/sm2_private.pem (fingerprint: 8b2d4e10, mode 0600)
```

## 5. Build Services

### 5.1 Client

```bash
nekotool --config ./nekotool.yaml build client
```

- Source: `services.client.source` (default `./cmd/neko-client`)
- Injection: complete client config + SM2 public key + version and build time
- Artifact: `output_dir/services.client.binary`

#### 5.1.1 Client Cross-compilation

Exit nodes run on different architectures, so `neko-client` cross-compiles multiple platforms by default according to `services.client.platforms`. If the list is empty, only the host platform is built.

```yaml
services:
  client:
    binary: neko-client
    platforms:
      - linux/amd64
      - linux/arm64
      - linux/arm
      - windows/amd64
      - darwin/amd64
      - darwin/arm64
```

- Platform format is `GOOS/ARCH`, matching Go's supported targets (for example `linux/arm64`, `windows/amd64`).
- Artifacts have platform suffixes: `neko-client-linux-amd64`, `neko-client-windows-amd64.exe`; when only one platform is built and `platforms` is not configured, the original name `neko-client` is kept for backward compatibility.
- Cross-compilation always sets `CGO_ENABLED=0`, so no target-platform C toolchain is needed; dependencies are pure Go.
- Runtime configuration is injected at compile time; the same configuration is written into every platform's binary.

The CLI `--platform` flag temporarily overrides the configured list, which is useful for one or two platforms:

```bash
# Build one platform only (artifact still has a suffix)
nekotool --config ./nekotool.yaml --platform linux/arm64 build client

# Specify multiple platforms at once (repeated flags or comma-separated)
nekotool --config ./nekotool.yaml \
  --platform linux/amd64 --platform linux/arm64 build client
nekotool --config ./nekotool.yaml \
  --platform linux/amd64,linux/arm64 build client
```

**Common commands**:

```bash
make                                                    # default all target: one-shot build of all three services
make all                                                # same, explicit
make build-client-all                                   # build all platforms in the config
make build-client-one P=linux/arm64                     # build only one platform
nekotool --config ./nekotool.yaml \
  --platform linux/amd64,linux/arm64 build client       # specify multiple platforms on CLI
```

All `make build*` targets depend on `ensure-keys`: when keys are missing they automatically call `nekotool --if-missing keygen`, and skip otherwise without overwriting. Therefore `make all` works without a separate manual `make keygen`.

Equivalent Make targets: `make build-client-all` reads `services.client.platforms`; `make build-client-one P=linux/arm64` is equivalent to the single-platform `--platform` command above. Both produce suffixed binaries such as `neko-client-linux-arm64`.

`verify` checks every suffixed artifact for the same platform list:

```bash
nekotool --config ./nekotool.yaml verify                         # verify all configured platforms
nekotool --config ./nekotool.yaml --platform linux/amd64 verify  # verify only the specified platform
```

### 5.2 Server

```bash
nekotool --config ./nekotool.yaml build server
```

- Source: `services.server.source` (default `./cmd/neko-server`)
- Injection: complete server config + SM2 key pair + version and build time
- Artifact: `output_dir/services.server.binary`
- Build is rejected if the private-key mode is not `0600`

### 5.3 Gateway

```bash
nekotool --config ./nekotool.yaml build tunnel
```

- Source: `services.tunnel.source` (`./cmd/neko-tunnel`)
- Injection: complete gateway config + version and build time
- Artifact: `output_dir/services.tunnel.binary` (`neko-tunnel`)
- No SM2 key is injected; the gateway authenticates with an API Key

### 5.4 Build Everything

```bash
nekotool --config ./nekotool.yaml build all
```

Builds in client → server → tunnel order. Output:

```text
bin/
├── neko-client
├── neko-server
└── neko-tunnel
```

## 6. Injection Mechanism

`nekotool` serializes each service's configuration into compact JSON and injects it into `BuildConfigJSON` with `-X`:

```bash
go build -ldflags "\
  -X 'main.BuildConfigJSON={\"api_domain\":\"https://...\",\"sm2_public_key\":\"...\"}' \
  -X 'main.BuildVersion=v1.0.0' \
  -X 'main.BuildTime=2026-12-16T10:30:00Z' \
" -o <output> <source>
```

Key points:

- All three runtime services are package `main`, so `-X` targets are always `main.<Var>`; a full import path is invalid for main packages.
- JSON quotes are escaped by the tool; never build the string manually.
- Key fields are injected as PEM/base64 strings inside JSON; nothing is read from files at runtime.
- Each service parses `BuildConfigJSON` at startup and exits immediately on validation failure.

## 7. Verify Injection Results

```bash
nekotool --config ./nekotool.yaml verify
```

Checks every configured service artifact and prints, for example:

```text
neko-client : config injected (sha256 3f9a1c7e), version v1.0.0
neko-server : config injected (sha256 8b2d4e10), version v1.0.0
neko-tunnel       : config injected (sha256 1c7e3a9f), version v1.0.0
```

Native cross-check:

```bash
go version -m ./bin/neko-client | grep BuildConfigJSON
```

Verification checks:

- `-X` targets must be `main.BuildConfigJSON` / `main.BuildVersion`
- `BuildConfigJSON` is non-empty and parses successfully
- Required fields are present
- SM2 public-key fingerprint matches `keys/`
- Version matches `config.version`

## 8. Security Constraints

| Item | Constraint |
|---|---|
| Config file | Sensitive items use only `${VAR}` placeholders; plaintext keys are forbidden |
| Key passing | Only the config path is passed on the command line |
| Logs | Only fingerprints and config digest hashes are printed, never plaintext |
| Private-key mode | Must be `0600`, otherwise the build is rejected |
| Shell history | Never pass key content directly on the command line |
| CI | Environment variables are injected by a secret-management service |
| Production override | Build-time config cannot be overridden at runtime |
| Build temp files | Cleaned after build; no key copies left on disk |

## 9. CI Integration Example

```yaml
steps:
  - name: Generate keys
    run: nekotool --config nekotool.yaml keygen

  - name: Build all
    run: nekotool --config nekotool.yaml build all
    env:
      NEKO_PROXY_USER: ${{ secrets.PROXY_USER }}
      NEKO_PROXY_PASS: ${{ secrets.PROXY_PASS }}
      # frp token/public address need no injection: generated at server startup, NIC IP probed
      NEKO_REDIS_PASSWORD: ${{ secrets.REDIS_PASSWORD }}
      NEKO_ADMIN_TOKEN: ${{ secrets.ADMIN_TOKEN }}
      NEKO_API_KEY: ${{ secrets.API_KEY }}
      NEKO_PUBSUB_PASSWORD: ${{ secrets.PUBSUB_PASSWORD }}

  - name: Verify
    run: nekotool --config nekotool.yaml verify
```

`nekotool.yaml` may be committed (placeholders only); `nekotool.local.yaml` and `keys/` must not be committed.

## 10. Acceptance

| # | Item | Expected |
|---|---|---|
| 1 | Config file required | Without `--config`, the default path is used; a missing file fails |
| 2 | Variable expansion | All `${VAR}` values resolve; missing variables fail the build |
| 3 | Plaintext detection | PEM private key in config rejects the build |
| 4 | keygen | Private key mode 0600, output contains only fingerprints |
| 5 | Build client | Complete config and public key injected; startup parse succeeds |
| 6 | Build server | Complete config and key pair injected; permission check passes |
| 7 | Build gateway | neko-tunnel artifact generated with correct config injection |
| 8 | Three-service consistency | Client and server public-key fingerprints match |
| 9 | verify | Injection digests and versions readable for all artifacts |
| 10 | Immutable config | Runtime does not read config files; editing files does not affect built binaries |
| 11 | Client multi-platform | Suffixed artifacts generated per `platforms`; `CGO_ENABLED=0` applied |
| 12 | Platform override | `--platform` overrides config and de-duplicates; invalid `GOOS/ARCH` errors |
| 13 | Multi-platform verify | Each suffixed artifact's injected values verified |
