# Architecture & Benchmarks

Back to [README](../README.md) · See also [Configuration & CLI Reference](configuration.md)

## How it works without TLS MITM

- **Model and control requests (`CLOUD_CODE_URL`)**: `agy` reads `CLOUD_CODE_URL`, and `agy acp` accepts `--cloud_code_endpoint`. Pointing it to `http://127.0.0.1:<port>` sends plain loopback HTTP to `agy-proxy`, which optionally offloads media, compresses the request stream, and forwards it over a pooled HTTPS + HTTP/2 transport (`ForceAttemptHTTP2: true`, up to 32 idle connections per host, with HTTP/2 `PING` health checks at `SendPingTimeout: 30s` / `PingTimeout: 15s`) to `https://daily-cloudcode-pa.googleapis.com`.
- **Telemetry and external HTTPS (`HTTPS_PROXY`)**: When `--block-telemetry` is active, `agy-proxy` appends `--disable-telemetry` to `agy acp` and sets a process-scoped `HTTPS_PROXY=http://127.0.0.1:<port>` for the child `agy` process while forwarding allowed destinations through your existing external proxy (`http://`, `https://`, `socks5://`) or directly.
  - `CONNECT play.googleapis.com:443` receives `403 Forbidden` before TLS starts. Clearcut treats `403` as non-retryable and drops the queued batch immediately—yielding zero telemetry upload bytes, no custom CA installation, no `/etc/hosts` changes, and no 5-second `FlushAndStop()` exit delay.
  - All other `CONNECT` hosts (`aicode.googleapis.com`, `oauth2.googleapis.com`, `github.com`, `npmjs.org`, etc.) are raw-TCP tunneled with their original server certificates intact, so `git`, `curl`, and Node MCP servers run without `SSL_CERT_FILE` or `NODE_EXTRA_CA_CERTS`.

## Streaming gzip and `agy` compatibility

`PrepareRequestBody` probes each outbound request using a pooled 32 KiB buffer:

- Empty bodies and bodies below `--gzip-min-bytes` pass through uncompressed with exact `Content-Length`.
- Small payloads fitting within 32 KiB are compressed in-place, falling back to raw passthrough if incompressible (>= 98% of original size).
- Payloads above 32 KiB stream through a pull-based pooled `gzip.Writer` with constant heap allocation (`< 9 KiB` per request, no full-body buffering or size ceiling).
- Requests that already carry a `Content-Encoding` header are never double-compressed, and any upstream path returning `415 Unsupported Media Type` is remembered and exempted from compression.

### `agy` version notes

- **HTTP/2 & compression ([antigravity-cli#2172](https://github.com/google-antigravity/antigravity-cli/issues/2172))**: On `agy <= 1.5.31`, requests send full conversation history uncompressed on every tool-call turn and strip HTTP/2 ALPN (`http/1.1` only) on `daily-cloudcode-pa.googleapis.com`. On `1.5.30–1.5.31`, built-in gzip can be toggled directly via `export AGY_GZIP_REQUEST_MIN_BYTES=1024`. Starting with `agy 1.5.32`, direct connections to `*.googleapis.com` enable outbound `gziphttp` by default (`gzip-request-min-bytes = 1024`).
- **Telemetry ([antigravity-cli#2476](https://github.com/google-antigravity/antigravity-cli/issues/2476), [#2425](https://github.com/google-antigravity/antigravity-cli/issues/2425))**: Setting `Enable Telemetry = Off` in `/config` redacts prompt text while still uploading per-step Clearcut events (16–18 KiB on a minimal turn, 50+ MiB over a long session) to `play.googleapis.com/log`; `--disable-telemetry` is only accepted by `agy acp` (verified through `1.5.32`).
- **When to use `agy-proxy` on `agy 1.5.32+`**: Direct `agy` handles basic outbound gzip on `1.5.32+`. Use `agy-proxy` when you also want interactive Clearcut telemetry blocking, deterministic per-turn historical media offloading (`--offload-media`), shared HTTP/2 connection pooling across concurrent sessions or `/swarm` subagents, or live traffic accounting (`agy-proxy status`).

## Historical multimodal `inlineData` offloading & video trimming

Related upstream issues: [antigravity-cli#1298](https://github.com/google-antigravity/antigravity-cli/issues/1298), [#2510](https://github.com/google-antigravity/antigravity-cli/issues/2510), [#2581](https://github.com/google-antigravity/antigravity-cli/issues/2581).

While `agy 1.5.32+` degrades older inline media to text descriptors once a single request exceeds the encoded media cap (`24 MiB` on `1.5.32–1.6.1`; raised to **`64 MiB` encoded / `48 MiB` raw** for personal Google Accounts in `1.6.2+`), incompressible video, audio, and image payloads below that cap are still re-uploaded on every stateless tool turn. In addition, `read_file` with `VideoOptions` inlines the entire untrimmed `.mp4` on every time-slice read without local trimming or deduplication.

When `--offload-media` and/or `--trim-video` are enabled on `:generateContent` and `:streamGenerateContent` requests (up to 256 MiB), `agy-proxy` runs a single-pass three-phase pipeline:

- Requests without `"inlineData"` / `"inline_data"` skip JSON parsing completely via a fast byte scan.
- **Phase 1 (Prior-turn offload, `--offload-media`)**: Once a new user turn begins, completed prior turns' `inlineData` payloads >= `--offload-min-bytes` (both direct `part.inlineData` and `functionResponse.parts[].inlineData`) are replaced with a short text note before any video transcoding runs.
- **Phase 2 (Video segment trimming, `--trim-video`)**: Surviving `video/*` blobs >= `--trim-video-min-bytes` paired with `videoMetadata` (`startOffset`, `endOffset`, `fps`, or frames-only `contentLayers`; active turns only when `--offload-media` evicts prior turns in Phase 1, or all matching video clips when `--trim-video` runs alone; audio/transcript-only `contentLayers` pass through untouched) are trimmed/resampled via local `ffmpeg` (`-c:v libx264 -preset veryfast -crf 24`, dropping audio when `contentLayers` is frames-only) using transient `.mp4` files in `os.TempDir()` deleted immediately on completion, and cached in a bounded in-memory LRU cache (`64 MiB` / `64` entries). `startOffset`/`endOffset` are stripped from `videoMetadata` once trimmed so the model reads the clip from `0s`. If `ffmpeg` is unavailable, fails, or does not shrink the clip by at least 10% and 16 KiB, original bytes pass through untouched.
- **Phase 3 (Exact-duplicate dedup & active-turn budget, `--offload-media`)**: Within active turns (`--offload-keep-turns`, default `1`), older identical copies (same MIME type, payload hash, and companion metadata) are deduplicated, and remaining active media is bounded by `--offload-turn-budget` using post-trim sizes (oldest evicted first; newest item in the latest message always preserved).
- Untouched JSON subtrees remain verbatim `json.RawMessage` slices so rewritten bytes stay deterministic across subsequent turns, keeping `thoughtSignature` verification intact and re-stabilizing server-side prefix KV cache hits on both Gemini and Claude models.

## Subagent tier model overrides

When any of `--tier-pro`, `--tier-flash`, or `--tier-flash-lite` (or `AGY_PROXY_TIER_*`) is configured, `agy-proxy` inspects non-`HEAD` HTTP `200` responses from `:fetchAvailableModels` (up to 16 MiB):

- Outbound `:fetchAvailableModels` requests normalize `Accept-Encoding` to `gzip` (when the client accepts gzip) or `identity` and strip `If-None-Match` / `If-Modified-Since` so upstream responses are decodable and reflect active overrides.
- Only model IDs already present (and non-null) in the response's `models` catalog are applied; unknown or retired IDs are ignored so subagent tier resolution never breaks.
- Valid configured IDs are prepended to the corresponding `tieredModelIds` array (`pro`, `flash`, `flashLite`) in order, and the server's original entries remain behind them as deduplicated fallbacks.
- When a response is rewritten, `Content-Encoding` and representation validators (`ETag`, `Content-MD5`, `Digest`, `Content-Digest`, `Repr-Digest`) are stripped, returning uncompressed JSON with updated `Content-Length`.
- When no tier flags are configured (the default), `:fetchAvailableModels` requests and responses stream through untouched.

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

## Compliance and privacy

- **Lossless default transport**: With default settings (`--offload-media=false`, `--trim-video=false`, and empty `--tier-*`), `agy-proxy` applies standard RFC 9110 `Content-Encoding: gzip` without modifying JSON payloads, headers, or credentials and writes nothing to disk. When opt-in `--trim-video` is enabled, decoded video clips are written to transient `.mp4` files in `os.TempDir()` for local `ffmpeg` transcoding and removed immediately on exit.
