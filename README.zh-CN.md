# agy-proxy

[English](README.md)

面向 Google Antigravity CLI 的本地流式 gzip、HTTP/2 连接池与零证书遥测代理。

## 核心能力

- **流式 gzip + HTTP/2**：`< 9 KiB`/请求压缩（3.2x–4x），多会话复用 HTTP/2。
- **零证书遥测阻断**：禁用 ACP 遥测，`HTTPS_PROXY` 对 `play.googleapis.com` 回 `403`。
- **历史媒体卸载与去重**：`--offload-media` 将旧回合 `inlineData` 换为 `read_file` 提示，并对当前回合重复媒体去重及按 `--offload-turn-budget` 控上限。
- **历史 `read_file` 去重**：`--dedup-tools` 在满足 prompt-cache 盈亏平衡时，将已被后续读取或编辑覆盖的历史 `read_file` 输出替换为确定性单行占位符。
- **视频切片裁切**：`--trim-video` 调用本机可选 `ffmpeg`（带内存 LRU 缓存），按 `videoMetadata` 的时间窗、帧率与图层裁切重编码 `video/*`，避免每次看 1 秒片段反复上传整段原始 MP4。
- **子代理档位覆写**：`--tier-pro` / `--tier-flash` / `--tier-flash-lite` 将已授权模型 ID 置顶到 `tieredModelIds` 并保留云端回退顺位。
- **单文件零留存**：纯 Go 标准库，默认不记录或落盘令牌、请求头、提示词与响应（仅显式开启 `--trim-video` 时会在系统临时目录短暂写入并在转码后立即删除临时 `.mp4`）。

## 安装

```bash
go install github.com/dzshzx/agy-proxy@latest
```

- 预编译包：[GitHub Releases](https://github.com/dzshzx/agy-proxy/releases)
- Go 1.27+ 编译：`CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" .`

## 快速上手

```bash
agy-proxy               # 启动 agy（复用常驻）
agy-proxy acp           # 包装 ACP 服务
eval "$(agy-proxy env)" # Shell 接管（或 agy-proxy wrap）
agy-proxy serve         # 常驻模式（agy-proxy status 查统计）
```

## 常用配置

参数映射同名 `AGY_PROXY_*`（详见 [配置参考](docs/configuration.md)）：

- `--listen`（`127.0.0.1:18320`）：监听与探测地址
- `--gzip-level`（`-1`）：压缩级别（`-1` L6、`0` 关、`1`–`9`）
- `--block-telemetry`（`true`）：拦截 `play.googleapis.com` 与 ACP 遥测
- `--offload-media`（`false`）：卸载旧回合 `inlineData` 并对活跃回合重复媒体去重
- `--offload-turn-budget`（`33554432`）：活跃回合内最多保留的 Base64 媒体字节数
- `--dedup-tools`（`false`）：将已被后续读取或编辑覆盖的历史 `read_file` 输出替换为占位符
- `--trim-video`（`false`）：调用本机 `ffmpeg` 按 `videoMetadata` 裁切/降帧 `video/*` 内联数据
- `--tier-pro` / `--tier-flash` / `--tier-flash-lite`（空）：将模型 ID 置顶到对应 `tieredModelIds` 顺位
- `--response-header-timeout` / `--sse-idle-timeout`（`0`）：单流响应头等待与 SSE 空闲超时（`0` 禁用）
- `--upstream-proxy`（自动）：外部 `http`/`https`/`socks5` 代理

## 文档

- [配置与 CLI](docs/configuration.md) — 完整参数、子命令与常驻规则
- [架构与基准](docs/architecture.md) — 无 MITM 原理、`agy 1.5.32+` 与实测
- 许可证：[MIT](LICENSE)
