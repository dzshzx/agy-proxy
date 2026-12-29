# agy-proxy

[简体中文](README.zh-CN.md)

Local streaming gzip, HTTP/2 pool, and zero-CA telemetry proxy for `agy` CLI.

## Features

- **Streaming gzip + HTTP/2**: `< 9 KiB`/req gzip (3.2x–4x) over pooled HTTP/2.
- **Zero-CA telemetry**: Disables ACP telemetry; `403` on `play.googleapis.com`.
- **Media offload & dedup**: `--offload-media` swaps prior `inlineData` for `read_file` hints, deduplicates repeated active-turn media, and caps active-turn media bytes (`--offload-turn-budget`).
- **Historical `read_file` dedup**: `--dedup-tools` deterministically supersedes prior-turn `read_file` responses covered by a later read or edit when savings clear prompt-cache breakeven.
- **Video segment trimming**: `--trim-video` uses optional local `ffmpeg` (with an in-memory LRU cache) to trim/resample `video/*` `inlineData` to the exact `videoMetadata` window, FPS, and content layers instead of uploading full raw MP4s.
- **Tier model overrides**: `--tier-pro` / `--tier-flash` / `--tier-flash-lite` prepend catalog model IDs to `tieredModelIds` while keeping cloud fallbacks.
- **Zero retention**: Pure Go stdlib; never logs or stores tokens or payloads (opt-in `--trim-video` writes transient `.mp4` files in `os.TempDir()` for `ffmpeg` and deletes them immediately after transcoding).

## Installation

```bash
go install github.com/dzshzx/agy-proxy@latest
```

- Prebuilt binaries: [GitHub Releases](https://github.com/dzshzx/agy-proxy/releases)
- Source build (Go 1.27+): `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" .`

## Quick start

```bash
agy-proxy               # run agy (reuses running daemon)
agy-proxy acp           # wrap ACP server
eval "$(agy-proxy env)" # shell wrapper (or agy-proxy wrap)
agy-proxy serve         # optional daemon (agy-proxy status for stats)
```

## Configuration

Flags map to `AGY_PROXY_*` env vars ([full reference](docs/configuration.md)):

- `--listen` (`127.0.0.1:18320`): Listen and probe address
- `--gzip-level` (`-1`): Gzip level (`-1` L6, `0` off, `1`–`9`)
- `--block-telemetry` (`true`): Block `play.googleapis.com` & ACP telemetry
- `--offload-media` (`false`): Offload prior turns' `inlineData` & deduplicate active-turn repeats
- `--offload-turn-budget` (`33554432`): Max Base64 media bytes retained within active turns
- `--dedup-tools` (`false`): Supersede historical `read_file` responses replaced by later reads/edits
- `--trim-video` (`false`): Trim/resample `video/*` `inlineData` by `videoMetadata` via local `ffmpeg`
- `--tier-pro` / `--tier-flash` / `--tier-flash-lite` (empty): Prepend model IDs to `tieredModelIds`
- `--response-header-timeout` / `--sse-idle-timeout` (`0`): Per-stream upstream header & SSE idle timeouts (`0` disables)
- `--upstream-proxy` (auto): External `http`/`https`/`socks5` proxy

## Documentation

- [Configuration & CLI](docs/configuration.md) — flags, subcommands, and daemon rules
- [Architecture & Benchmarks](docs/architecture.md) — design, `agy 1.5.32+`, benchmarks
- License: [MIT](LICENSE)
