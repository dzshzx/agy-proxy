# agy-proxy

[简体中文](README.zh-CN.md)

Local streaming gzip proxy, HTTP/2 connection pool, and telemetry blocker for Google Antigravity CLI (`agy` and `agy acp`), without custom TLS certificates.

## Features

- **Streaming gzip + HTTP/2**: Compresses outbound JSON requests in constant memory (`< 9 KiB`/req, 3.2x–4x smaller on code payloads) without double-compressing, and multiplexes sessions over pooled HTTP/2.
- **Certificate-free telemetry blocking**: Automatically passes `--disable-telemetry` to `agy acp` and returns `403 Forbidden` on `CONNECT play.googleapis.com:443` via process-scoped `HTTPS_PROXY`—no custom CA or `/etc/hosts` edits.
- **Historical media offloading (`--offload-media`)**: Replaces completed prior turns' large `inlineData` (video, image, audio) with short `read_file` hints while keeping active turns intact.
- **Single binary, zero retention**: Built solely with the Go standard library; never logs or stores tokens, headers, prompts, or responses.

## Installation

```bash
go install github.com/dzshzx/agy-proxy@latest
```

<details>
<summary>Prebuilt binaries &amp; building from source (Go 1.27+)</summary>

Download `linux`, `darwin`, or `windows` (`amd64`/`arm64`) archives from [GitHub Releases](https://github.com/dzshzx/agy-proxy/releases) and place `agy-proxy` in your `PATH`, or build from source:

```bash
git clone https://github.com/dzshzx/agy-proxy.git
cd agy-proxy
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ~/.local/bin/agy-proxy .
```

</details>

## Quick start

Run `agy` through `agy-proxy` (spawns an ephemeral loopback proxy, or reuses a running `serve` daemon):

```bash
agy-proxy                              # interactive TUI
agy-proxy -p "Explain main.go"         # headless print mode
agy-proxy acp --process-per-session    # ACP server
```

Wrap every `agy` command automatically:

```bash
eval "$(agy-proxy env)"                # shell function (add to ~/.zshrc or ~/.bashrc)
agy-proxy wrap                         # PATH shim (~/.local/share/shims ahead of agy; undo with agy-proxy unwrap)
```

Optional persistent daemon (shared HTTP/2 pool and cumulative stats):

```bash
agy-proxy serve
agy-proxy status                       # live metrics (--json supported)
```

## Configuration

Every flag maps to a matching `AGY_PROXY_*` environment variable:

| Flag | Environment variable | Default | Purpose |
| :--- | :--- | :--- | :--- |
| `--listen` | `AGY_PROXY_LISTEN` | `127.0.0.1:18320` | Listen and daemon discovery address |
| `--gzip-level` | `AGY_PROXY_GZIP_LEVEL` | `-1` | Gzip level (`-1` default L6, `0` off, `1`–`9`) |
| `--block-telemetry` | `AGY_PROXY_BLOCK_TELEMETRY` | `true` | Block `play.googleapis.com` and disable ACP telemetry |
| `--offload-media` | `AGY_PROXY_OFFLOAD_MEDIA` | `false` | Offload completed prior turns' `inlineData` |
| `--upstream-proxy` | `AGY_PROXY_UPSTREAM_PROXY` | auto-detect | External `http`/`https`/`socks5` proxy |

## Documentation

- [Configuration & CLI Reference](docs/configuration.md) — full flag/env table, subcommands, daemon reuse rules, and troubleshooting
- [Architecture & Benchmarks](docs/architecture.md) — TLS-MITM-free design, `agy 1.5.32+` compatibility, media offloading, and benchmarks

## License

[MIT](LICENSE)
