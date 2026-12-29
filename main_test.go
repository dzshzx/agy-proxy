package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dzshzx/agy-proxy/internal/proxy"
)

func writeFakeAgyScript(t *testing.T, dir string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake agy test skipped on windows")
	}
	scriptPath := filepath.Join(dir, "agy")
	script := `#!/bin/sh
set -eu
echo "ARGS=$*"
echo "CLOUD_CODE_URL=${CLOUD_CODE_URL:-}"
echo "HTTPS_PROXY=${HTTPS_PROXY:-}"
echo "NO_PROXY=${NO_PROXY:-}"
python3 - "$CLOUD_CODE_URL" <<'PY'
import sys, urllib.request
url = sys.argv[1] + "/v1internal:streamGenerateContent?alt=sse"
body = (b'{"contents":[{"role":"user","parts":[{"text":"' + b'hello ' * 400 + b'"}]}]}')
req = urllib.request.Request(url, data=body, headers={"Content-Type": "application/json"}, method="POST")
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
with opener.open(req, timeout=5) as resp:
    print("RESP=" + resp.read().decode())
PY
exit "${FAKE_AGY_EXIT:-0}"
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return scriptPath
}

func captureChildStdout(t *testing.T, fn func() int) (int, string) {
	t.Helper()
	origStdout := os.Stdout
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = wPipe

	outCh := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(rPipe)
		outCh <- b
	}()

	defer func() {
		_ = wPipe.Close()
		os.Stdout = origStdout
		_ = rPipe.Close()
	}()

	code := fn()
	_ = wPipe.Close()
	os.Stdout = origStdout
	captured := <-outCh
	return code, string(captured)
}

func TestCLIShimWrapUnwrapAndExecE2E(t *testing.T) {
	var upstreamGotGzip bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Encoding") == "gzip" {
			upstreamGotGzip = true
			gr, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_, _ = io.ReadAll(gr)
			_ = gr.Close()
		}
		_, _ = w.Write([]byte("STREAM_OK"))
	}))
	defer upstream.Close()

	realBinDir := t.TempDir()
	shimDir := t.TempDir()
	fakeAgy := writeFakeAgyScript(t, realBinDir)

	origPath := os.Getenv("PATH")
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+realBinDir+string(os.PathListSeparator)+origPath)
	t.Setenv("AGY_PROXY_UPSTREAM", upstream.URL)
	t.Setenv("AGY_PROXY_STANDALONE", "true")
	t.Setenv("BASH_ENV", "")
	t.Setenv("NO_PROXY", "upper.internal")
	t.Setenv("no_proxy", "lower.internal")

	// 1. Install shim via `wrap` and verify `findRealAgy` skips the shim and finds `realBinDir/agy`.
	var out, errBuf bytes.Buffer
	if code := runMain([]string{"agy-proxy", "wrap", "--shim-dir", shimDir, "--proxy-bin", "/bin/true"}, &out, &errBuf); code != 0 {
		t.Fatalf("wrap failed (%d): %s", code, errBuf.String())
	}
	resolved, err := findRealAgy("")
	if err != nil || resolved != fakeAgy {
		t.Fatalf("findRealAgy resolved=%q err=%v, want=%q", resolved, err, fakeAgy)
	}

	// 2. Run `agy-proxy acp --process-per-session` and verify automatic --cloud_code_endpoint & --disable-telemetry injection + gzip proxy forwarding.
	out.Reset()
	errBuf.Reset()
	exitCode, childOut := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "acp", "--process-per-session"}, &out, &errBuf)
	})
	if exitCode != 0 {
		t.Fatalf("exec acp exit=%d stderr=%s out=%s", exitCode, errBuf.String(), childOut)
	}
	if !upstreamGotGzip {
		t.Fatalf("upstream did not receive gzip-compressed request; childOut=%s", childOut)
	}
	for _, mustContain := range []string{
		"--cloud_code_endpoint=http://127.0.0.1:",
		"--disable-telemetry",
		"--process-per-session",
		"RESP=STREAM_OK",
		"upper.internal",
		"lower.internal",
	} {
		if !strings.Contains(childOut, mustContain) {
			t.Fatalf("child output missing %q:\n%s", mustContain, childOut)
		}
	}

	// 3. Propagates non-zero child exit code cleanly.
	t.Setenv("FAKE_AGY_EXIT", "42")
	code42, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "--", "-p", "hi"}, &out, &errBuf)
	})
	if code42 != 42 {
		t.Fatalf("expected child exit code 42 propagated, got %d", code42)
	}

	// 4. `unwrap` removes managed shim cleanly.
	out.Reset()
	errBuf.Reset()
	if code := runMain([]string{"agy-proxy", "unwrap", "--shim-dir", shimDir}, &out, &errBuf); code != 0 {
		t.Fatalf("unwrap failed: %s", errBuf.String())
	}
	if _, stErr := os.Stat(filepath.Join(shimDir, "agy")); !os.IsNotExist(stErr) {
		t.Fatal("shim file still exists after unwrap")
	}
}

func TestCLIStatusEnvAndVersion(t *testing.T) {
	cfg := proxy.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	srv, err := proxy.Start(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	var out, errBuf bytes.Buffer
	if code := runMain([]string{"agy-proxy", "status", "--addr", srv.Addr(), "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("status --json failed: %s", errBuf.String())
	}
	var snap proxy.Snapshot
	if err := json.Unmarshal(out.Bytes(), &snap); err != nil || snap.Service != "agy-proxy" {
		t.Fatalf("invalid status JSON: %s (%v)", out.String(), err)
	}

	out.Reset()
	if code := runMain([]string{"agy-proxy", "status", "--addr", srv.Addr()}, &out, &errBuf); code != 0 {
		t.Fatalf("status human output failed: %s", errBuf.String())
	}
	if !strings.Contains(out.String(), "Upload Traffic:") {
		t.Fatalf("unexpected human status: %s", out.String())
	}

	for _, sh := range []string{"zsh", "fish", "pwsh"} {
		out.Reset()
		if code := runMain([]string{"agy-proxy", "env", "--shell", sh}, &out, &errBuf); code != 0 || out.Len() == 0 {
			t.Fatalf("env --shell %s failed (%d)", sh, code)
		}
	}

	out.Reset()
	if code := runMain([]string{"agy-proxy", "version"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), proxy.Version) {
		t.Fatalf("version failed: %s", out.String())
	}
}

func startTestDaemonWithFakeAgy(t *testing.T, upstreamURL string, modify func(*proxy.Config)) (*proxy.Server, string) {
	t.Helper()
	cfg := proxy.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	u, err := proxy.ParseUpstreamURL(upstreamURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.UpstreamURL = u
	cfg.UpstreamProxyURL = nil
	if modify != nil {
		modify(&cfg)
	}
	daemon, err := proxy.Start(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(daemon.Close)

	realBinDir := t.TempDir()
	fakeAgy := writeFakeAgyScript(t, realBinDir)
	t.Setenv("BASH_ENV", "")
	t.Setenv("PATH", realBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AGY_PROXY_LISTEN", daemon.Addr())
	t.Setenv("AGY_PROXY_UPSTREAM", upstreamURL)
	return daemon, fakeAgy
}

func TestDaemonReuseInheritsDaemonFeatures(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte("DAEMON_OK"))
	}))
	t.Cleanup(upstream.Close)

	daemon, fakeAgy := startTestDaemonWithFakeAgy(t, upstream.URL, func(cfg *proxy.Config) {
		cfg.OffloadMedia = true
	})
	t.Setenv("AGY_PROXY_LISTEN", "http://"+daemon.Addr()+"/")

	var out, errBuf bytes.Buffer
	// Passing wrapper-only `--agy` flag must NOT prevent reusing the running daemon.
	code, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "--agy", fakeAgy, "--", "-p", "ping"}, &out, &errBuf)
	})
	if code != 0 {
		t.Fatalf("daemon reuse exec failed (%d): %s", code, errBuf.String())
	}
	if st := daemon.Stats(); st.RequestsTotal == 0 || st.RequestsCompressed == 0 {
		t.Fatalf("expected daemon to serve wrapper request, got stats=%+v", st)
	}

	// Explicit AGY_PROXY_OFFLOAD_MEDIA=false env override must bypass the OffloadMedia=true daemon.
	prevReqs := daemon.Stats().RequestsTotal
	t.Setenv("AGY_PROXY_OFFLOAD_MEDIA", "false")
	codeOverride, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "-p", "ping"}, &out, &errBuf)
	})
	if codeOverride != 0 {
		t.Fatalf("env override exec failed (%d): %s", codeOverride, errBuf.String())
	}
	if daemon.Stats().RequestsTotal != prevReqs {
		t.Fatal("expected env override AGY_PROXY_OFFLOAD_MEDIA=false to spawn ephemeral proxy instead of reusing incompatible daemon")
	}
}

func TestDaemonTierOverridesStatusAndReuseCompatibility(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte("OK"))
	}))
	t.Cleanup(upstream.Close)

	daemon, _ := startTestDaemonWithFakeAgy(t, upstream.URL, func(cfg *proxy.Config) {
		cfg.TierOverrides = proxy.TierOverrides{
			Flash: []string{"gemini-helium-tiered-high"},
		}
	})

	for _, k := range []string{"AGY_PROXY_TIER_PRO", "AGY_PROXY_TIER_FLASH", "AGY_PROXY_TIER_FLASH_LITE"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}

	var out, errBuf bytes.Buffer
	if code := runMain([]string{"agy-proxy", "status", "--addr", daemon.Addr()}, &out, &errBuf); code != 0 {
		t.Fatalf("status failed: %s", errBuf.String())
	}
	if !strings.Contains(out.String(), "Tier Overrides:") || !strings.Contains(out.String(), "flash=gemini-helium-tiered-high") {
		t.Fatalf("expected Tier Overrides in status output, got:\n%s", out.String())
	}

	// Without AGY_PROXY_TIER_* set, wrapper inherits the daemon's active tier overrides.
	if code, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "-p", "ping"}, &out, &errBuf)
	}); code != 0 {
		t.Fatalf("inherit daemon tier overrides failed (%d): %s", code, errBuf.String())
	}
	if daemon.Stats().RequestsTotal == 0 {
		t.Fatal("expected wrapper to reuse daemon when AGY_PROXY_TIER_* is unset")
	}

	// Explicit matching AGY_PROXY_TIER_FLASH still reuses the daemon.
	prevReqs := daemon.Stats().RequestsTotal
	t.Setenv("AGY_PROXY_TIER_FLASH", "gemini-helium-tiered-high")
	if code, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "-p", "ping"}, &out, &errBuf)
	}); code != 0 {
		t.Fatalf("matching AGY_PROXY_TIER_FLASH failed (%d): %s", code, errBuf.String())
	}
	if daemon.Stats().RequestsTotal <= prevReqs {
		t.Fatal("expected matching AGY_PROXY_TIER_FLASH to reuse daemon")
	}

	// Different AGY_PROXY_TIER_FLASH must spawn an ephemeral proxy instead of reusing daemon.
	prevReqs = daemon.Stats().RequestsTotal
	t.Setenv("AGY_PROXY_TIER_FLASH", "gemini-4-hydrogen-tiered-high")
	if code, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "-p", "ping"}, &out, &errBuf)
	}); code != 0 {
		t.Fatalf("different AGY_PROXY_TIER_FLASH failed (%d): %s", code, errBuf.String())
	}
	if daemon.Stats().RequestsTotal != prevReqs {
		t.Fatal("expected incompatible AGY_PROXY_TIER_FLASH to bypass daemon")
	}
}

func TestInternalDoubleDashNoHijackWildcardDaemonAndShimGuards(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte("OK"))
	}))
	t.Cleanup(upstream.Close)

	// Daemon bound to 0.0.0.0:0 must normalize to 127.0.0.1:<port> for child CLOUD_CODE_URL.
	_, _ = startTestDaemonWithFakeAgy(t, upstream.URL, func(cfg *proxy.Config) {
		cfg.ListenAddr = "0.0.0.0:0"
	})

	var out, errBuf bytes.Buffer
	// 1. Downstream `mcp add srv -- npx -y pkg` must NOT drop `mcp add srv` or execute `npx`;
	//    and wildcard 0.0.0.0 daemon must inject 127.0.0.1 URL.
	code, childOut := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "mcp", "add", "srv", "--", "echo", "hello"}, &out, &errBuf)
	})
	if code != 0 {
		t.Fatalf("internal -- exec failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(childOut, "ARGS=mcp add srv -- echo hello") {
		t.Fatalf("internal -- arguments corrupted:\n%s", childOut)
	}
	var gotCloudCodeURL, gotHTTPSProxy string
	for line := range strings.SplitSeq(childOut, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "CLOUD_CODE_URL="); ok {
			gotCloudCodeURL = v
		}
		if v, ok := strings.CutPrefix(line, "HTTPS_PROXY="); ok {
			gotHTTPSProxy = v
		}
	}
	isLoopbackURL := func(u string) bool {
		return !strings.Contains(u, "0.0.0.0") && !strings.Contains(u, "[::]:") &&
			(strings.HasPrefix(u, "http://127.0.0.1:") || strings.HasPrefix(u, "http://[::1]:"))
	}
	if !isLoopbackURL(gotCloudCodeURL) || !isLoopbackURL(gotHTTPSProxy) || !strings.Contains(childOut, "RESP=OK") {
		t.Fatalf("wildcard daemon address was not normalized to loopback:\n%s", childOut)
	}

	// 2. Transparent `agy` shim mode (`argv[0] == "agy"`) with argument "ls" or "test" must invoke real agy, never /bin/ls or /usr/bin/test.
	codeShim, shimOut := captureChildStdout(t, func() int {
		return runMain([]string{"agy", "ls", "-la"}, &out, &errBuf)
	})
	if codeShim != 0 || !strings.Contains(shimOut, "ARGS=ls -la") {
		t.Fatalf("transparent shim hijacked system command instead of invoking real agy:\n%s", shimOut)
	}

	// 3. `wrap` and `unwrap` must refuse to overwrite or delete non-shim files and symlinks.
	guardDir := t.TempDir()
	shimName := "agy"
	if runtime.GOOS == "windows" {
		shimName = "agy.cmd"
	}
	nonShimPath := filepath.Join(guardDir, shimName)
	if err := os.WriteFile(nonShimPath, []byte("not-a-shim"), 0o755); err != nil {
		t.Fatal(err)
	}
	if c := runMain([]string{"agy-proxy", "wrap", "--shim-dir", guardDir}, &out, &errBuf); c == 0 {
		t.Fatal("wrap should refuse to overwrite non-shim file")
	}
	if c := runMain([]string{"agy-proxy", "unwrap", "--shim-dir", guardDir}, &out, &errBuf); c == 0 {
		t.Fatal("unwrap should refuse to delete non-shim file")
	}
}

func TestStreamTimeoutEnvParsingAndDaemonReuse(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte("OK"))
	}))
	t.Cleanup(upstream.Close)

	daemon, _ := startTestDaemonWithFakeAgy(t, upstream.URL, func(cfg *proxy.Config) {
		cfg.ResponseHeaderTimeout = 120 * time.Millisecond
		cfg.SSEIdleTimeout = 250 * time.Millisecond
	})

	var out, errBuf bytes.Buffer
	if code := runMain([]string{"agy-proxy", "status", "--addr", daemon.Addr()}, &out, &errBuf); code != 0 {
		t.Fatalf("status failed: %s", errBuf.String())
	}
	if !strings.Contains(out.String(), "Stream Timeouts:") ||
		!strings.Contains(out.String(), "response_header=120ms") ||
		!strings.Contains(out.String(), "sse_idle=250ms") {
		t.Fatalf("expected Stream Timeouts in status output, got:\n%s", out.String())
	}

	// Default zero status omits *_ms fields in JSON output.
	zeroCfg := proxy.DefaultConfig()
	zeroCfg.ListenAddr = "127.0.0.1:0"
	zeroSrv, err := proxy.Start(zeroCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer zeroSrv.Close()
	out.Reset()
	if code := runMain([]string{"agy-proxy", "status", "--addr", zeroSrv.Addr(), "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("zero status --json failed: %s", errBuf.String())
	}
	if strings.Contains(out.String(), "response_header_timeout_ms") || strings.Contains(out.String(), "sse_idle_timeout_ms") {
		t.Fatalf("expected zero timeout *_ms fields omitted from JSON, got: %s", out.String())
	}

	// Valid millisecond-granular and zero durations parse cleanly.
	for raw, want := range map[string]time.Duration{
		"0":    0,
		"0ms":  0,
		"1ms":  1 * time.Millisecond,
		"120s": 120 * time.Second,
	} {
		got, err := parseDurationFlag("test-timeout", raw)
		if err != nil || got != want {
			t.Fatalf("parseDurationFlag(%q) = (%s, %v), want (%s, nil)", raw, got, err, want)
		}
	}

	// Invalid / negative / sub-millisecond / fractional-ms duration env vars fail fast.
	for _, badEnv := range []string{"not-a-duration", "-5s", "500us", "1500us"} {
		t.Setenv("AGY_PROXY_RESPONSE_HEADER_TIMEOUT", badEnv)
		errBuf.Reset()
		if code := runMain([]string{"agy-proxy", "serve", "--listen", "127.0.0.1:0"}, &out, &errBuf); code != 2 {
			t.Fatalf("expected exit 2 for AGY_PROXY_RESPONSE_HEADER_TIMEOUT=%q, got %d (%s)", badEnv, code, errBuf.String())
		}
	}
	_ = os.Unsetenv("AGY_PROXY_RESPONSE_HEADER_TIMEOUT")
	for _, badEnv := range []string{"-10ms", "500us", "1500us"} {
		t.Setenv("AGY_PROXY_SSE_IDLE_TIMEOUT", badEnv)
		errBuf.Reset()
		if code := runMain([]string{"agy-proxy", "serve", "--listen", "127.0.0.1:0"}, &out, &errBuf); code != 2 {
			t.Fatalf("expected exit 2 for AGY_PROXY_SSE_IDLE_TIMEOUT=%q, got %d (%s)", badEnv, code, errBuf.String())
		}
	}
	errBuf.Reset()
	if code := runMain([]string{"agy-proxy", "-p", "ping"}, &out, &errBuf); code != 2 {
		t.Fatalf("expected exit 2 for exec with AGY_PROXY_SSE_IDLE_TIMEOUT=1500us, got %d (%s)", code, errBuf.String())
	}
	_ = os.Unsetenv("AGY_PROXY_SSE_IDLE_TIMEOUT")

	// Without AGY_PROXY_* timeout env vars, wrapper reuses the running daemon.
	if code, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "-p", "ping"}, &out, &errBuf)
	}); code != 0 {
		t.Fatalf("daemon reuse without timeout env failed (%d): %s", code, errBuf.String())
	}
	if daemon.Stats().RequestsTotal == 0 {
		t.Fatal("expected wrapper to reuse daemon when timeout env vars are unset")
	}

	// Matching AGY_PROXY_RESPONSE_HEADER_TIMEOUT and AGY_PROXY_SSE_IDLE_TIMEOUT reuse the daemon.
	prevReqs := daemon.Stats().RequestsTotal
	t.Setenv("AGY_PROXY_RESPONSE_HEADER_TIMEOUT", "120ms")
	t.Setenv("AGY_PROXY_SSE_IDLE_TIMEOUT", "250ms")
	if code, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "-p", "ping"}, &out, &errBuf)
	}); code != 0 {
		t.Fatalf("matching timeout env exec failed (%d): %s", code, errBuf.String())
	}
	if daemon.Stats().RequestsTotal <= prevReqs {
		t.Fatal("expected matching timeout env vars to reuse daemon")
	}

	// Mismatched AGY_PROXY_RESPONSE_HEADER_TIMEOUT bypasses daemon.
	prevReqs = daemon.Stats().RequestsTotal
	t.Setenv("AGY_PROXY_RESPONSE_HEADER_TIMEOUT", "90ms")
	if code, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "-p", "ping"}, &out, &errBuf)
	}); code != 0 {
		t.Fatalf("mismatched header timeout env exec failed (%d): %s", code, errBuf.String())
	}
	if daemon.Stats().RequestsTotal != prevReqs {
		t.Fatal("expected mismatched AGY_PROXY_RESPONSE_HEADER_TIMEOUT to bypass daemon")
	}

	// Mismatched AGY_PROXY_SSE_IDLE_TIMEOUT bypasses daemon.
	prevReqs = daemon.Stats().RequestsTotal
	t.Setenv("AGY_PROXY_RESPONSE_HEADER_TIMEOUT", "120ms")
	t.Setenv("AGY_PROXY_SSE_IDLE_TIMEOUT", "500ms")
	if code, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "-p", "ping"}, &out, &errBuf)
	}); code != 0 {
		t.Fatalf("mismatched sse idle timeout env exec failed (%d): %s", code, errBuf.String())
	}
	if daemon.Stats().RequestsTotal != prevReqs {
		t.Fatal("expected mismatched AGY_PROXY_SSE_IDLE_TIMEOUT to bypass daemon")
	}
}

func TestDaemonTrimVideoAndTurnBudgetReuse(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte("OK"))
	}))
	t.Cleanup(upstream.Close)

	daemon, _ := startTestDaemonWithFakeAgy(t, upstream.URL, func(cfg *proxy.Config) {
		cfg.OffloadMedia = true
		cfg.OffloadTurnBudget = 8 << 20
		cfg.TrimVideo = true
	})

	var out, errBuf bytes.Buffer
	if code := runMain([]string{"agy-proxy", "status", "--addr", daemon.Addr()}, &out, &errBuf); code != 0 {
		t.Fatalf("status failed: %s", errBuf.String())
	}
	if !strings.Contains(out.String(), "trim_video=true") || !strings.Contains(out.String(), "Video Trimmed:") {
		t.Fatalf("expected trim_video and Video Trimmed in status output, got:\n%s", out.String())
	}

	// Matching env vars reuse daemon.
	prevReqs := daemon.Stats().RequestsTotal
	t.Setenv("AGY_PROXY_OFFLOAD_MEDIA", "true")
	t.Setenv("AGY_PROXY_OFFLOAD_TURN_BUDGET", "8388608")
	t.Setenv("AGY_PROXY_TRIM_VIDEO", "true")
	if code, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "-p", "ping"}, &out, &errBuf)
	}); code != 0 {
		t.Fatalf("matching media governance env exec failed (%d): %s", code, errBuf.String())
	}
	if daemon.Stats().RequestsTotal <= prevReqs {
		t.Fatal("expected matching AGY_PROXY_TRIM_VIDEO and AGY_PROXY_OFFLOAD_TURN_BUDGET to reuse daemon")
	}

	// Mismatched AGY_PROXY_TRIM_VIDEO bypasses daemon.
	prevReqs = daemon.Stats().RequestsTotal
	t.Setenv("AGY_PROXY_TRIM_VIDEO", "false")
	if code, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "-p", "ping"}, &out, &errBuf)
	}); code != 0 {
		t.Fatalf("mismatched trim_video env exec failed (%d): %s", code, errBuf.String())
	}
	if daemon.Stats().RequestsTotal != prevReqs {
		t.Fatal("expected mismatched AGY_PROXY_TRIM_VIDEO to bypass daemon")
	}

	// Mismatched AGY_PROXY_OFFLOAD_TURN_BUDGET bypasses daemon.
	t.Setenv("AGY_PROXY_TRIM_VIDEO", "true")
	t.Setenv("AGY_PROXY_OFFLOAD_TURN_BUDGET", "16777216")
	prevReqs = daemon.Stats().RequestsTotal
	if code, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "-p", "ping"}, &out, &errBuf)
	}); code != 0 {
		t.Fatalf("mismatched turn_budget env exec failed (%d): %s", code, errBuf.String())
	}
	if daemon.Stats().RequestsTotal != prevReqs {
		t.Fatal("expected mismatched AGY_PROXY_OFFLOAD_TURN_BUDGET to bypass daemon")
	}

	// Negative AGY_PROXY_OFFLOAD_TURN_BUDGET clamps to 0 and reuses a daemon with OffloadTurnBudget=0.
	zeroBudgetDaemon, _ := startTestDaemonWithFakeAgy(t, upstream.URL, func(cfg *proxy.Config) {
		cfg.OffloadMedia = true
		cfg.OffloadTurnBudget = 0
		cfg.TrimVideo = true
	})
	t.Setenv("AGY_PROXY_OFFLOAD_TURN_BUDGET", "-1")
	if code, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "-p", "ping"}, &out, &errBuf)
	}); code != 0 {
		t.Fatalf("clamped negative turn_budget env exec failed (%d): %s", code, errBuf.String())
	}
	if zeroBudgetDaemon.Stats().RequestsTotal == 0 {
		t.Fatal("expected negative AGY_PROXY_OFFLOAD_TURN_BUDGET to clamp to 0 and reuse zero-budget daemon")
	}
}

func TestDaemonDedupToolsReuseAndStatus(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte("OK"))
	}))
	t.Cleanup(upstream.Close)

	daemon, _ := startTestDaemonWithFakeAgy(t, upstream.URL, func(cfg *proxy.Config) {
		cfg.DedupTools = true
	})

	var out, errBuf bytes.Buffer
	if code := runMain([]string{"agy-proxy", "status", "--addr", daemon.Addr()}, &out, &errBuf); code != 0 {
		t.Fatalf("status failed: %s", errBuf.String())
	}
	if !strings.Contains(out.String(), "dedup_tools=true") || !strings.Contains(out.String(), "Tools Superseded:") {
		t.Fatalf("expected dedup_tools=true and Tools Superseded in status output, got:\n%s", out.String())
	}

	prevReqs := daemon.Stats().RequestsTotal
	t.Setenv("AGY_PROXY_DEDUP_TOOLS", "true")
	if code, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "-p", "ping"}, &out, &errBuf)
	}); code != 0 {
		t.Fatalf("matching dedup_tools env exec failed (%d): %s", code, errBuf.String())
	}
	if daemon.Stats().RequestsTotal <= prevReqs {
		t.Fatal("expected matching AGY_PROXY_DEDUP_TOOLS to reuse daemon")
	}

	prevReqs = daemon.Stats().RequestsTotal
	t.Setenv("AGY_PROXY_DEDUP_TOOLS", "false")
	if code, _ := captureChildStdout(t, func() int {
		return runMain([]string{"agy-proxy", "-p", "ping"}, &out, &errBuf)
	}); code != 0 {
		t.Fatalf("mismatched dedup_tools env exec failed (%d): %s", code, errBuf.String())
	}
	if daemon.Stats().RequestsTotal != prevReqs {
		t.Fatal("expected mismatched AGY_PROXY_DEDUP_TOOLS to bypass daemon")
	}
}
