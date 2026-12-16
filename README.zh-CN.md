# agy-proxy

[English](README.md)

专为 **Google Antigravity CLI（`agy` / `agy acp`）** 设计的单文件、零外部依赖本地加速与流量瘦身代理。无需安装任何自签 TLS CA 证书，即可将每轮无状态重传产生的 $O(N^2)$ 上行流量压缩 **3.5x–6x**。

## 解决的三个核心问题

1. **常数内存流式 `Content-Encoding: gzip` 压缩 + HTTP/2 多路复用**（[#2172](https://github.com/google-antigravity/antigravity-cli/issues/2172)）
   - 在 `agy <= 1.5.31` 上，每次工具调用都会无压缩重传完整对话历史 JSON，且内部主动剥离了 HTTP/2 ALPN（对 `daily-cloudcode-pa.googleapis.com` 强制走 HTTP/1.1）。从 `agy 1.5.32` 起，CLI 直连 `*.googleapis.com` 时已默认开启内置 `gziphttp`（`gzip-request-min-bytes = 1024`）。
   - `agy-proxy`（实测至 `1.5.32`）完全兼容且不会二次压缩：采用池化拉取式流式压缩，单次请求堆内存占用恒定 `< 9 KiB`（不把大包整块缓冲进内存，无 64/128 MiB 体积上限），并通过上游 **HTTP/2** 连接池复用多终端与多子代理（`/swarm`）并发请求，提供实时流量统计。
2. **交互式 `agy` 与 `agy acp` 零证书遥测阻断**（[#2476](https://github.com/google-antigravity/antigravity-cli/issues/2476)、[#2425](https://github.com/google-antigravity/antigravity-cli/issues/2425)）
   - `/config` 中的 `Enable Telemetry = Off` 仅剔除正文，仍会按每一步向 `play.googleapis.com/log` 上传轨迹元数据（短命令单次 ~16–18 KiB，长会话累计 50+ MiB），而 `--disable-telemetry` 截至 `1.5.32` 仍仅 `agy acp` 支持。
   - `agy-proxy` 对 `agy acp` 自动补齐 `--disable-telemetry`，对交互式 `agy` 则作为进程级 `HTTPS_PROXY` 在 `CONNECT play.googleapis.com:443` 阶段直接秒回 `403 Forbidden`：0 字节遥测上传、无需安装 CA 证书、不改系统 `/etc/hosts` 误伤其他应用，且不会触发退出时 5 秒 `FlushAndStop()` 卡顿。
3. **可选的历史多模态 `inlineData`（视频/图片/音频）跨回合卸载**（[#1298](https://github.com/google-antigravity/antigravity-cli/issues/1298)、[#2510](https://github.com/google-antigravity/antigravity-cli/issues/2510)）
   - 虽然 `agy 1.5.32+` 已在单次请求超过 24 MiB 时将旧媒体降级为文本描述符，但 24 MiB 以内的不可压缩视频/图片/音频仍会在每一步无状态请求中被反复重传。
   - 开启 `--offload-media` 后，当前正在进行的用户多步工具回合内的所有图片/视频完整保留；一旦进入下一轮新提问，自动将已完成旧回合的大体积 `inlineData` 确定性地替换为轻量文本说明（提示模型若需重看像素细节可再次调用 `read_file`）。通吃 MP4 视频、音频与图片，实测兼容 Gemini 与 Claude 模型族（不破坏 `thoughtSignature`，且后续轮次重新稳定命中服务端前缀缓存）。

> **提示 — `agy 1.5.32+` 已默认开启内置 Gzip（`1.5.30–1.5.31` 可手动开启）**：`agy 1.5.32+` 直连 `*.googleapis.com` 时已默认启用 `gziphttp`（`gzip-request-min-bytes = 1024`）；若仍在使用 `1.5.30–1.5.31` 且只需要请求体 Gzip 压缩，可导出环境变量：
> ```bash
> export AGY_GZIP_REQUEST_MIN_BYTES=1024
> ```
> 在 `1.5.32+` 上，如果你只需要请求体压缩，直接运行 `agy` 即可；需要交互式 CLI 遥测阻断、按回合卸载历史多模态载荷（`--offload-media`）、多会话共享 HTTP/2 连接池或实时流量统计时使用 `agy-proxy`。

## 快速上手

### 编译或安装

```bash
go install github.com/dzshzx/agy-proxy@latest
# 或源码静态编译（单文件约 7.3 MiB，零外部依赖）：
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ~/.local/bin/agy-proxy .
```

### 方式 1：免常驻直接包装运行（最简）

无需配置后台服务，`agy-proxy` 会在进程内自动监听回环端口（若本地已有 `agy-proxy serve` 常驻则自动复用）并随 `agy` 一同退出：

```bash
agy-proxy
agy-proxy -p "解释 main.go"
agy-proxy acp --process-per-session
```

如需让终端与 IDE 全局无感接管 `agy`：

```bash
# 方案 A：写入 ~/.zshrc 或 ~/.bashrc
eval "$(agy-proxy env)"

# 方案 B：创建 PATH 包装脚本（对非交互 IDE / ACP 宿主同样生效）
agy-proxy wrap
# 确保 ~/.local/share/shims 在 PATH 中排在 ~/.local/bin 之前
```

随时可执行 `agy-proxy unwrap` 移除包装。

### 方式 2：常驻守护模式（多会话共享连接池与累计统计）

```bash
agy-proxy serve
```

在任意终端查看实时压缩率与已拦截遥测统计：

```bash
agy-proxy status
agy-proxy status --json
```

## 参数与环境变量

所有命令行标志均支持同名 `AGY_PROXY_*` 环境变量配置：

| 参数 | 环境变量 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--listen` | `AGY_PROXY_LISTEN` | `127.0.0.1:18320` | `serve` 监听地址及常驻探测地址 |
| `--upstream` | `AGY_PROXY_UPSTREAM` | `https://daily-cloudcode-pa.googleapis.com` | Cloud Code 上游地址 |
| `--upstream-proxy` | `AGY_PROXY_UPSTREAM_PROXY` | 自动继承当前环境 | 外部 `http://`、`https://` 或 `socks5://` 代理地址 |
| `--gzip-level` | `AGY_PROXY_GZIP_LEVEL` | `-1` | Gzip 压缩级别：`-1`（默认 L6）、`0`（关闭）、`1`（最快）.. `9`（最高） |
| `--gzip-min-bytes` | `AGY_PROXY_GZIP_MIN_BYTES` | `1024` | 触发 Gzip 压缩的最小请求体字节数 |
| `--block-telemetry` | `AGY_PROXY_BLOCK_TELEMETRY` | `true` | 对 `play.googleapis.com` 秒回 `403` 并为 `agy acp` 自动追加 `--disable-telemetry` |
| `--offload-media` | `AGY_PROXY_OFFLOAD_MEDIA` | `false` | 自动卸载已完成历史回合中的大体积多模态 `inlineData` |
| `--offload-keep-turns` | `AGY_PROXY_OFFLOAD_KEEP_TURNS` | `1` | 保留完整内联媒体的最近活跃用户回合数 |
| `--offload-min-bytes` | `AGY_PROXY_OFFLOAD_MIN_BYTES` | `4096` | 触发历史媒体卸载的最小 Base64 长度 |
| `--offload-turn-budget` | `AGY_PROXY_OFFLOAD_TURN_BUDGET` | `33554432` | 活跃回合内允许保留的媒体上限（默认 32 MiB，超出时优先卸载更早片段） |
| `--log-requests` | `AGY_PROXY_LOG_REQUESTS` | `false` | 输出每笔请求的字节缩减与耗时（不记录任何令牌、请求头或正文） |

## 许可证

[MIT](LICENSE)
