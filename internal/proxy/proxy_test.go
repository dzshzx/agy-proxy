package proxy_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dzshzx/agy-proxy/internal/proxy"
)

func startTestProxy(t *testing.T, modify func(*proxy.Config), upstreamURL string) *proxy.Server {
	t.Helper()
	return startTestProxyWithLogger(t, modify, upstreamURL, nil)
}

func startTestProxyWithLogger(t *testing.T, modify func(*proxy.Config), upstreamURL string, logger *log.Logger) *proxy.Server {
	t.Helper()
	cfg := proxy.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	if upstreamURL != "" {
		u, err := proxy.ParseUpstreamURL(upstreamURL)
		if err != nil {
			t.Fatal(err)
		}
		cfg.UpstreamURL = u
	}
	cfg.UpstreamProxyURL = nil
	if modify != nil {
		modify(&cfg)
	}
	srv, err := proxy.Start(cfg, logger)
	if err != nil {
		t.Fatalf("proxy.Start: %v", err)
	}
	t.Cleanup(srv.Close)
	return srv
}

func TestStreamingAndShortGzipCompression(t *testing.T) {
	var gotEnc, gotPath, gotQuery, gotAuth string
	var gotContentLen int64
	var gotDecoded []byte

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEnc = r.Header.Get("Content-Encoding")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		gotContentLen = r.ContentLength

		reader := io.Reader(r.Body)
		if gotEnc == "gzip" {
			gr, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, "bad gzip: "+err.Error(), http.StatusBadRequest)
				return
			}
			defer gr.Close()
			reader = gr
		}
		var err error
		gotDecoded, err = io.ReadAll(reader)
		if err != nil {
			http.Error(w, "read err", http.StatusBadRequest)
			return
		}
		w.Header().Set("X-Upstream-Reply", "ok")
		_, _ = w.Write([]byte("DONE"))
	}))
	defer upstream.Close()

	srv := startTestProxy(t, nil, upstream.URL)

	t.Run("MediumBody_ExactContentLengthCompressed", func(t *testing.T) {
		payload := strings.Repeat(`{"role":"user","parts":[{"text":"hello world "}]}`, 120) // ~6 KiB (<= 32 KiB probe)
		req, _ := http.NewRequest(http.MethodPost, srv.URL()+"/v1internal:streamGenerateContent?alt=sse", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Expect", "100-continue")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusOK || string(body) != "DONE" {
			t.Fatalf("status=%d body=%q", resp.StatusCode, string(body))
		}
		if gotEnc != "gzip" {
			t.Fatalf("expected Content-Encoding=gzip, got %q", gotEnc)
		}
		if gotContentLen <= 0 || gotContentLen >= int64(len(payload)) {
			t.Fatalf("expected exact compressed ContentLength in (0, %d), got %d", len(payload), gotContentLen)
		}
		if string(gotDecoded) != payload {
			t.Fatalf("decoded length=%d want=%d", len(gotDecoded), len(payload))
		}
		if gotPath != "/v1internal:streamGenerateContent" || gotQuery != "alt=sse" || gotAuth != "Bearer test-token" {
			t.Fatalf("metadata mismatch: path=%q query=%q auth=%q", gotPath, gotQuery, gotAuth)
		}
	})

	t.Run("LargeBody_TrueStreamingChunkedGzip", func(t *testing.T) {
		// > 32 KiB triggers constant-memory streaming (ContentLength = -1 -> chunked / H2 DATA frames).
		payload := strings.Repeat(`{"role":"model","parts":[{"text":"streaming chunk data block "}]}`, 4000) // ~260 KiB
		req, _ := http.NewRequest(http.MethodPost, srv.URL()+"/v1internal:streamGenerateContent?alt=sse", strings.NewReader(payload))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status=%d", resp.StatusCode)
		}
		if gotEnc != "gzip" {
			t.Fatalf("expected Content-Encoding=gzip, got %q", gotEnc)
		}
		if gotContentLen != -1 {
			t.Fatalf("expected streaming ContentLength=-1, got %d", gotContentLen)
		}
		if string(gotDecoded) != payload {
			t.Fatalf("decoded mismatch: len=%d want=%d", len(gotDecoded), len(payload))
		}
	})

	t.Run("SmallAndHighEntropyAndPreEncodedPassthrough", func(t *testing.T) {
		// 1. Small body (< 1024 B)
		small := `{"ping":true}`
		resp, err := http.Post(srv.URL()+"/v1internal:loadCodeAssist", "application/json", strings.NewReader(small))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if gotEnc != "" || string(gotDecoded) != small {
			t.Fatalf("small body should not be compressed: enc=%q", gotEnc)
		}

		// 2. High-entropy incompressible short body (<= 32 KiB)
		randomBytes := make([]byte, 8192)
		_, _ = rand.Read(randomBytes)
		resp, err = http.Post(srv.URL()+"/v1internal:raw", "application/octet-stream", bytes.NewReader(randomBytes))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if gotEnc != "" || !bytes.Equal(gotDecoded, randomBytes) {
			t.Fatalf("incompressible short body should bypass gzip: enc=%q", gotEnc)
		}

		// 3. Pre-encoded body (e.g. Content-Encoding: br)
		preReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"/v1internal:pre", strings.NewReader(strings.Repeat("x", 4096)))
		preReq.Header.Set("Content-Encoding", "br")
		resp, err = http.DefaultClient.Do(preReq)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if gotEnc != "br" {
			t.Fatalf("expected pre-encoded br untouched, got %q", gotEnc)
		}
	})

	st := srv.Stats()
	if st.RequestsCompressed < 2 || st.SavedGzipBytes == 0 {
		t.Fatalf("expected positive compression stats, got %+v", st)
	}
}

func TestSSEImmediateFlushAndClientCancelPropagation(t *testing.T) {
	chunk1Sent := make(chan struct{})
	releaseChunk2 := make(chan struct{})
	upstreamCanceled := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: first-token\n\n"))
		if fl != nil {
			fl.Flush()
		}
		close(chunk1Sent)

		select {
		case <-releaseChunk2:
			_, _ = w.Write([]byte("data: second-token\n\n"))
			if fl != nil {
				fl.Flush()
			}
		case <-r.Context().Done():
			close(upstreamCanceled)
		}
	}))
	defer upstream.Close()

	srv := startTestProxy(t, nil, upstream.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL()+"/v1internal:streamGenerateContent?alt=sse",
		strings.NewReader(strings.Repeat("a", 2048)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	<-chunk1Sent
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "data: first-token" {
		t.Fatalf("SSE chunk 1 did not flush immediately: line=%q err=%v", line, err)
	}

	// Cancel downstream client mid-stream and ensure upstream request context cancels promptly.
	cancel()
	select {
	case <-upstreamCanceled:
	case <-time.After(3 * time.Second):
		close(releaseChunk2)
		t.Fatal("upstream SSE context was not canceled after client disconnect")
	}
}

func TestHTTP415RemembersUnsupportedPath(t *testing.T) {
	var seenEncodings []string
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enc := r.Header.Get("Content-Encoding")
		mu.Lock()
		seenEncodings = append(seenEncodings, enc)
		mu.Unlock()
		_, _ = io.ReadAll(r.Body)
		if enc == "gzip" {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	srv := startTestProxy(t, nil, upstream.URL)
	body := strings.Repeat("test-payload-", 300)

	resp1, err := http.Post(srv.URL()+"/v1internal:legacyNoGzip", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("first call status=%d", resp1.StatusCode)
	}

	resp2, err := http.Post(srv.URL()+"/v1internal:legacyNoGzip", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second call should bypass gzip and succeed, got %d", resp2.StatusCode)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenEncodings) != 2 || seenEncodings[0] != "gzip" || seenEncodings[1] != "" {
		t.Fatalf("unexpected encodings sequence: %v", seenEncodings)
	}
}

func startTCPEchoServer(t *testing.T) string {
	t.Helper()
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = echoLn.Close() })
	go func() {
		for {
			c, aerr := echoLn.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	return echoLn.Addr().String()
}

func dialConnectTunnel(t *testing.T, proxyAddr, targetAddr string) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	c, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", targetAddr, targetAddr)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = c.Close()
		t.Fatalf("CONNECT %s response err: %v", targetAddr, err)
	}
	return c, br, resp
}

func TestConnectTelemetryBlockAndChainedProxyTunnel(t *testing.T) {
	echoAddr := startTCPEchoServer(t)

	// Ambient upstream HTTP CONNECT proxy requiring Basic Auth
	var upstreamProxyAuthSeen atomic.Bool
	ambientProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret"))
		if r.Header.Get("Proxy-Authorization") == wantAuth {
			upstreamProxyAuthSeen.Store(true)
		} else {
			http.Error(w, "proxy auth required", http.StatusProxyAuthRequired)
			return
		}
		targetConn, derr := net.Dial("tcp", r.Host)
		if derr != nil {
			http.Error(w, "dial", http.StatusBadGateway)
			return
		}
		hj, _ := w.(http.Hijacker)
		cliConn, _, _ := hj.Hijack()
		_, _ = cliConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		go func() {
			_, _ = io.Copy(targetConn, cliConn)
			_ = targetConn.Close()
		}()
		_, _ = io.Copy(cliConn, targetConn)
		_ = cliConn.Close()
	}))
	defer ambientProxy.Close()

	ambURL, _ := url.Parse(ambientProxy.URL)
	ambURL.User = url.UserPassword("alice", "secret")

	srv := startTestProxy(t, func(c *proxy.Config) {
		c.UpstreamProxyURL = ambURL
		c.BlockTelemetry = true
	}, "http://127.0.0.1:1")

	// 1. Telemetry host CONNECT play.googleapis.com:443 must immediately get 403 Forbidden.
	c1, _, resp1 := dialConnectTunnel(t, srv.Addr(), "play.googleapis.com:443")
	_ = resp1.Body.Close()
	_ = c1.Close()
	if resp1.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for play.googleapis.com, got %d", resp1.StatusCode)
	}

	// 1b. Self-referential CONNECT to srv.Addr() must get 508 Loop Detected.
	cLoop, _, respLoop := dialConnectTunnel(t, srv.Addr(), srv.Addr())
	_ = respLoop.Body.Close()
	_ = cLoop.Close()
	if respLoop.StatusCode != http.StatusLoopDetected {
		t.Fatalf("expected 508 Loop Detected for self CONNECT, got %d", respLoop.StatusCode)
	}

	// 2. Non-telemetry host tunnels seamlessly through the authenticated ambient proxy.
	c2, br2, resp2 := dialConnectTunnel(t, srv.Addr(), echoAddr)
	defer c2.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 tunnel established, got %d", resp2.StatusCode)
	}
	msg := "hello-through-chained-connect\n"
	if _, err := c2.Write([]byte(msg)); err != nil {
		t.Fatal(err)
	}
	echoed, err := br2.ReadString('\n')
	if err != nil || echoed != msg {
		t.Fatalf("tunnel echo mismatch: got %q err=%v", echoed, err)
	}
	if !upstreamProxyAuthSeen.Load() {
		t.Fatal("ambient upstream proxy did not receive Basic Proxy-Authorization")
	}

	// 3. Status endpoint redacts proxy password and reports blocked telemetry count.
	stResp, err := http.Get(srv.URL() + proxy.StatusPath)
	if err != nil {
		t.Fatal(err)
	}
	rawSt, _ := io.ReadAll(stResp.Body)
	_ = stResp.Body.Close()
	if strings.Contains(string(rawSt), "secret") {
		t.Fatalf("status endpoint leaked proxy password: %s", string(rawSt))
	}
	var snap proxy.Snapshot
	_ = json.Unmarshal(rawSt, &snap)
	if snap.TelemetryBlockedCount != 1 || snap.ConnectTunnelsTotal != 1 {
		t.Fatalf("unexpected tunnel metrics: %+v", snap)
	}
}

func TestSOCKS5UpstreamTunnel(t *testing.T) {
	echoAddr := startTCPEchoServer(t)

	// Minimal in-test SOCKS5 server (no-auth)
	socksLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer socksLn.Close()
	go func() {
		for {
			sc, aerr := socksLn.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var greet [3]byte
				if _, rerr := io.ReadFull(c, greet[:]); rerr != nil {
					return
				}
				_, _ = c.Write([]byte{0x05, 0x00})
				var hdr [4]byte
				if _, rerr := io.ReadFull(c, hdr[:]); rerr != nil {
					return
				}
				var ip [4]byte
				var portBytes [2]byte
				_, _ = io.ReadFull(c, ip[:])
				_, _ = io.ReadFull(c, portBytes[:])
				port := int(portBytes[0])<<8 | int(portBytes[1])
				target, derr := net.Dial("tcp", net.JoinHostPort(net.IP(ip[:]).String(), strconv.Itoa(port)))
				if derr != nil {
					return
				}
				defer target.Close()
				_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				go func() { _, _ = io.Copy(target, c); _ = target.Close() }()
				_, _ = io.Copy(c, target)
			}(sc)
		}
	}()

	socksURL, _ := url.Parse("socks5://" + socksLn.Addr().String())
	srv := startTestProxy(t, func(c *proxy.Config) {
		c.UpstreamProxyURL = socksURL
	}, "http://127.0.0.1:1")

	cli, br, resp := dialConnectTunnel(t, srv.Addr(), echoAddr)
	defer cli.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SOCKS5 tunnel failed: %d", resp.StatusCode)
	}
	_, _ = cli.Write([]byte("socks5-ok\n"))
	got, err := br.ReadString('\n')
	if err != nil || got != "socks5-ok\n" {
		t.Fatalf("SOCKS5 echo mismatch: %q %v", got, err)
	}
}

func TestConcurrentPoolReuseAndEarlyReject(t *testing.T) {
	var callIdx atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callIdx.Add(1)
		// Every 3rd request rejects early without draining the 512 KiB compressed stream,
		// exercising concurrent Read/Close synchronization in gzipStreamReader.
		if n%3 == 0 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		gr, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		decoded, err := io.ReadAll(gr)
		_ = gr.Close()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, "len=%d", len(decoded))
	}))
	defer upstream.Close()

	srv := startTestProxy(t, func(c *proxy.Config) {
		c.GzipLevel = 1
		c.LogRequests = true
	}, upstream.URL)

	payload := bytes.Repeat([]byte(`{"turn":"concurrent-pool-stress-test"}`), 15000) // ~570 KiB
	var wg sync.WaitGroup
	errCh := make(chan error, 24)

	for range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(srv.URL()+"/v1internal:streamGenerateContent", "application/json", bytes.NewReader(payload))
			if err != nil {
				errCh <- err
				return
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusTooManyRequests {
				errCh <- fmt.Errorf("unexpected status %d: %s", resp.StatusCode, string(body))
				return
			}
			if resp.StatusCode == http.StatusOK && string(body) != fmt.Sprintf("len=%d", len(payload)) {
				errCh <- errors.New("corrupted decompressed payload under concurrency: " + string(body))
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestConfigSelfLoopGuardAndMergeNoProxy(t *testing.T) {
	got := proxy.MergeNoProxy("10.0.0.1, localhost ", "corp.internal,127.0.0.1", "extra.local")
	for _, want := range []string{"10.0.0.1", "localhost", "corp.internal", "127.0.0.1", "::1", "extra.local"} {
		if !strings.Contains(got, want) {
			t.Fatalf("MergeNoProxy(%q) missing %q", got, want)
		}
	}

	cfg := proxy.DefaultConfig()
	selfProxy, _ := proxy.ParseProxyURL("http://localhost:18320")
	cfg.UpstreamProxyURL = selfProxy
	if err := cfg.Validate("127.0.0.1:18320"); err != nil {
		t.Fatal(err)
	}
	if cfg.UpstreamProxyURL != nil {
		t.Fatalf("expected self-referential loopback proxy to be cleared, got %v", cfg.UpstreamProxyURL)
	}

	for raw, want := range map[string]string{
		":18320":                    "http://127.0.0.1:18320",
		"0.0.0.0:18320":             "http://127.0.0.1:18320",
		"[::]:18320":                "http://[::1]:18320",
		"http://0.0.0.0:18320/":     "http://127.0.0.1:18320",
		"http://127.0.0.1:18320///": "http://127.0.0.1:18320",
	} {
		norm, err := proxy.NormalizeClientDialURL(raw)
		if err != nil || norm != want {
			t.Fatalf("NormalizeClientDialURL(%q) = (%q, %v), want %q", raw, norm, err, want)
		}
	}
}

func TestEmptyBodyFramingAndUpstreamBrokenSSEAbort(t *testing.T) {
	var seenLen int64
	var seenChunked bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/broken-sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				_, _ = w.Write([]byte("data: partial-chunk\n\n"))
				fl.Flush()
			}
			// Abruptly close raw TCP socket mid-chunked response to trigger non-EOF read error.
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, _ := hj.Hijack()
				if conn != nil {
					_ = conn.Close()
				}
			}
			return
		}
		seenLen = r.ContentLength
		seenChunked = len(r.TransferEncoding) > 0
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	srv := startTestProxy(t, func(c *proxy.Config) { c.LogRequests = true }, upstream.URL)

	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
		req, _ := http.NewRequest(method, srv.URL()+"/v1internal:empty", http.NoBody)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s empty request err: %v", method, err)
		}
		_ = resp.Body.Close()
		if seenLen != 0 || seenChunked {
			t.Fatalf("%s empty body framing corrupted: ContentLength=%d chunked=%v", method, seenLen, seenChunked)
		}
	}

	// Verify mid-stream upstream disconnect aborts downstream response rather than sending clean EOF.
	resp, err := http.Get(srv.URL() + "/broken-sse")
	if err != nil {
		t.Fatalf("broken-sse initial GET err: %v", err)
	}
	_, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr == nil {
		t.Fatal("expected downstream client to observe mid-stream read error, got clean nil EOF")
	}
}

func TestForwardHTTPAuthSOCKS5AndCloseAbortsActiveTunnel(t *testing.T) {
	// 1. Plain HTTP forward proxy request & telemetry host block
	plainTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("PLAIN_FORWARD_OK"))
	}))
	defer plainTarget.Close()

	srv := startTestProxy(t, nil, "http://127.0.0.1:1")
	proxyURL, _ := url.Parse(srv.URL())
	fwdClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	respOk, err := fwdClient.Get(plainTarget.URL + "/hello")
	if err != nil {
		t.Fatal(err)
	}
	bOk, _ := io.ReadAll(respOk.Body)
	_ = respOk.Body.Close()
	if string(bOk) != "PLAIN_FORWARD_OK" {
		t.Fatalf("plain forward body=%q", string(bOk))
	}

	respBlocked, err := fwdClient.Post("http://play.googleapis.com/log", "application/octet-stream", strings.NewReader("telemetry"))
	if err != nil {
		t.Fatal(err)
	}
	_ = respBlocked.Body.Close()
	if respBlocked.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for plain HTTP play.googleapis.com, got %d", respBlocked.StatusCode)
	}

	// 2. SOCKS5 username/password auth (method 0x02) + Server.Close() immediately aborting active tunnel
	holdLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer holdLn.Close()
	go func() {
		for {
			c, aerr := holdLn.Accept()
			if aerr != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
		}
	}()

	socksAuthLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer socksAuthLn.Close()
	go func() {
		for {
			sc, aerr := socksAuthLn.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var greet [4]byte
				if _, rerr := io.ReadFull(c, greet[:]); rerr != nil {
					return
				}
				_, _ = c.Write([]byte{0x05, 0x02}) // require user/pass
				var verAndULen [2]byte
				if _, rerr := io.ReadFull(c, verAndULen[:]); rerr != nil {
					return
				}
				uBuf := make([]byte, verAndULen[1])
				_, _ = io.ReadFull(c, uBuf)
				var pLen [1]byte
				_, _ = io.ReadFull(c, pLen[:])
				pBuf := make([]byte, pLen[0])
				_, _ = io.ReadFull(c, pBuf)
				if string(uBuf) != "u1" || string(pBuf) != "p1" {
					_, _ = c.Write([]byte{0x01, 0x01})
					return
				}
				_, _ = c.Write([]byte{0x01, 0x00})

				var hdr [4]byte
				_, _ = io.ReadFull(c, hdr[:])
				var ip [4]byte
				var portBytes [2]byte
				_, _ = io.ReadFull(c, ip[:])
				_, _ = io.ReadFull(c, portBytes[:])
				port := int(portBytes[0])<<8 | int(portBytes[1])
				target, derr := net.Dial("tcp", net.JoinHostPort(net.IP(ip[:]).String(), strconv.Itoa(port)))
				if derr != nil {
					return
				}
				defer target.Close()
				_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				go func() { _, _ = io.Copy(target, c); _ = target.Close() }()
				_, _ = io.Copy(c, target)
			}(sc)
		}
	}()

	socksAuthURL, _ := url.Parse("socks5://u1:p1@" + socksAuthLn.Addr().String())
	srvCloseTest := startTestProxy(t, func(c *proxy.Config) {
		c.UpstreamProxyURL = socksAuthURL
	}, "http://127.0.0.1:1")

	cliConn, br, resp := dialConnectTunnel(t, srvCloseTest.Addr(), holdLn.Addr().String())
	defer cliConn.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated SOCKS5 tunnel status=%d", resp.StatusCode)
	}

	// Closing server must force-close active hijacked tunnel connections promptly.
	readDone := make(chan error, 1)
	go func() {
		_, rerr := br.ReadByte()
		readDone <- rerr
	}()
	srvCloseTest.Close()
	select {
	case <-readDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Server.Close() did not abort active CONNECT tunnel connection")
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestHTTP2DualStreamSSEIdleIsolation(t *testing.T) {
	streamAStarted := make(chan struct{})
	streamACanceled := make(chan struct{})
	var protoA, protoB atomic.Int32
	var remoteMu sync.Mutex
	var remoteA, remoteB string

	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		switch r.URL.Query().Get("stream") {
		case "A":
			protoA.Store(int32(r.ProtoMajor))
			remoteMu.Lock()
			remoteA = r.RemoteAddr
			remoteMu.Unlock()
			w.Header().Set("Content-Type", "TEXT/EVENT-STREAM; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: A-1\n\n"))
			fl.Flush()
			close(streamAStarted)
			select {
			case <-r.Context().Done():
				close(streamACanceled)
			case <-time.After(3 * time.Second):
			}
		case "B":
			protoB.Store(int32(r.ProtoMajor))
			remoteMu.Lock()
			remoteB = r.RemoteAddr
			remoteMu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			for i := 1; i <= 5; i++ {
				if i > 1 {
					select {
					case <-time.After(50 * time.Millisecond):
					case <-r.Context().Done():
						return
					}
				}
				_, _ = fmt.Fprintf(w, "data: B-%d\n\n", i)
				fl.Flush()
			}
		default:
			http.Error(w, "unknown stream", http.StatusBadRequest)
		}
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()

	var logBuf lockedBuffer
	srv := startTestProxyWithLogger(t, func(c *proxy.Config) {
		c.SSEIdleTimeout = 80 * time.Millisecond
	}, upstream.URL, log.New(&logBuf, "", 0))

	upstreamTransport := upstream.Client().Transport.(*http.Transport)
	srv.SetTransportTLSConfigForTest(upstreamTransport.TLSClientConfig.Clone())

	// Start stream A and wait for frame 1 so the HTTP/2 connection is established before stream B starts.
	reqA, _ := http.NewRequest(http.MethodPost, srv.URL()+"/v1internal:streamGenerateContent?stream=A", nil)
	reqA.Header.Set("Authorization", "Bearer secret-stream-token")
	respA, err := http.DefaultClient.Do(reqA)
	if err != nil {
		t.Fatalf("stream A GET err: %v", err)
	}
	defer respA.Body.Close()
	<-streamAStarted

	brA := bufio.NewReader(respA.Body)
	firstLineA, err := brA.ReadString('\n')
	if err != nil || strings.TrimSpace(firstLineA) != "data: A-1" {
		t.Fatalf("stream A frame 1 mismatch: line=%q err=%v", firstLineA, err)
	}

	var wg sync.WaitGroup
	var errA, errB error
	var bodyB []byte

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errA = io.ReadAll(brA)
	}()
	go func() {
		defer wg.Done()
		respB, doErr := http.Post(srv.URL()+"/v1internal:streamGenerateContent?stream=B", "application/json", nil)
		if doErr != nil {
			errB = doErr
			return
		}
		defer respB.Body.Close()
		bodyB, errB = io.ReadAll(respB.Body)
	}()
	wg.Wait()

	if protoA.Load() != 2 || protoB.Load() != 2 {
		t.Fatalf("expected HTTP/2 for both streams, got A=%d B=%d", protoA.Load(), protoB.Load())
	}
	remoteMu.Lock()
	rA, rB := remoteA, remoteB
	remoteMu.Unlock()
	if rA == "" || rA != rB {
		t.Fatalf("expected both streams on the same HTTP/2 connection, got A=%q B=%q", rA, rB)
	}
	if errA == nil {
		t.Fatal("expected stream A to fail after SSEIdleTimeout")
	}
	select {
	case <-streamACanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected upstream stream A context to be canceled after idle timeout")
	}
	if errB != nil {
		t.Fatalf("expected stream B to finish cleanly, got err=%v body=%q", errB, string(bodyB))
	}
	for i := 1; i <= 5; i++ {
		wantFrame := fmt.Sprintf("data: B-%d\n\n", i)
		if !strings.Contains(string(bodyB), wantFrame) {
			t.Fatalf("stream B missing frame %q; got %q", wantFrame, string(bodyB))
		}
	}

	st := srv.Stats()
	if st.SSEIdleTimeouts != 1 || st.SSEIdleTimeoutMs != 80 {
		t.Fatalf("unexpected SSE timeout stats: %+v", st)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "sse idle timeout") || strings.Contains(logs, "secret-stream-token") {
		t.Fatalf("unexpected SSE timeout log: %q", logs)
	}
}

func TestResponseHeaderTimeoutAndConfigValidation(t *testing.T) {
	for _, bad := range []time.Duration{-1 * time.Millisecond, 500 * time.Microsecond, 1500 * time.Microsecond} {
		negHdr := proxy.DefaultConfig()
		negHdr.ResponseHeaderTimeout = bad
		if err := negHdr.Validate(""); err == nil {
			t.Fatalf("expected ResponseHeaderTimeout=%s to fail Validate", bad)
		}
		negIdle := proxy.DefaultConfig()
		negIdle.SSEIdleTimeout = bad
		if err := negIdle.Validate(""); err == nil {
			t.Fatalf("expected SSEIdleTimeout=%s to fail Validate", bad)
		}
	}
	zeroCfg := proxy.DefaultConfig()
	if zeroCfg.ResponseHeaderTimeout != 0 || zeroCfg.SSEIdleTimeout != 0 {
		t.Fatalf("expected default timeouts to be 0, got hdr=%s idle=%s", zeroCfg.ResponseHeaderTimeout, zeroCfg.SSEIdleTimeout)
	}
	for _, good := range []time.Duration{0, 1 * time.Millisecond, 120 * time.Second} {
		cfg := proxy.DefaultConfig()
		cfg.ResponseHeaderTimeout = good
		cfg.SSEIdleTimeout = good
		if err := cfg.Validate(""); err != nil {
			t.Fatalf("expected timeout=%s to be valid: %v", good, err)
		}
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(250 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("too-late"))
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()

	var logBuf lockedBuffer
	srv := startTestProxyWithLogger(t, func(c *proxy.Config) {
		c.ResponseHeaderTimeout = 60 * time.Millisecond
	}, upstream.URL, log.New(&logBuf, "", 0))

	req, _ := http.NewRequest(http.MethodPost, srv.URL()+"/v1internal:generateContent", strings.NewReader(`{"ping":true}`))
	req.Header.Set("Authorization", "Bearer secret-header-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway, got %d", resp.StatusCode)
	}
	st := srv.Stats()
	if st.ResponseHeaderTimeouts != 1 || st.ResponseHeaderTimeoutMs != 60 {
		t.Fatalf("unexpected header timeout stats: %+v", st)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "upstream response header timeout") || strings.Contains(logs, "secret-header-token") {
		t.Fatalf("unexpected header timeout log: %q", logs)
	}
}

func TestSSEClientCancelNotCountedAsIdleTimeout(t *testing.T) {
	chunk1Sent := make(chan struct{})
	upstreamCanceled := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: first\n\n"))
		if fl != nil {
			fl.Flush()
		}
		close(chunk1Sent)
		select {
		case <-r.Context().Done():
			close(upstreamCanceled)
		case <-time.After(3 * time.Second):
		}
	}))
	defer upstream.Close()

	srv := startTestProxy(t, func(c *proxy.Config) {
		c.SSEIdleTimeout = 150 * time.Millisecond
	}, upstream.URL)

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL()+"/v1internal:streamGenerateContent?alt=sse", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	<-chunk1Sent
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "data: first" {
		_ = resp.Body.Close()
		cancel()
		t.Fatalf("chunk 1 read failed: line=%q err=%v", line, err)
	}

	cancel()
	_ = resp.Body.Close()
	select {
	case <-upstreamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream was not canceled after client cancel")
	}

	time.Sleep(200 * time.Millisecond)
	if st := srv.Stats(); st.SSEIdleTimeouts != 0 {
		t.Fatalf("client cancel must not increment SSEIdleTimeouts, got %+v", st)
	}
}

func TestNonSSEPathNotKilledBySSEIdleTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-time.After(150 * time.Millisecond):
			_, _ = w.Write([]byte(`{"ok":true}`))
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()

	srv := startTestProxy(t, func(c *proxy.Config) {
		c.SSEIdleTimeout = 60 * time.Millisecond
	}, upstream.URL)

	resp, err := http.Get(srv.URL() + "/v1internal:fetchSomething")
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil || resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("non-SSE response interrupted: status=%d body=%q err=%v", resp.StatusCode, string(body), readErr)
	}
	if st := srv.Stats(); st.SSEIdleTimeouts != 0 {
		t.Fatalf("non-SSE path should not trigger SSEIdleTimeout, got %+v", st)
	}
}

func TestNonHeaderTimeoutAndForwardProxyIsolation(t *testing.T) {
	// 1. Accept TCP connection but never respond to TLS ClientHello so TLSHandshakeTimeout (DialTimeout) fires.
	stallLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stallLn.Close()
	var connMu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		connMu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		connMu.Unlock()
	})
	go func() {
		for {
			c, aerr := stallLn.Accept()
			if aerr != nil {
				return
			}
			connMu.Lock()
			conns = append(conns, c)
			connMu.Unlock()
		}
	}()

	var logBuf lockedBuffer
	srv := startTestProxyWithLogger(t, func(c *proxy.Config) {
		c.DialTimeout = 50 * time.Millisecond
		c.ResponseHeaderTimeout = 500 * time.Millisecond
	}, "https://"+stallLn.Addr().String(), log.New(&logBuf, "", 0))

	resp, err := http.Get(srv.URL() + "/v1internal:generateContent")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway on TLS handshake timeout, got %d", resp.StatusCode)
	}
	if st := srv.Stats(); st.ResponseHeaderTimeouts != 0 {
		t.Fatalf("TLS handshake timeout must not increment ResponseHeaderTimeouts, got %+v", st)
	}
	if logs := logBuf.String(); strings.Contains(logs, "upstream response header timeout") {
		t.Fatalf("unexpected response header timeout log on TLS handshake timeout: %q", logs)
	}

	// 2. Forward HTTP requests must not inherit reverse-proxy ResponseHeaderTimeout.
	slowForward := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(120 * time.Millisecond)
		_, _ = w.Write([]byte("FORWARD_SLOW_OK"))
	}))
	defer slowForward.Close()

	fwdSrv := startTestProxy(t, func(c *proxy.Config) {
		c.ResponseHeaderTimeout = 50 * time.Millisecond
	}, "http://127.0.0.1:1")
	proxyURL, _ := url.Parse(fwdSrv.URL())
	fwdClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	fwdResp, err := fwdClient.Get(slowForward.URL + "/slow")
	if err != nil {
		t.Fatalf("forward request failed: %v", err)
	}
	fwdBody, _ := io.ReadAll(fwdResp.Body)
	_ = fwdResp.Body.Close()
	if fwdResp.StatusCode != http.StatusOK || string(fwdBody) != "FORWARD_SLOW_OK" {
		t.Fatalf("forward proxy should not apply ResponseHeaderTimeout: status=%d body=%q", fwdResp.StatusCode, string(fwdBody))
	}
}

type slowFlushWriter struct {
	*httptest.ResponseRecorder
	writeDelay time.Duration
	flushDelay time.Duration
}

func (sw *slowFlushWriter) Write(p []byte) (int, error) {
	if sw.writeDelay > 0 {
		time.Sleep(sw.writeDelay)
	}
	return sw.ResponseRecorder.Write(p)
}

func (sw *slowFlushWriter) Flush() {
	if sw.flushDelay > 0 {
		time.Sleep(sw.flushDelay)
	}
	sw.ResponseRecorder.Flush()
}

func TestSSEDownstreamBackpressureNotIdleTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		for i := 1; i <= 3; i++ {
			_, _ = fmt.Fprintf(w, "data: chunk-%d\n\n", i)
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	defer upstream.Close()

	var logBuf lockedBuffer
	srv := startTestProxyWithLogger(t, func(c *proxy.Config) {
		c.SSEIdleTimeout = 60 * time.Millisecond
	}, upstream.URL, log.New(&logBuf, "", 0))

	req := httptest.NewRequest(http.MethodPost, "/v1internal:streamGenerateContent?alt=sse", nil)
	sw := &slowFlushWriter{
		ResponseRecorder: httptest.NewRecorder(),
		writeDelay:       150 * time.Millisecond,
		flushDelay:       80 * time.Millisecond,
	}
	srv.ServeHTTP(sw, req)

	want := "data: chunk-1\n\ndata: chunk-2\n\ndata: chunk-3\n\n"
	if sw.Code != http.StatusOK || sw.Body.String() != want {
		t.Fatalf("slow downstream SSE corrupted: status=%d body=%q want=%q", sw.Code, sw.Body.String(), want)
	}
	if st := srv.Stats(); st.SSEIdleTimeouts != 0 {
		t.Fatalf("slow downstream backpressure must not trigger SSEIdleTimeouts, got %+v", st)
	}
	if logs := logBuf.String(); strings.Contains(logs, "sse idle timeout") {
		t.Fatalf("unexpected sse idle timeout log on slow downstream: %q", logs)
	}
}

func TestSSEUpstreamResetNotCountedAsIdleTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			_, _ = w.Write([]byte("data: partial\n\n"))
			fl.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, _ := hj.Hijack()
			if conn != nil {
				_ = conn.Close()
			}
		}
	}))
	defer upstream.Close()

	var logBuf lockedBuffer
	srv := startTestProxyWithLogger(t, func(c *proxy.Config) {
		c.SSEIdleTimeout = 150 * time.Millisecond
	}, upstream.URL, log.New(&logBuf, "", 0))

	resp, err := http.Post(srv.URL()+"/v1internal:streamGenerateContent?alt=sse", "application/json", nil)
	if err != nil {
		t.Fatalf("initial POST err: %v", err)
	}
	_, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr == nil {
		t.Fatal("expected read error on upstream reset, got nil")
	}
	if st := srv.Stats(); st.SSEIdleTimeouts != 0 {
		t.Fatalf("upstream reset must not increment SSEIdleTimeouts, got %+v", st)
	}
	if logs := logBuf.String(); strings.Contains(logs, "sse idle timeout") {
		t.Fatalf("unexpected sse idle timeout log on upstream reset: %q", logs)
	}
}

func TestSetTransportTLSConfigSyncsForwardTransport(t *testing.T) {
	tlsTarget := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("FORWARD_TLS_OK"))
	}))
	defer tlsTarget.Close()

	srv := startTestProxy(t, func(c *proxy.Config) {
		c.ResponseHeaderTimeout = 100 * time.Millisecond
	}, "http://127.0.0.1:1")

	tlsCfg := tlsTarget.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	srv.SetTransportTLSConfigForTest(tlsCfg)

	req1 := httptest.NewRequest(http.MethodGet, tlsTarget.URL+"/ok", nil)
	rec1 := httptest.NewRecorder()
	srv.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK || rec1.Body.String() != "FORWARD_TLS_OK" {
		t.Fatalf("expected forward TLS request to use synced TLS config: status=%d body=%q", rec1.Code, rec1.Body.String())
	}

	// Clearing TLS config must also propagate to forwardTransport so a fresh self-signed target fails verification.
	tlsTarget2 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("SHOULD_FAIL"))
	}))
	defer tlsTarget2.Close()
	srv.SetTransportTLSConfigForTest(nil)
	req2 := httptest.NewRequest(http.MethodGet, tlsTarget2.URL+"/fail", nil)
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 after clearing TLS config on forwardTransport, got %d", rec2.Code)
	}
}

func TestHTTP2PingKeepaliveConfig(t *testing.T) {
	for _, hdrTimeout := range []time.Duration{0, 100 * time.Millisecond} {
		srv := startTestProxy(t, func(c *proxy.Config) {
			c.ResponseHeaderTimeout = hdrTimeout
		}, "http://127.0.0.1:1")

		primary, forward := srv.HTTP2ConfigForTest()
		for _, tc := range []struct {
			name string
			cfg  http.HTTP2Config
		}{
			{"primary", primary},
			{"forward", forward},
		} {
			if tc.cfg.SendPingTimeout != 30*time.Second || tc.cfg.PingTimeout != 15*time.Second {
				t.Fatalf("hdrTimeout=%s %s HTTP2 config mismatch: sendPing=%s pingTimeout=%s",
					hdrTimeout, tc.name, tc.cfg.SendPingTimeout, tc.cfg.PingTimeout)
			}
		}
	}
}

type blackholeConn struct {
	net.Conn
	blackholed atomic.Bool
	closed     chan struct{}
	closeOnce  sync.Once
}

func newBlackholeConn(c net.Conn) *blackholeConn {
	return &blackholeConn{
		Conn:   c,
		closed: make(chan struct{}),
	}
}

func (b *blackholeConn) Read(p []byte) (int, error) {
	if b.blackholed.Load() {
		<-b.closed
		return 0, net.ErrClosed
	}
	n, err := b.Conn.Read(p)
	if b.blackholed.Load() {
		<-b.closed
		return 0, net.ErrClosed
	}
	return n, err
}

func (b *blackholeConn) Write(p []byte) (int, error) {
	if b.blackholed.Load() {
		// Silently drop outgoing bytes (like a dead NAT/middlebox) until the conn is closed.
		select {
		case <-b.closed:
			return 0, net.ErrClosed
		default:
			return len(p), nil
		}
	}
	return b.Conn.Write(p)
}

func (b *blackholeConn) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return b.Conn.Close()
}

func TestHTTP2PingEvictsBlackholedIdleConnection(t *testing.T) {
	var remoteMu sync.Mutex
	var remotes []string
	var protos []int

	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remoteMu.Lock()
		remotes = append(remotes, r.RemoteAddr)
		protos = append(protos, r.ProtoMajor)
		remoteMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()

	srv := startTestProxy(t, nil, upstream.URL)
	upstreamTransport := upstream.Client().Transport.(*http.Transport)
	srv.SetTransportTLSConfigForTest(upstreamTransport.TLSClientConfig.Clone())
	srv.SetHTTP2PingTimeoutsForTest(40*time.Millisecond, 60*time.Millisecond)

	var dialMu sync.Mutex
	var firstConn *blackholeConn
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	srv.SetTransportDialContextForTest(func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		dialMu.Lock()
		defer dialMu.Unlock()
		if firstConn == nil {
			firstConn = newBlackholeConn(c)
			return firstConn, nil
		}
		return c, nil
	})

	doReq := func() {
		t.Helper()
		resp, err := http.Get(srv.URL() + "/v1internal:fetchAvailableModels")
		if err != nil {
			t.Fatalf("proxy GET failed: %v", err)
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK || string(body) != "OK" {
			t.Fatalf("unexpected response: status=%d body=%q err=%v", resp.StatusCode, string(body), readErr)
		}
	}

	// Request 1 establishes the pooled HTTP/2 connection.
	doReq()
	dialMu.Lock()
	bc := firstConn
	dialMu.Unlock()
	if bc == nil {
		t.Fatal("expected first connection to be dialed")
	}

	// Simulate a silent middlebox drop without TCP FIN/RST; HTTP/2 PING health check must close it.
	bc.blackholed.Store(true)
	select {
	case <-bc.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("expected HTTP/2 PING health check to close blackholed idle connection")
	}

	// Request 2 must recover cleanly on a fresh HTTP/2 connection.
	doReq()

	remoteMu.Lock()
	defer remoteMu.Unlock()
	if len(protos) != 2 || protos[0] != 2 || protos[1] != 2 {
		t.Fatalf("expected two HTTP/2 requests, got protos=%v", protos)
	}
	if remotes[0] == "" || remotes[1] == "" || remotes[0] == remotes[1] {
		t.Fatalf("expected second request to use a new connection after PING eviction, got remotes=%v", remotes)
	}
}

func TestSetTransportTLSConfigPreservesHTTP2NextProtosWhenForwardCloned(t *testing.T) {
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream-Proto-Major", strconv.Itoa(r.ProtoMajor))
		w.WriteHeader(http.StatusOK)
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()

	srv := startTestProxy(t, func(cfg *proxy.Config) {
		cfg.ResponseHeaderTimeout = 5 * time.Second
	}, upstream.URL)
	clientTLS := upstream.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	clientTLS.NextProtos = nil
	srv.SetTransportTLSConfigForTest(clientTLS)

	resp, err := http.Get(srv.URL() + "/v1internal:streamGenerateContent")
	if err != nil {
		t.Fatalf("proxy request failed: %v", err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("X-Upstream-Proto-Major"); got != "2" {
		t.Fatalf("expected primary transport to retain HTTP/2 ALPN after SetTransportTLSConfigForTest, got proto major %q", got)
	}
}
