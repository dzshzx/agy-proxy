# Configuration & CLI Reference

Back to [README](../README.md) · See also [Architecture & Benchmarks](architecture.md)

## Subcommands

| Command | Purpose |
| :--- | :--- |
| `agy-proxy [--] [agy args...]` | Default wrapper mode (`exec`): forwards arguments to the real `agy` through a local proxy or compatible daemon |
| `agy-proxy exec [flags] -- [args...]` | Explicit wrapper mode (`run` alias also supported) with leading proxy flags |
| `agy-proxy serve [flags]` | Start a persistent local proxy daemon |
| `agy-proxy status [--addr ADDR] [--json]` | Query live compression, offload, tier override, and telemetry metrics from a running daemon |
| `agy-proxy wrap [--shim-dir DIR] [--proxy-bin BIN]` | Install a transparent `agy` shim script (`agy.cmd` on Windows) |
| `agy-proxy unwrap [--shim-dir DIR]` | Remove the managed `agy` shim script |
| `agy-proxy env [--shell auto\|sh\|bash\|zsh\|fish\|pwsh]` | Print a shell wrapper function for `agy` |
| `agy-proxy version` | Print `agy-proxy` version (`-v`, `--version` also supported) |

In wrapper mode, `agy-proxy` parses known leading proxy flags from left to right and stops at `--` or the first non-proxy argument, passing remaining arguments (including downstream `--` separators) unchanged to `agy`. When invoked via a generated shim or a symlink/hardlink named `agy`, all arguments are forwarded directly.

## Proxy flags and environment variables

All proxy flags accept a matching `AGY_PROXY_*` environment variable (CLI flags take precedence):

| Flag | Environment variable | Default | Description |
| :--- | :--- | :--- | :--- |
| `--listen` | `AGY_PROXY_LISTEN` | `127.0.0.1:18320` | Listen address for `serve`, and daemon probe address for `exec`/`status` |
| `--upstream` | `AGY_PROXY_UPSTREAM` | `https://daily-cloudcode-pa.googleapis.com` | Upstream Cloud Code base URL |
| `--upstream-proxy` | `AGY_PROXY_UPSTREAM_PROXY` | auto-detect | External `http://`, `https://`, `socks5://`, or `socks5h://` proxy inherited from `HTTPS_PROXY`, `ALL_PROXY`, or `HTTP_PROXY` |
| `--gzip-level` | `AGY_PROXY_GZIP_LEVEL` | `-1` | Gzip level: `-1` (default level 6), `0` (off), `1` (fastest) to `9` (best) |
| `--gzip-min-bytes` | `AGY_PROXY_GZIP_MIN_BYTES` | `1024` | Minimum request body size in bytes to compress |
| `--block-telemetry` | `AGY_PROXY_BLOCK_TELEMETRY` | `true` | Reject `CONNECT play.googleapis.com:443` with `403` and append `--disable-telemetry` to `agy acp` |
| `--offload-media` | `AGY_PROXY_OFFLOAD_MEDIA` | `false` | Strip historical `inlineData` (video, image, audio) from completed prior user turns and deduplicate identical active-turn inline media |
| `--offload-keep-turns` | `AGY_PROXY_OFFLOAD_KEEP_TURNS` | `1` | Number of recent active user turns that keep inline media intact |
| `--offload-min-bytes` | `AGY_PROXY_OFFLOAD_MIN_BYTES` | `4096` | Minimum Base64 byte length eligible for historical offloading |
| `--offload-turn-budget` | `AGY_PROXY_OFFLOAD_TURN_BUDGET` | `33554432` | Maximum Base64 media bytes kept within active turns (32 MiB; oldest evicted first, `0` disables eviction) |
| `--dedup-tools` | `AGY_PROXY_DEDUP_TOOLS` | `false` | Deterministically supersede completed prior-turn `read_file` text responses (>= 4 KiB) covered by a non-error `read_file` or allowlisted write tool in a strictly later turn when the earliest profitable suffix clears prompt-cache breakeven (`>= 8192` bytes saved and `savedBytes*24 > (tailBytes-savedBytes)*23`) |
| `--trim-video` | `AGY_PROXY_TRIM_VIDEO` | `false` | Trim/resample `video/*` `inlineData` to its `videoMetadata` window, `fps`, and `contentLayers` using local `ffmpeg` with an in-memory LRU cache (falls back gracefully when `ffmpeg` is absent) |
| `--trim-video-min-bytes` | `AGY_PROXY_TRIM_VIDEO_MIN_BYTES` | `262144` | Minimum raw video byte size eligible for `--trim-video` (256 KiB) |
| `--ffmpeg` | `AGY_PROXY_FFMPEG` | `ffmpeg` | Path or binary name for `ffmpeg` used by `--trim-video` |
| `--tier-pro` | `AGY_PROXY_TIER_PRO` | empty | Comma-separated model IDs prepended to `tieredModelIds.pro` in `:fetchAvailableModels` responses (cloud fallbacks preserved) |
| `--tier-flash` | `AGY_PROXY_TIER_FLASH` | empty | Comma-separated model IDs prepended to `tieredModelIds.flash` in `:fetchAvailableModels` responses (cloud fallbacks preserved) |
| `--tier-flash-lite` | `AGY_PROXY_TIER_FLASH_LITE` | empty | Comma-separated model IDs prepended to `tieredModelIds.flashLite` in `:fetchAvailableModels` responses (cloud fallbacks preserved) |
| `--response-header-timeout` | `AGY_PROXY_RESPONSE_HEADER_TIMEOUT` | `0` | Maximum wait for upstream response headers as a Go duration (e.g. `90s`; `0` disables) |
| `--sse-idle-timeout` | `AGY_PROXY_SSE_IDLE_TIMEOUT` | `0` | Maximum idle gap between SSE response chunks as a Go duration (e.g. `120s`; `0` disables) |
| `--log-requests` | `AGY_PROXY_LOG_REQUESTS` | `false` | Log per-request method, path, status, byte counts, gzip flag, and duration to `stderr` without headers, tokens, or payloads |

Wrapper-only options (applicable to `exec` / default mode):

| Flag | Environment variable | Default | Description |
| :--- | :--- | :--- | :--- |
| `--agy` | `AGY_PROXY_AGY_BIN` | auto-discover | Explicit path to the real `agy` binary |
| `--standalone` | `AGY_PROXY_STANDALONE` | `false` | Always spawn an in-process ephemeral proxy (`127.0.0.1:0`) instead of reusing a running daemon |

## Daemon discovery and reuse

When running in wrapper mode without `--standalone`, `agy-proxy` probes `/_agy_proxy/status` at `--listen` (80 ms timeout):

- If no behavior-changing CLI flags are passed (`--agy`, `--standalone`, and `--listen` do not block reuse) and any explicitly set compatibility-checked `AGY_PROXY_*` variables (`AGY_PROXY_UPSTREAM`, `AGY_PROXY_UPSTREAM_PROXY`, `AGY_PROXY_GZIP_LEVEL`, `AGY_PROXY_GZIP_MIN_BYTES`, `AGY_PROXY_BLOCK_TELEMETRY`, `AGY_PROXY_OFFLOAD_MEDIA`, `AGY_PROXY_OFFLOAD_KEEP_TURNS`, `AGY_PROXY_OFFLOAD_TURN_BUDGET`, `AGY_PROXY_DEDUP_TOOLS`, `AGY_PROXY_TRIM_VIDEO`, `AGY_PROXY_TIER_PRO`, `AGY_PROXY_TIER_FLASH`, `AGY_PROXY_TIER_FLASH_LITE`, `AGY_PROXY_RESPONSE_HEADER_TIMEOUT`, `AGY_PROXY_SSE_IDLE_TIMEOUT`) match the daemon's active configuration, the wrapper reuses the running daemon and inherits its settings.
- If behavior-changing CLI flags are passed, or any of those compatibility-checked variables differs from the daemon (or `AGY_PROXY_STANDALONE=true`), `agy-proxy` spawns an in-process proxy on `127.0.0.1:0` instead. Note that `AGY_PROXY_OFFLOAD_MIN_BYTES`, `AGY_PROXY_TRIM_VIDEO_MIN_BYTES`, `AGY_PROXY_FFMPEG`, and `AGY_PROXY_LOG_REQUESTS` are not checked during daemon reuse; pass the corresponding CLI flag or `--standalone` to override a running daemon.
- Wildcard daemon addresses (`:18320`, `0.0.0.0:18320`, `[::]:18320`) are normalized to loopback (`127.0.0.1` / `::1`) when injecting `CLOUD_CODE_URL` and `HTTPS_PROXY` into child processes.

## Shim management and proxy inheritance

- **Default shim directory**: `~/.local/share/shims` (override with `--shim-dir`). Ensure this directory precedes the real `agy` binary in `PATH` so interactive shells, IDEs, and ACP hosts pick up the shim.
- **Safety guards**: `wrap` and `unwrap` inspect target files and refuse to overwrite or delete symlinks or files without the `Managed by agy-proxy` marker (`# Managed by agy-proxy` on Unix, `REM Managed by agy-proxy` in Windows `agy.cmd`).
- **Real binary resolution**: Searches `PATH` while skipping `agy-proxy` itself and managed shims. Use `--agy` or `AGY_PROXY_AGY_BIN` if `agy` lives outside `PATH`.
- **Nested proxy preservation**: Before setting process-scoped `HTTPS_PROXY` for the child `agy`, `agy-proxy` records any ambient external proxy into `AGY_PROXY_SAVED_UPSTREAM` so nested invocations continue chaining through your corporate/local proxy instead of looping.
- **`NO_PROXY` merging**: Combines existing `NO_PROXY` and `no_proxy` entries and appends `127.0.0.1`, `localhost`, `::1`, and the proxy host so loopback traffic bypasses external proxies.
- **Self-loop protection**: Setting `--upstream-proxy` to the same loopback endpoint as `--listen` is automatically ignored, and self-referential `CONNECT` tunnels return `508 Loop Detected`.
