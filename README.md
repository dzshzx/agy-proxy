# agy-proxy

[简体中文](README.zh-CN.md)

`agy-proxy` is a single-binary, zero-dependency local proxy and CLI wrapper for Google Antigravity CLI (`agy` and `agy acp`). It reduces repeated outbound upload traffic by 3.2x to 6x without custom TLS certificates.

## Problems solved

1. **Constant-memory streaming `Content-Encoding: gzip` and HTTP/2 multiplexing** ([antigravity-cli#2172](https://github.com/google-antigravity/antigravity-cli/issues/2172)).
   On `agy <= 1.5.31`, requests send the full conversation history uncompressed on every tool-call turn and strip HTTP/2 ALPN (`http/1.1` only) on `daily-cloudcode-pa.googleapis.com`. Starting with `agy 1.5.32`, the CLI enables outbound `gziphttp` by default (`gzip-request-min-bytes = 1024`) when connecting directly to `*.googleapis.com`. `agy-proxy` (tested through `1.5.32`) remains fully compatible without double compression: it compresses outbound JSON request streams on the fly using a pooled pull reader (`< 9 KiB` heap allocated per request regardless of body size, with no full-body double buffering or size limit), multiplexes concurrent sessions over a shared upstream HTTP/2 connection pool, and provides live traffic accounting.
2. **Certificate-free telemetry blocking for interactive `agy` and `agy acp`** ([antigravity-cli#2476](https://github.com/google-antigravity/antigravity-cli/issues/2476), [#2425](https://github.com/google-antigravity/antigravity-cli/issues/2425)).
   Setting `Enable Telemetry = Off` in `/config` redacts prompt text while still uploading per-step Clearcut events (16 to 18 KiB on a minimal turn, and 50+ MiB over a long session) to `play.googleapis.com/log`. The `--disable-telemetry` flag is still only accepted by `agy acp` (verified through `1.5.32`). `agy-proxy` appends `--disable-telemetry` automatically for `agy acp`, and acts as a process-scoped `HTTPS_PROXY` for interactive `agy` that returns `403 Forbidden` immediately on `CONNECT play.googleapis.com:443`. Clearcut treats `403` as non-retryable and drops the batch, resulting in zero telemetry upload bytes, no custom CA installation, no `/etc/hosts` changes, and no 5-second `FlushAndStop()` exit delay.
3. **Optional historical multimodal `inlineData` offloading** ([antigravity-cli#1298](https://github.com/google-antigravity/antigravity-cli/issues/1298), [#2510](https://github.com/google-antigravity/antigravity-cli/issues/2510)).
   While `agy 1.5.32+` degrades older inline media to text descriptors once a single request exceeds 24 MiB, incompressible video, audio, and image payloads below that cap are still re-uploaded on every stateless tool turn. When `--offload-media` is enabled, `agy-proxy` keeps inline videos, images, and audio intact across every tool step of the active user turn. Once a new user turn starts, it deterministically replaces completed prior turns' large `inlineData` payloads with a short text note instructing the model to call `read_file` again if raw inspection is needed. This works for MP4 video, audio, and images on both Gemini and Claude models while keeping `thoughtSignature` verification intact and re-stabilizing server-side prefix KV cache hits on later turns.

> **Built-in gzip on `agy 1.5.32+` (and `1.5.30–1.5.31` toggle):** `agy 1.5.32+` enables outbound `gziphttp` by default (`gzip-request-min-bytes = 1024`) when talking directly to `*.googleapis.com`. On `1.5.30–1.5.31`, you can activate the same built-in gzip transport manually via:
> ```bash
> export AGY_GZIP_REQUEST_MIN_BYTES=1024
> ```
> If you only need outbound gzip on `1.5.32+`, direct `agy` already handles it. Use `agy-proxy` when you also want interactive telemetry blocking, aggressive per-turn historical media offloading (`--offload-media`), shared HTTP/2 connection pooling, or live bandwidth accounting.

## Benchmarks

Measured on a 4.43 MiB multi-turn source-code JSON payload and a 15.0 MiB mixed JSON and video Base64 payload on Linux `amd64` (Intel i5-13600KF, Go standard library):

| Payload | Mode | Wire size and ratio | Throughput | Heap allocated per request |
| :--- | :--- | :--- | :--- | :--- |
| 4.43 MiB code JSON | Uncompressed `agy` default | 4.43 MiB (100%) | n/a | n/a |
| 4.43 MiB code JSON | Full-buffer double copy, level 6 | 1.12 MiB (25.3%, 3.95x) | 107 MB/s | 18,643 KiB |
| 4.43 MiB code JSON | `agy-proxy` pooled stream, level 6 | 1.12 MiB (25.3%, 3.95x) | 121 MB/s | ~8.4 KiB |
| 4.43 MiB code JSON | `agy-proxy` pooled stream, level 1 | 1.37 MiB (30.9%, 3.23x) | 209 MB/s | ~1.8 KiB |
| 15.0 MiB JSON + video Base64 | Full-buffer double copy, level 6 | 13.3 MiB (92.6%, 1.08x) | 460 MB/s | 56,931 KiB |
| 15.0 MiB JSON + video Base64 | `agy-proxy` stream + `--offload-media` | ~0.25 MiB (< 2%, > 50x) | > 1.5 GB/s | constant pool |

The stripped static binary is ~7.3 MiB (~3.1 MiB `.tar.gz`) with zero external dependencies.

## Installation

### Prebuilt binaries

Download the archive for your OS and architecture (`linux`, `darwin`, or `windows` on `amd64` or `arm64`) from [GitHub Releases](https://github.com/dzshzx/agy-proxy/releases) and place `agy-proxy` in your `PATH`.

### Build with Go (Go 1.27+)

```bash
go install github.com/dzshzx/agy-proxy@latest
```

Or build from source:

```bash
git clone https://github.com/dzshzx/agy-proxy.git
cd agy-proxy
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ~/.local/bin/agy-proxy .
```

## Quick start

### 1. Direct wrapper (no background service required)

Run `agy` through `agy-proxy`. It starts an in-process loopback listener on `127.0.0.1:0` (or reuses `agy-proxy serve` automatically when a compatible daemon is running) and exits with `agy`:

```bash
# Interactive TUI
agy-proxy

# Headless print mode or ACP server
agy-proxy -p "Explain main.go"
agy-proxy acp --process-per-session
```

To route every `agy` command through `agy-proxy` automatically:

```bash
# Option A: shell function for ~/.zshrc or ~/.bashrc
eval "$(agy-proxy env)"

# Option B: PATH shim (also covers IDE and ACP hosts)
agy-proxy wrap
# Place ~/.local/share/shims ahead of ~/.local/bin in PATH
```

Run `agy-proxy unwrap` to remove the shim.

### 2. Persistent daemon (shared HTTP/2 pool and cumulative stats)

Start a background daemon so concurrent terminals and IDE sessions share one warm HTTP/2 connection pool and aggregate traffic counters:

```bash
agy-proxy serve
```

Query live compression and telemetry metrics from another terminal:

```bash
agy-proxy status
agy-proxy status --json
```

## Configuration

Every CLI flag has a matching `AGY_PROXY_*` environment variable:

| Flag | Environment variable | Default | Description |
| :--- | :--- | :--- | :--- |
| `--listen` | `AGY_PROXY_LISTEN` | `127.0.0.1:18320` | Listen address for `serve` and daemon discovery |
| `--upstream` | `AGY_PROXY_UPSTREAM` | `https://daily-cloudcode-pa.googleapis.com` | Upstream Cloud Code base URL |
| `--upstream-proxy` | `AGY_PROXY_UPSTREAM_PROXY` | auto-detect | External `http://`, `https://`, or `socks5://` proxy inherited from `HTTPS_PROXY`, `ALL_PROXY`, or `HTTP_PROXY` |
| `--gzip-level` | `AGY_PROXY_GZIP_LEVEL` | `-1` | Gzip level: `-1` (default level 6), `0` (off), `1` (fastest) to `9` (best) |
| `--gzip-min-bytes` | `AGY_PROXY_GZIP_MIN_BYTES` | `1024` | Minimum request body size in bytes to compress |
| `--block-telemetry` | `AGY_PROXY_BLOCK_TELEMETRY` | `true` | Reject `CONNECT play.googleapis.com:443` with `403` and append `--disable-telemetry` to `agy acp` |
| `--offload-media` | `AGY_PROXY_OFFLOAD_MEDIA` | `false` | Strip historical `inlineData` (video, image, audio) from completed prior user turns |
| `--offload-keep-turns` | `AGY_PROXY_OFFLOAD_KEEP_TURNS` | `1` | Number of active user turns that keep inline media intact |
| `--offload-min-bytes` | `AGY_PROXY_OFFLOAD_MIN_BYTES` | `4096` | Minimum Base64 byte length eligible for historical offloading |
| `--offload-turn-budget` | `AGY_PROXY_OFFLOAD_TURN_BUDGET` | `33554432` | Maximum Base64 media bytes kept within active turns (32 MiB, oldest evicted first) |
| `--log-requests` | `AGY_PROXY_LOG_REQUESTS` | `false` | Log per-request byte counts and latency to stderr without headers, tokens, or payloads |

## How it works without TLS MITM

- **Model and control requests.** `agy` reads `CLOUD_CODE_URL` (and `--cloud_code_endpoint` on `agy acp`). Pointing it to `http://127.0.0.1:<port>` sends plain loopback HTTP to `agy-proxy`, which compresses the request stream and forwards it over pooled HTTPS and HTTP/2 to `https://daily-cloudcode-pa.googleapis.com`.
- **Telemetry and external HTTPS.** When `--block-telemetry` is active, `agy-proxy` sets `HTTPS_PROXY=http://127.0.0.1:<port>` only for the child `agy` process while forwarding allowed connections through your existing proxy (`8080`, `1080`, corporate proxy, or direct). `CONNECT play.googleapis.com:443` receives `403 Forbidden` before TLS starts. All other `CONNECT` hosts (`aicode.googleapis.com`, `oauth2.googleapis.com`, `github.com`, `npmjs.org`) are raw-TCP tunneled with their original server certificates, so `git`, `curl`, and Node MCP servers run without `SSL_CERT_FILE` or `NODE_EXTRA_CA_CERTS`.

## Compliance and privacy notes

- **Lossless default transport.** With default settings (`--offload-media=false`), `agy-proxy` does not modify JSON payloads, headers, or credentials. It applies standard RFC 9110 `Content-Encoding: gzip` transport compression to the official `agy` CLI.
- **Opt-in `--offload-media`.** Historical media offloading rewrites completed turns' JSON payloads before upload. Keep it opt-in for bandwidth-constrained multimodal sessions. When the model needs fine visual details from an earlier turn, it can call `read_file` again.
- **Zero data retention.** `agy-proxy` never logs or stores tokens, headers, prompts, or responses.

## License

[MIT](LICENSE)
