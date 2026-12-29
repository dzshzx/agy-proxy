package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dzshzx/agy-proxy/internal/proxy"
)

const shimMarker = "Managed by agy-proxy"

var shimMarkerBytes = []byte(shimMarker)

func main() {
	os.Exit(runMain(os.Args, os.Stdout, os.Stderr))
}

func trimExecutableExt(name string) string {
	lower := strings.ToLower(name)
	for _, ext := range []string{".exe", ".cmd", ".bat"} {
		if strings.HasSuffix(lower, ext) {
			return lower[:len(lower)-len(ext)]
		}
	}
	return lower
}

func runMain(argv []string, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		return 1
	}

	// Transparent shim mode when invoked via a symlink, hardlink, or wrapper named "agy".
	if trimExecutableExt(filepath.Base(argv[0])) == "agy" {
		return cmdExec(argv[1:], true, "", stdout, stderr)
	}

	if len(argv) == 1 {
		if realAgy, err := findRealAgy(os.Getenv("AGY_PROXY_AGY_BIN")); err == nil {
			return cmdExec(nil, false, realAgy, stdout, stderr)
		}
		printUsage(stdout)
		return 0
	}

	switch argv[1] {
	case "serve":
		return cmdServe(argv[2:], stdout, stderr)
	case "exec", "run":
		return cmdExec(argv[2:], false, "", stdout, stderr)
	case "status":
		return cmdStatus(argv[2:], stdout, stderr)
	case "wrap":
		return cmdWrap(argv[2:], stdout, stderr)
	case "unwrap":
		return cmdUnwrap(argv[2:], stdout, stderr)
	case "env":
		return cmdEnv(argv[2:], stdout, stderr)
	case "version", "-v", "--version":
		fmt.Fprintf(stdout, "agy-proxy %s\n", proxy.Version)
		return 0
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	default:
		return cmdExec(argv[1:], false, "", stdout, stderr)
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintf(w, `agy-proxy %s - Streaming gzip, HTTP/2 multiplexing, telemetry blocker & media offloader for Antigravity CLI (agy)

Usage:
  agy-proxy [--] [agy args...]          Run agy through an ephemeral (or running daemon) local proxy
  agy-proxy exec [flags] -- [args...]   Run agy with explicit proxy flags
  agy-proxy serve [flags]               Run persistent local proxy daemon (default %s)
  agy-proxy status [flags]              Show live bandwidth savings & telemetry stats from daemon
  agy-proxy wrap [flags]                Create a transparent 'agy' shim in PATH
  agy-proxy unwrap [flags]              Remove the 'agy' shim created by wrap
  agy-proxy env [flags]                 Print shell integration snippet
  agy-proxy version                     Print version

Common Proxy Flags (also configurable via AGY_PROXY_* env vars):
  --listen ADDR              Listen address for serve (default %s; AGY_PROXY_LISTEN)
  --upstream URL             Cloud Code upstream URL (default %s; AGY_PROXY_UPSTREAM)
  --upstream-proxy URL       External HTTP/HTTPS/SOCKS5 proxy URL (default auto-detect; AGY_PROXY_UPSTREAM_PROXY)
  --gzip-level INT           Gzip level: -1 (default), 0 (off), 1 (fastest) .. 9 (best) (AGY_PROXY_GZIP_LEVEL)
  --gzip-min-bytes INT       Minimum request body bytes to compress (default %d; AGY_PROXY_GZIP_MIN_BYTES)
  --block-telemetry BOOL     Reject play.googleapis.com CONNECT with 403 & pass --disable-telemetry to acp (default true; AGY_PROXY_BLOCK_TELEMETRY)
  --offload-media BOOL       Strip historical inlineData (video/image/audio) from completed turns & deduplicate active-turn repeats (default false; AGY_PROXY_OFFLOAD_MEDIA)
  --offload-keep-turns INT   Active user turns to keep inline media intact (default %d; AGY_PROXY_OFFLOAD_KEEP_TURNS)
  --offload-min-bytes INT    Minimum base64 size to offload (default %d; AGY_PROXY_OFFLOAD_MIN_BYTES)
  --offload-turn-budget INT  Max base64 media bytes within active turns, 0 disables (default %d; AGY_PROXY_OFFLOAD_TURN_BUDGET)
  --dedup-tools BOOL         Supersede historical read_file responses replaced by later reads/edits (default false; AGY_PROXY_DEDUP_TOOLS)
  --trim-video BOOL          Trim/resample video inlineData by videoMetadata via ffmpeg with LRU cache (default false; AGY_PROXY_TRIM_VIDEO)
  --trim-video-min-bytes INT Minimum raw video bytes to trim (default %d; AGY_PROXY_TRIM_VIDEO_MIN_BYTES)
  --ffmpeg PATH              ffmpeg executable path for --trim-video (default ffmpeg; AGY_PROXY_FFMPEG)
  --tier-pro IDS             Comma-separated model IDs prepended to tieredModelIds.pro (default empty; AGY_PROXY_TIER_PRO)
  --tier-flash IDS           Comma-separated model IDs prepended to tieredModelIds.flash (default empty; AGY_PROXY_TIER_FLASH)
  --tier-flash-lite IDS      Comma-separated model IDs prepended to tieredModelIds.flashLite (default empty; AGY_PROXY_TIER_FLASH_LITE)
  --response-header-timeout DUR
                             Max wait for upstream response headers, e.g. 90s (default 0, disabled; AGY_PROXY_RESPONSE_HEADER_TIMEOUT)
  --sse-idle-timeout DUR     Max idle gap between SSE chunks, e.g. 120s (default 0, disabled; AGY_PROXY_SSE_IDLE_TIMEOUT)
  --log-requests BOOL        Log per-request compression stats to stderr (default false; AGY_PROXY_LOG_REQUESTS)
`, proxy.Version, proxy.DefaultServeAddr, proxy.DefaultServeAddr, proxy.DefaultCloudCodeUpstream,
		proxy.DefaultGzipMinBytes, proxy.DefaultOffloadKeepTurns, proxy.DefaultOffloadMinBytes,
		proxy.DefaultOffloadTurnBudget, proxy.DefaultVideoTrimMinBytes)
}

func defaultDaemonAddr() string {
	return envString("AGY_PROXY_LISTEN", proxy.DefaultServeAddr)
}

type optionalStringFlag struct {
	val string
	set bool
}

func (f *optionalStringFlag) String() string { return f.val }

func (f *optionalStringFlag) Set(s string) error {
	f.val = s
	f.set = true
	return nil
}

type proxyFlags struct {
	upstream              string
	upstreamProxy         optionalStringFlag
	gzipLevel             int
	gzipMinBytes          int
	blockTelemetry        bool
	offloadMedia          bool
	offloadKeepTurns      int
	offloadMinBytes       int
	offloadTurnBudget     int
	dedupTools            bool
	trimVideo             bool
	videoTrimMinBytes     int
	ffmpegBin             string
	tierPro               string
	tierFlash             string
	tierFlashLite         string
	responseHeaderTimeout string
	sseIdleTimeout        string
	logRequests           bool
}

func registerProxyFlags(fs *flag.FlagSet) *proxyFlags {
	def := proxy.DefaultConfig()
	pf := &proxyFlags{}
	if v, ok := os.LookupEnv("AGY_PROXY_UPSTREAM_PROXY"); ok {
		pf.upstreamProxy = optionalStringFlag{val: v, set: true}
	}
	fs.StringVar(&pf.upstream, "upstream", envString("AGY_PROXY_UPSTREAM", proxy.DefaultCloudCodeUpstream), "upstream Cloud Code URL")
	fs.Var(&pf.upstreamProxy, "upstream-proxy", "external HTTP/HTTPS/SOCKS5 proxy URL")
	fs.IntVar(&pf.gzipLevel, "gzip-level", envInt("AGY_PROXY_GZIP_LEVEL", def.GzipLevel), "gzip compression level (-1..9)")
	fs.IntVar(&pf.gzipMinBytes, "gzip-min-bytes", envInt("AGY_PROXY_GZIP_MIN_BYTES", def.GzipMinBytes), "minimum bytes to gzip")
	fs.BoolVar(&pf.blockTelemetry, "block-telemetry", envBool("AGY_PROXY_BLOCK_TELEMETRY", def.BlockTelemetry), "block Clearcut telemetry uploads")
	fs.BoolVar(&pf.offloadMedia, "offload-media", envBool("AGY_PROXY_OFFLOAD_MEDIA", def.OffloadMedia), "offload historical multimodal inlineData")
	fs.IntVar(&pf.offloadKeepTurns, "offload-keep-turns", envInt("AGY_PROXY_OFFLOAD_KEEP_TURNS", def.OffloadKeepTurns), "active user turns to keep inline media")
	fs.IntVar(&pf.offloadMinBytes, "offload-min-bytes", envInt("AGY_PROXY_OFFLOAD_MIN_BYTES", def.OffloadMinBytes), "minimum base64 bytes to offload")
	fs.IntVar(&pf.offloadTurnBudget, "offload-turn-budget", envInt("AGY_PROXY_OFFLOAD_TURN_BUDGET", def.OffloadTurnBudget), "max base64 media bytes within active turns")
	fs.BoolVar(&pf.dedupTools, "dedup-tools", envBool("AGY_PROXY_DEDUP_TOOLS", def.DedupTools), "supersede historical read_file outputs replaced by later read/edit turns")
	fs.BoolVar(&pf.trimVideo, "trim-video", envBool("AGY_PROXY_TRIM_VIDEO", def.TrimVideo), "trim/resample video inlineData by videoMetadata via ffmpeg")
	fs.IntVar(&pf.videoTrimMinBytes, "trim-video-min-bytes", envInt("AGY_PROXY_TRIM_VIDEO_MIN_BYTES", def.VideoTrimMinBytes), "minimum raw video bytes to trim")
	fs.StringVar(&pf.ffmpegBin, "ffmpeg", envString("AGY_PROXY_FFMPEG", def.FFmpegBin), "ffmpeg executable path for --trim-video")
	fs.StringVar(&pf.tierPro, "tier-pro", envString("AGY_PROXY_TIER_PRO", ""), "comma-separated model IDs prepended to tieredModelIds.pro")
	fs.StringVar(&pf.tierFlash, "tier-flash", envString("AGY_PROXY_TIER_FLASH", ""), "comma-separated model IDs prepended to tieredModelIds.flash")
	fs.StringVar(&pf.tierFlashLite, "tier-flash-lite", envString("AGY_PROXY_TIER_FLASH_LITE", ""), "comma-separated model IDs prepended to tieredModelIds.flashLite")
	fs.StringVar(&pf.responseHeaderTimeout, "response-header-timeout", envString("AGY_PROXY_RESPONSE_HEADER_TIMEOUT", "0"), "max wait for upstream response headers (0 disables)")
	fs.StringVar(&pf.sseIdleTimeout, "sse-idle-timeout", envString("AGY_PROXY_SSE_IDLE_TIMEOUT", "0"), "max idle gap between SSE response chunks (0 disables)")
	fs.BoolVar(&pf.logRequests, "log-requests", envBool("AGY_PROXY_LOG_REQUESTS", false), "log per-request compression metrics")
	return pf
}

func (pf *proxyFlags) toConfig(listenAddr string) (proxy.Config, error) {
	cfg := proxy.DefaultConfig()
	cfg.ListenAddr = listenAddr
	upURL, err := proxy.ParseUpstreamURL(pf.upstream)
	if err != nil {
		return cfg, err
	}
	cfg.UpstreamURL = upURL

	if pf.upstreamProxy.set {
		pu, perr := proxy.ParseProxyURL(pf.upstreamProxy.val)
		if perr != nil {
			return cfg, perr
		}
		cfg.UpstreamProxyURL = pu
	} else {
		cfg.UpstreamProxyURL = proxy.DetectAmbientUpstreamProxy()
	}

	cfg.GzipLevel = pf.gzipLevel
	cfg.GzipMinBytes = pf.gzipMinBytes
	cfg.BlockTelemetry = pf.blockTelemetry
	cfg.OffloadMedia = pf.offloadMedia
	cfg.OffloadKeepTurns = pf.offloadKeepTurns
	cfg.OffloadMinBytes = pf.offloadMinBytes
	cfg.OffloadTurnBudget = pf.offloadTurnBudget
	cfg.DedupTools = pf.dedupTools
	cfg.TrimVideo = pf.trimVideo
	cfg.VideoTrimMinBytes = pf.videoTrimMinBytes
	cfg.FFmpegBin = pf.ffmpegBin
	cfg.TierOverrides = proxy.TierOverrides{
		Pro:       proxy.ParseTierModelList(pf.tierPro),
		Flash:     proxy.ParseTierModelList(pf.tierFlash),
		FlashLite: proxy.ParseTierModelList(pf.tierFlashLite),
	}
	respHdrTimeout, err := parseDurationFlag("response-header-timeout", pf.responseHeaderTimeout)
	if err != nil {
		return cfg, err
	}
	sseIdleTimeout, err := parseDurationFlag("sse-idle-timeout", pf.sseIdleTimeout)
	if err != nil {
		return cfg, err
	}
	cfg.ResponseHeaderTimeout = respHdrTimeout
	cfg.SSEIdleTimeout = sseIdleTimeout
	cfg.LogRequests = pf.logRequests
	return cfg, nil
}

func parseDurationFlag(name, raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", name, raw, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("%s %s must be >= 0", name, d)
	}
	if d != 0 && (d < time.Millisecond || d%time.Millisecond != 0) {
		return 0, fmt.Errorf("%s %s must be 0 or a whole multiple of 1ms", name, d)
	}
	return d, nil
}

func cmdServe(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", defaultDaemonAddr(), "local listen address")
	pf := registerProxyFlags(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := pf.toConfig(*listen)
	if err != nil {
		fmt.Fprintf(stderr, "agy-proxy serve: %v\n", err)
		return 2
	}

	logger := log.New(stderr, "[agy-proxy] ", log.LstdFlags)
	srv, err := proxy.Start(cfg, logger)
	if err != nil {
		fmt.Fprintf(stderr, "agy-proxy serve: %v\n", err)
		return 1
	}

	st := srv.Stats()
	upProxyDesc := cmp.Or(st.UpstreamProxy, "direct")
	tierDesc := cmp.Or(st.TierOverrides.Summary(), "none")
	logger.Printf("listening on %s -> %s (upstream_proxy=%s, gzip_level=%d, min_bytes=%d, block_telemetry=%v, offload_media=%v, offload_turn_budget=%s, dedup_tools=%v, trim_video=%v, tier_overrides=%s, response_header_timeout=%s, sse_idle_timeout=%s)",
		srv.URL(), cfg.UpstreamURL.Redacted(), upProxyDesc, cfg.GzipLevel, cfg.GzipMinBytes, cfg.BlockTelemetry, cfg.OffloadMedia, formatBytes(uint64(max(cfg.OffloadTurnBudget, 0))), cfg.DedupTools, cfg.TrimVideo, tierDesc, cfg.ResponseHeaderTimeout, cfg.SSEIdleTimeout)
	fmt.Fprintf(stdout, "%s\n", srv.URL())

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	<-sigCh
	signal.Stop(sigCh)

	st = srv.Stats()
	srv.Close()
	logger.Printf("shutdown: requests=%d compressed=%d raw=%s sent=%s saved_gzip=%s saved_offload=%s dedup_items=%d saved_tool_dedup=%s tool_dedup_items=%d saved_video_trim=%s trim_items=%d tier_rewrites=%d telemetry_blocked=%d response_header_timeouts=%d sse_idle_timeouts=%d",
		st.RequestsTotal, st.RequestsCompressed,
		formatBytes(st.RawUploadBytes), formatBytes(st.SentUploadBytes),
		formatBytes(st.SavedGzipBytes), formatBytes(st.SavedOffloadBytes), st.MediaDedupItems,
		formatBytes(st.SavedToolDedupBytes), st.ToolDedupItems,
		formatBytes(st.SavedVideoTrimBytes), st.VideoTrimItems,
		st.TierRewriteRequests, st.TelemetryBlockedCount,
		st.ResponseHeaderTimeouts, st.SSEIdleTimeouts)
	return 0
}

func cmdExec(args []string, rawPassThrough bool, preResolvedAgy string, _, stderr io.Writer) int {
	var proxyArgs, childArgs []string
	var agyPathFlag string
	var daemonAddrFlag string
	var standalone bool

	fs := flag.NewFlagSet("exec", flag.ContinueOnError)
	fs.SetOutput(stderr)
	pf := registerProxyFlags(fs)
	fs.StringVar(&daemonAddrFlag, "listen", defaultDaemonAddr(), "daemon address to probe before starting ephemeral proxy")
	fs.StringVar(&agyPathFlag, "agy", os.Getenv("AGY_PROXY_AGY_BIN"), "explicit path to real agy binary")
	fs.BoolVar(&standalone, "standalone", envBool("AGY_PROXY_STANDALONE", false), "always spawn an in-process ephemeral proxy instead of reusing daemon")

	if rawPassThrough {
		childArgs = args
	} else {
		// Scan only leading known proxy flags from left to right; stop at the first non-proxy argument
		// or leading `--` separator so downstream `agy` arguments (including internal `--`) pass untouched.
		proxyArgs, childArgs = splitLeadingProxyFlags(fs, args)
		if len(childArgs) > 0 && childArgs[0] == "--" {
			childArgs = childArgs[1:]
		}
	}

	if len(proxyArgs) > 0 {
		if err := fs.Parse(proxyArgs); err != nil {
			return 2
		}
	}

	hasCLIBehaviorOverrides := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "agy", "standalone", "listen":
		default:
			hasCLIBehaviorOverrides = true
		}
	})

	cfg, err := pf.toConfig("127.0.0.1:0")
	if err != nil {
		fmt.Fprintf(stderr, "agy-proxy: %v\n", err)
		return 2
	}

	explicitAgy := cmp.Or(agyPathFlag, preResolvedAgy)
	bin, finalArgs, err := resolveAgyCommand(explicitAgy, childArgs, rawPassThrough)
	if err != nil {
		fmt.Fprintf(stderr, "agy-proxy: %v\n", err)
		return 127
	}

	var proxyURL string
	activeBlockTelemetry := cfg.BlockTelemetry
	var srv *proxy.Server

	if !standalone && !hasCLIBehaviorOverrides {
		if dialURL, snap, ok := probeDaemonCompatible(daemonAddrFlag, cfg); ok {
			proxyURL = dialURL
			activeBlockTelemetry = snap.BlockTelemetry
		}
	}

	if proxyURL == "" {
		logger := log.New(stderr, "[agy-proxy] ", log.LstdFlags)
		srv, err = proxy.Start(cfg, logger)
		if err != nil {
			fmt.Fprintf(stderr, "agy-proxy: failed to start local proxy: %v\n", err)
			return 1
		}
		defer srv.Close()
		proxyURL = srv.URL()
	}

	if len(finalArgs) > 0 && finalArgs[0] == "acp" {
		finalArgs = augmentACPArgs(finalArgs, proxyURL, activeBlockTelemetry)
	}

	childEnv := proxy.ChildProxyEnv(os.Environ(), proxyURL, cfg.UpstreamProxyURL, activeBlockTelemetry, "CLOUD_CODE_URL="+proxyURL)

	cmd := prepareChildCommand(bin, finalArgs)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = stderr
	cmd.Env = childEnv

	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "agy-proxy: start %s: %v\n", bin, err)
		return 1
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- cmd.Wait()
	}()

	for {
		select {
		case sig := <-sigCh:
			forwardChildSignal(cmd.Process, sig)
		case waitErr := <-doneCh:
			signal.Stop(sigCh)
			if waitErr == nil {
				return 0
			}
			if code, ok := exitCodeFromError(waitErr); ok {
				return code
			}
			fmt.Fprintf(stderr, "agy-proxy: wait %s: %v\n", bin, waitErr)
			return 1
		}
	}
}

func fetchDaemonStatus(addr string, timeout time.Duration) (string, proxy.Snapshot, []byte, error) {
	var snap proxy.Snapshot
	baseURL, err := proxy.NormalizeClientDialURL(addr)
	if err != nil {
		return "", snap, nil, err
	}

	tr := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}
	resp, err := client.Get(baseURL + proxy.StatusPath)
	if err != nil {
		return baseURL, snap, nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return baseURL, snap, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return baseURL, snap, raw, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		return baseURL, snap, raw, fmt.Errorf("invalid JSON: %w", err)
	}
	if snap.Service != "agy-proxy" {
		return baseURL, snap, raw, fmt.Errorf("unexpected service %q", snap.Service)
	}
	return baseURL, snap, raw, nil
}

// probeDaemonCompatible checks whether a running agy-proxy daemon can serve this invocation.
// When no AGY_PROXY_* behavior env vars are explicitly set, the wrapper inherits the daemon's
// active feature toggles (such as --offload-media); when any AGY_PROXY_* behavior env var IS
// explicitly set in the caller's environment, the daemon must match that override.
func probeDaemonCompatible(addr string, want proxy.Config) (string, proxy.Snapshot, bool) {
	dialURL, snap, _, err := fetchDaemonStatus(addr, 80*time.Millisecond)
	if err != nil || dialURL == "" {
		return "", snap, false
	}
	if !strings.EqualFold(strings.TrimRight(snap.Upstream, "/"), strings.TrimRight(want.UpstreamURL.Redacted(), "/")) {
		return "", snap, false
	}
	if _, ok := os.LookupEnv("AGY_PROXY_GZIP_LEVEL"); ok && snap.GzipLevel != want.GzipLevel {
		return "", snap, false
	}
	if _, ok := os.LookupEnv("AGY_PROXY_GZIP_MIN_BYTES"); ok && snap.GzipMinBytes != want.GzipMinBytes {
		return "", snap, false
	}
	if _, ok := os.LookupEnv("AGY_PROXY_BLOCK_TELEMETRY"); ok && snap.BlockTelemetry != want.BlockTelemetry {
		return "", snap, false
	}
	if _, ok := os.LookupEnv("AGY_PROXY_OFFLOAD_MEDIA"); ok && snap.OffloadMedia != want.OffloadMedia {
		return "", snap, false
	}
	if _, ok := os.LookupEnv("AGY_PROXY_OFFLOAD_KEEP_TURNS"); ok && snap.OffloadKeepTurns != max(want.OffloadKeepTurns, 0) {
		return "", snap, false
	}
	if _, ok := os.LookupEnv("AGY_PROXY_OFFLOAD_TURN_BUDGET"); ok && snap.OffloadTurnBudget != max(want.OffloadTurnBudget, 0) {
		return "", snap, false
	}
	if _, ok := os.LookupEnv("AGY_PROXY_DEDUP_TOOLS"); ok && snap.DedupTools != want.DedupTools {
		return "", snap, false
	}
	if _, ok := os.LookupEnv("AGY_PROXY_TRIM_VIDEO"); ok && snap.TrimVideo != want.TrimVideo {
		return "", snap, false
	}
	_, hasTierPro := os.LookupEnv("AGY_PROXY_TIER_PRO")
	_, hasTierFlash := os.LookupEnv("AGY_PROXY_TIER_FLASH")
	_, hasTierFlashLite := os.LookupEnv("AGY_PROXY_TIER_FLASH_LITE")
	if hasTierPro || hasTierFlash || hasTierFlashLite {
		wantTiers := want.TierOverrides.Normalized()
		if hasTierPro && !slices.Equal(snap.TierOverrides.Pro, wantTiers.Pro) {
			return "", snap, false
		}
		if hasTierFlash && !slices.Equal(snap.TierOverrides.Flash, wantTiers.Flash) {
			return "", snap, false
		}
		if hasTierFlashLite && !slices.Equal(snap.TierOverrides.FlashLite, wantTiers.FlashLite) {
			return "", snap, false
		}
	}
	if _, ok := os.LookupEnv("AGY_PROXY_UPSTREAM_PROXY"); ok {
		wantProxy := ""
		if want.UpstreamProxyURL != nil {
			wantProxy = want.UpstreamProxyURL.Redacted()
		}
		if snap.UpstreamProxy != wantProxy {
			return "", snap, false
		}
	}
	if _, ok := os.LookupEnv("AGY_PROXY_RESPONSE_HEADER_TIMEOUT"); ok && snap.ResponseHeaderTimeoutMs != want.ResponseHeaderTimeout.Milliseconds() {
		return "", snap, false
	}
	if _, ok := os.LookupEnv("AGY_PROXY_SSE_IDLE_TIMEOUT"); ok && snap.SSEIdleTimeoutMs != want.SSEIdleTimeout.Milliseconds() {
		return "", snap, false
	}
	return dialURL, snap, true
}

// resolveAgyCommand always resolves the real agy executable without hijacking arbitrary
// positional arguments via exec.LookPath; a leading bare "agy" token (e.g. `agy-proxy -- agy -p hi`)
// is stripped only in explicit wrapper mode, never in transparent `agy` shim mode.
func resolveAgyCommand(explicitAgy string, childArgs []string, rawPassThrough bool) (bin string, finalArgs []string, err error) {
	if !rawPassThrough && len(childArgs) > 0 {
		first := childArgs[0]
		if !strings.ContainsAny(first, `/\`) && trimExecutableExt(first) == "agy" {
			childArgs = childArgs[1:]
		}
	}
	realAgy, ferr := findRealAgy(explicitAgy)
	if ferr != nil {
		return "", nil, ferr
	}
	return realAgy, childArgs, nil
}

func currentProcessInfos() (selfInfo, arg0Info os.FileInfo) {
	if selfExe, err := os.Executable(); err == nil {
		selfInfo, _ = os.Stat(selfExe)
	}
	if len(os.Args) > 0 && strings.ContainsAny(os.Args[0], `/\`) {
		arg0Info, _ = os.Stat(os.Args[0])
	}
	return selfInfo, arg0Info
}

func normalizeDirKey(dir string) string {
	clean := filepath.Clean(dir)
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func findRealAgy(explicitPath string) (string, error) {
	if strings.TrimSpace(explicitPath) != "" {
		info, err := os.Stat(explicitPath)
		if err != nil || info.IsDir() {
			return "", fmt.Errorf("configured agy binary %q not found", explicitPath)
		}
		selfInfo, arg0Info := currentProcessInfos()
		if isSelfOrManagedShimWithInfo(explicitPath, info, selfInfo, arg0Info) {
			return "", fmt.Errorf("configured agy binary %q points to agy-proxy itself", explicitPath)
		}
		return explicitPath, nil
	}

	candidates := []string{"agy"}
	if runtime.GOOS == "windows" {
		candidates = []string{"agy.exe", "agy.cmd", "agy.bat", "agy"}
	}

	var selfInfo, arg0Info os.FileInfo
	loadedProcInfo := false
	seenDirs := map[string]struct{}{}

	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		dirKey := normalizeDirKey(dir)
		if _, dup := seenDirs[dirKey]; dup {
			continue
		}
		seenDirs[dirKey] = struct{}{}

		cleanDir := filepath.Clean(dir)
		for _, name := range candidates {
			cand := filepath.Join(cleanDir, name)
			info, err := os.Stat(cand)
			if err != nil || info.IsDir() {
				continue
			}
			if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
				continue
			}
			if !loadedProcInfo {
				selfInfo, arg0Info = currentProcessInfos()
				loadedProcInfo = true
			}
			if isSelfOrManagedShimWithInfo(cand, info, selfInfo, arg0Info) {
				continue
			}
			return cand, nil
		}
	}

	return "", errors.New("could not find real 'agy' executable in PATH (set --agy or AGY_PROXY_AGY_BIN)")
}

func isSelfOrManagedShim(candidatePath string) bool {
	candInfo, err := os.Stat(candidatePath)
	if err != nil {
		return false
	}
	selfInfo, arg0Info := currentProcessInfos()
	return isSelfOrManagedShimWithInfo(candidatePath, candInfo, selfInfo, arg0Info)
}

func isSelfOrManagedShimWithInfo(candidatePath string, candInfo, selfInfo, arg0Info os.FileInfo) bool {
	if selfInfo != nil && os.SameFile(candInfo, selfInfo) {
		return true
	}
	if arg0Info != nil && os.SameFile(candInfo, arg0Info) {
		return true
	}
	if candInfo.Size() <= 0 || candInfo.Size() >= 4096 {
		return false
	}
	f, err := os.Open(candidatePath)
	if err != nil {
		return false
	}
	var buf [512]byte
	n, _ := f.Read(buf[:])
	_ = f.Close()
	return bytes.Contains(buf[:n], shimMarkerBytes)
}

func augmentACPArgs(args []string, proxyURL string, blockTelemetry bool) []string {
	hasEndpoint := false
	hasDisableTelemetry := false
	for _, a := range args[1:] {
		if a == "--cloud_code_endpoint" || strings.HasPrefix(a, "--cloud_code_endpoint=") {
			hasEndpoint = true
		}
		if a == "--disable-telemetry" || strings.HasPrefix(a, "--disable-telemetry=") ||
			a == "--disable_telemetry" || strings.HasPrefix(a, "--disable_telemetry=") {
			hasDisableTelemetry = true
		}
	}
	out := make([]string, 0, len(args)+2)
	out = append(out, args[0])
	if !hasEndpoint {
		out = append(out, "--cloud_code_endpoint="+proxyURL)
	}
	if blockTelemetry && !hasDisableTelemetry {
		out = append(out, "--disable-telemetry")
	}
	out = append(out, args[1:]...)
	return out
}

func cmdStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", defaultDaemonAddr(), "daemon listen address")
	asJSON := fs.Bool("json", false, "output raw JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	_, st, raw, err := fetchDaemonStatus(*addr, 2*time.Second)
	if err != nil {
		fmt.Fprintf(stderr, "agy-proxy status: daemon not reachable at %s (%v)\n", *addr, err)
		return 1
	}

	if *asJSON {
		_, _ = stdout.Write(bytes.TrimRight(raw, "\r\n"))
		fmt.Fprintln(stdout)
		return 0
	}

	fmt.Fprintf(stdout, "agy-proxy %s (pid %d, uptime %ds)\n", st.Version, st.PID, st.UptimeSec)
	fmt.Fprintf(stdout, "  Listen:             %s -> %s\n", st.Listen, st.Upstream)
	if st.UpstreamProxy != "" {
		fmt.Fprintf(stdout, "  Upstream Proxy:     %s\n", st.UpstreamProxy)
	}
	fmt.Fprintf(stdout, "  Features:           gzip(level=%d, min=%dB) block_telemetry=%v offload_media=%v(budget=%s) dedup_tools=%v trim_video=%v\n",
		st.GzipLevel, st.GzipMinBytes, st.BlockTelemetry, st.OffloadMedia, formatBytes(uint64(max(st.OffloadTurnBudget, 0))), st.DedupTools, st.TrimVideo)
	fmt.Fprintf(stdout, "  Requests:           %d total (%d gzip-compressed)\n", st.RequestsTotal, st.RequestsCompressed)
	fmt.Fprintf(stdout, "  Upload Traffic:     %s raw -> %s sent (saved %s, ratio %.1f%%)\n",
		formatBytes(st.RawUploadBytes), formatBytes(st.SentUploadBytes),
		formatBytes(st.SavedGzipBytes), st.CompressionRatio*100)
	if st.OffloadMedia || st.SavedOffloadBytes > 0 {
		fmt.Fprintf(stdout, "  Media Offloaded:    %d items (%d dedup) across %d requests (saved %s before gzip)\n",
			st.MediaOffloadItems, st.MediaDedupItems, st.MediaOffloadRequests, formatBytes(st.SavedOffloadBytes))
	}
	if st.DedupTools || st.SavedToolDedupBytes > 0 || st.ToolDedupItems > 0 {
		fmt.Fprintf(stdout, "  Tools Superseded:   %d items across %d requests (saved %s before gzip)\n",
			st.ToolDedupItems, st.ToolDedupRequests, formatBytes(st.SavedToolDedupBytes))
	}
	if st.TrimVideo || st.SavedVideoTrimBytes > 0 || st.VideoTrimItems > 0 {
		fmt.Fprintf(stdout, "  Video Trimmed:      %d items (%d cache hits) across %d requests (saved %s before gzip)\n",
			st.VideoTrimItems, st.VideoTrimCacheHits, st.VideoTrimRequests, formatBytes(st.SavedVideoTrimBytes))
	}
	if st.TierOverrides.Enabled() || st.TierRewriteRequests > 0 {
		fmt.Fprintf(stdout, "  Tier Overrides:     %s (%d fetchAvailableModels responses rewritten)\n",
			cmp.Or(st.TierOverrides.Summary(), "none"), st.TierRewriteRequests)
	}
	if st.ResponseHeaderTimeoutMs > 0 || st.SSEIdleTimeoutMs > 0 || st.ResponseHeaderTimeouts > 0 || st.SSEIdleTimeouts > 0 {
		fmt.Fprintf(stdout, "  Stream Timeouts:    response_header=%s (%d timeouts), sse_idle=%s (%d timeouts)\n",
			time.Duration(st.ResponseHeaderTimeoutMs)*time.Millisecond, st.ResponseHeaderTimeouts,
			time.Duration(st.SSEIdleTimeoutMs)*time.Millisecond, st.SSEIdleTimeouts)
	}
	fmt.Fprintf(stdout, "  Telemetry Blocked:  %d connections (%d passthrough CONNECT tunnels)\n",
		st.TelemetryBlockedCount, st.ConnectTunnelsTotal)
	return 0
}

func defaultShimDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "share", "shims")
}

func cmdWrap(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("wrap", flag.ContinueOnError)
	fs.SetOutput(stderr)
	shimDir := fs.String("shim-dir", defaultShimDir(), "directory to place the 'agy' wrapper shim")
	proxyBin := fs.String("proxy-bin", "", "explicit path to agy-proxy executable (defaults to current binary)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*shimDir) == "" {
		fmt.Fprintln(stderr, "agy-proxy wrap: --shim-dir is required")
		return 2
	}

	selfPath := *proxyBin
	if selfPath == "" {
		var err error
		selfPath, err = os.Executable()
		if err != nil {
			fmt.Fprintf(stderr, "agy-proxy wrap: resolve executable: %v\n", err)
			return 1
		}
		if resolved, lerr := filepath.EvalSymlinks(selfPath); lerr == nil {
			selfPath = resolved
		}
	}
	absSelf, err := filepath.Abs(selfPath)
	if err != nil {
		fmt.Fprintf(stderr, "agy-proxy wrap: %v\n", err)
		return 1
	}

	if err := os.MkdirAll(*shimDir, 0o755); err != nil {
		fmt.Fprintf(stderr, "agy-proxy wrap: mkdir %s: %v\n", *shimDir, err)
		return 1
	}

	var shimPath, content string
	var mode os.FileMode
	if runtime.GOOS == "windows" {
		shimPath = filepath.Join(*shimDir, "agy.cmd")
		content = fmt.Sprintf("@echo off\r\nREM %s\r\n\"%s\" exec -- %%*\r\n", shimMarker, absSelf)
		mode = 0o644
	} else {
		shimPath = filepath.Join(*shimDir, "agy")
		escaped := strings.ReplaceAll(absSelf, `'`, `'\''`)
		content = fmt.Sprintf("#!/bin/sh\n# %s\nexec '%s' exec -- \"$@\"\n", shimMarker, escaped)
		mode = 0o755
	}

	if linfo, lerr := os.Lstat(shimPath); lerr == nil {
		if linfo.IsDir() || linfo.Mode()&os.ModeSymlink != 0 || !isSelfOrManagedShim(shimPath) {
			fmt.Fprintf(stderr, "agy-proxy wrap: refusing to overwrite non-shim file %s\n", shimPath)
			return 1
		}
	}

	tmpFile, err := os.CreateTemp(*shimDir, "."+filepath.Base(shimPath)+".tmp-*")
	if err != nil {
		fmt.Fprintf(stderr, "agy-proxy wrap: create temp file: %v\n", err)
		return 1
	}
	tmpPath := tmpFile.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.WriteString(content); err != nil {
		_ = tmpFile.Close()
		fmt.Fprintf(stderr, "agy-proxy wrap: write %s: %v\n", tmpPath, err)
		return 1
	}
	if err := tmpFile.Chmod(mode); err != nil {
		_ = tmpFile.Close()
		fmt.Fprintf(stderr, "agy-proxy wrap: chmod %s: %v\n", tmpPath, err)
		return 1
	}
	if err := tmpFile.Close(); err != nil {
		fmt.Fprintf(stderr, "agy-proxy wrap: close %s: %v\n", tmpPath, err)
		return 1
	}
	if err := os.Rename(tmpPath, shimPath); err != nil {
		fmt.Fprintf(stderr, "agy-proxy wrap: install %s: %v\n", shimPath, err)
		return 1
	}
	keepTmp = true

	fmt.Fprintf(stdout, "Installed agy shim at %s\n", shimPath)
	if !pathContainsBefore(*shimDir) {
		if runtime.GOOS == "windows" {
			fmt.Fprintf(stdout, "Ensure %s precedes your agy binary directory in PATH:\n  $env:Path = \"%s;$env:Path\"\n", *shimDir, *shimDir)
		} else {
			fmt.Fprintf(stdout, "Ensure %s precedes your agy binary directory in PATH:\n  export PATH=\"%s:$PATH\"\n", *shimDir, *shimDir)
		}
	}
	return 0
}

func cmdUnwrap(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("unwrap", flag.ContinueOnError)
	fs.SetOutput(stderr)
	shimDir := fs.String("shim-dir", defaultShimDir(), "directory containing the 'agy' wrapper shim")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*shimDir) == "" {
		fmt.Fprintln(stderr, "agy-proxy unwrap: --shim-dir is required")
		return 2
	}

	name := "agy"
	if runtime.GOOS == "windows" {
		name = "agy.cmd"
	}
	shimPath := filepath.Join(*shimDir, name)
	linfo, err := os.Lstat(shimPath)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stdout, "No shim present at %s\n", shimPath)
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "agy-proxy unwrap: %v\n", err)
		return 1
	}
	if linfo.IsDir() || linfo.Mode()&os.ModeSymlink != 0 || !isSelfOrManagedShim(shimPath) {
		fmt.Fprintf(stderr, "agy-proxy unwrap: %s was not created by agy-proxy; refusing to remove\n", shimPath)
		return 1
	}
	if err := os.Remove(shimPath); err != nil {
		fmt.Fprintf(stderr, "agy-proxy unwrap: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Removed %s\n", shimPath)
	return 0
}

func cmdEnv(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("env", flag.ContinueOnError)
	fs.SetOutput(stderr)
	shell := fs.String("shell", "auto", "target shell (auto|sh|bash|zsh|fish|pwsh)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	sh := strings.ToLower(strings.TrimSpace(*shell))
	if sh == "" || sh == "auto" {
		if runtime.GOOS == "windows" && os.Getenv("SHELL") == "" {
			sh = "pwsh"
		} else if base := filepath.Base(os.Getenv("SHELL")); base == "fish" {
			sh = "fish"
		} else {
			sh = "sh"
		}
	}

	switch sh {
	case "sh", "bash", "zsh":
		fmt.Fprintln(stdout, `agy() { command agy-proxy exec -- "$@"; }`)
	case "fish":
		fmt.Fprintln(stdout, `function agy --wraps agy; command agy-proxy exec -- $argv; end`)
	case "pwsh", "powershell":
		fmt.Fprintln(stdout, `function agy { agy-proxy exec -- @args }`)
	default:
		fmt.Fprintf(stderr, "agy-proxy env: unsupported shell %q (use sh, bash, zsh, fish, or pwsh)\n", sh)
		return 2
	}
	return 0
}

func splitLeadingProxyFlags(fs *flag.FlagSet, args []string) (proxyFlagsOut, rest []string) {
	type boolFlag interface {
		IsBoolFlag() bool
	}
	i := 0
	for i < len(args) {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" || arg == "--" {
			break
		}
		trimmed := strings.TrimLeft(arg, "-")
		name, _, hasEq := strings.Cut(trimmed, "=")
		f := fs.Lookup(name)
		if f == nil {
			break
		}
		if hasEq {
			i++
			continue
		}
		if bf, ok := f.Value.(boolFlag); ok && bf.IsBoolFlag() {
			i++
			continue
		}
		if i+1 >= len(args) {
			i++
			break
		}
		i += 2
	}
	return args[:i], args[i:]
}

func pathContainsBefore(shimDir string) bool {
	shimKey := normalizeDirKey(shimDir)
	var realKey string
	if realAgy, err := findRealAgy(""); err == nil {
		realKey = normalizeDirKey(filepath.Dir(realAgy))
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		dirKey := normalizeDirKey(dir)
		if dirKey == shimKey {
			return true
		}
		if realKey != "" && dirKey == realKey {
			return false
		}
	}
	return false
}

func envString(key, fallback string) string {
	return cmp.Or(strings.TrimSpace(os.Getenv(key)), fallback)
}

func envInt(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return fallback
}

func formatBytes(n uint64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n >= gib:
		return fmt.Sprintf("%.2f GiB", float64(n)/float64(gib))
	case n >= mib:
		return fmt.Sprintf("%.2f MiB", float64(n)/float64(mib))
	case n >= kib:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(kib))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
