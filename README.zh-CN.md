# agy-proxy

[English](README.md)

面向 Google Antigravity CLI（`agy` 与 `agy acp`）的本地流式 gzip 压缩、HTTP/2 连接池与零证书遥测阻断代理。

## 核心能力

- **流式 gzip + HTTP/2**：常数内存（`< 9 KiB`/请求）流式压缩上行 JSON（代码载荷压缩 3.2x–4x），不二次压缩，多会话复用 HTTP/2 连接池。
- **零证书遥测阻断**：为 `agy acp` 自动追加 `--disable-telemetry`，对交互式 `agy` 在进程级 `HTTPS_PROXY` 拦截 `CONNECT play.googleapis.com:443` 秒回 `403`，无需自签 CA 或修改 `/etc/hosts`。
- **历史多模态卸载（`--offload-media`）**：保留当前活跃回合媒体，将已完成旧回合的大体积 `inlineData`（视频/图片/音频）替换为简短 `read_file` 提示。
- **单文件、零留存**：仅依赖 Go 标准库，不记录、不落盘任何令牌、请求头、提示词或响应。

## 安装

```bash
go install github.com/dzshzx/agy-proxy@latest
```

<details>
<summary>预编译包与源码编译（Go 1.27+）</summary>

从 [GitHub Releases](https://github.com/dzshzx/agy-proxy/releases) 下载 `linux`/`darwin`/`windows`（`amd64`/`arm64`）压缩包放入 `PATH`，或源码静态编译：

```bash
git clone https://github.com/dzshzx/agy-proxy.git
cd agy-proxy
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ~/.local/bin/agy-proxy .
```

</details>

## 快速上手

直接通过 `agy-proxy` 启动 `agy`（自动拉起临时回环代理，若本地已有 `serve` 常驻则自动复用）：

```bash
agy-proxy                              # 交互式 TUI
agy-proxy -p "解释 main.go"             # 无头打印模式
agy-proxy acp --process-per-session    # ACP 服务模式
```

全局透明接管 `agy` 命令：

```bash
eval "$(agy-proxy env)"                # Shell 函数（加入 ~/.zshrc 或 ~/.bashrc）
agy-proxy wrap                         # PATH 包装脚本（~/.local/share/shims 置于 agy 之前；agy-proxy unwrap 撤销）
```

可选常驻模式（多会话共享连接池与累计统计）：

```bash
agy-proxy serve
agy-proxy status                       # 实时统计（支持 --json）
```

## 常用配置

所有参数均支持同名 `AGY_PROXY_*` 环境变量：

| 参数 | 环境变量 | 默认值 | 用途 |
| :--- | :--- | :--- | :--- |
| `--listen` | `AGY_PROXY_LISTEN` | `127.0.0.1:18320` | 监听与常驻探测地址 |
| `--gzip-level` | `AGY_PROXY_GZIP_LEVEL` | `-1` | 压缩级别（`-1` 默认 L6、`0` 关闭、`1`–`9`） |
| `--block-telemetry` | `AGY_PROXY_BLOCK_TELEMETRY` | `true` | 拦截 `play.googleapis.com` 并禁用 ACP 遥测 |
| `--offload-media` | `AGY_PROXY_OFFLOAD_MEDIA` | `false` | 卸载已完成旧回合的大体积 `inlineData` |
| `--upstream-proxy` | `AGY_PROXY_UPSTREAM_PROXY` | 自动继承 | 上游 `http`/`https`/`socks5` 代理 |

## 文档

- [配置与 CLI 参考](docs/configuration.md) — 完整参数/环境变量表、子命令、常驻复用规则与排障
- [架构与基准测试](docs/architecture.md) — 无 TLS MITM 架构、`agy 1.5.32+` 兼容说明、媒体卸载机理与实测数据

## 许可证

[MIT](LICENSE)
