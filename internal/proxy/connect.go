package proxy

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func (s *Server) isBlockedTelemetryHost(hostPort string) bool {
	if !s.cfg.BlockTelemetry {
		return false
	}
	host := normalizeHostOnly(hostPort)
	if host == "" {
		return false
	}
	_, blocked := s.blockedHosts[host]
	return blocked
}

func normalizeHostOnly(hostPort string) string {
	h := strings.TrimSpace(hostPort)
	if splitHost, _, err := net.SplitHostPort(h); err == nil {
		h = splitHost
	}
	h = strings.Trim(h, "[]")
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	return h
}

func ensureHostPort(hostPort, defaultPort string) string {
	if _, _, err := net.SplitHostPort(hostPort); err == nil {
		return hostPort
	}
	return net.JoinHostPort(strings.Trim(hostPort, "[]"), defaultPort)
}

// handleConnect serves HTTP CONNECT tunnels when agy-proxy is configured as HTTPS_PROXY.
// Blocked telemetry hosts (play.googleapis.com) receive an immediate 403 Forbidden so
// Clearcut drops queued events as non-retryable without TLS MITM or 5-second exit hangs.
// All other hosts tunnel raw TCP bytes directly or via the ambient upstream proxy.
func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request) {
	targetAddr := ensureHostPort(cmp.Or(r.Host, r.URL.Host), "443")

	if SameLoopbackEndpoint(targetAddr, s.Addr()) {
		http.Error(w, "refusing self-referential CONNECT loop", http.StatusLoopDetected)
		return
	}

	if s.isBlockedTelemetryHost(targetAddr) {
		s.stats.telemetryBlocked.Add(1)
		http.Error(w, "blocked by agy-proxy telemetry filter", http.StatusForbidden)
		return
	}

	s.stats.connectTunnels.Add(1)

	upConn, upBuffered, err := s.dialTunnelUpstream(r.Context(), targetAddr)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		http.Error(w, "tunnel dial failed: "+err.Error(), http.StatusBadGateway)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upConn.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	cliConn, cliRW, err := hj.Hijack()
	if err != nil {
		_ = upConn.Close()
		return
	}

	if !s.registerTunnelPair(cliConn, upConn) {
		_ = cliConn.Close()
		_ = upConn.Close()
		return
	}
	defer func() {
		s.unregisterTunnelPair(cliConn, upConn)
		_ = cliConn.Close()
		_ = upConn.Close()
	}()

	if _, err := cliConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}

	if cliRW != nil && cliRW.Reader.Buffered() > 0 {
		pre := make([]byte, cliRW.Reader.Buffered())
		if n, _ := io.ReadFull(cliRW.Reader, pre); n > 0 {
			if _, err := upConn.Write(pre[:n]); err != nil {
				return
			}
		}
	}
	if len(upBuffered) > 0 {
		if _, err := cliConn.Write(upBuffered); err != nil {
			return
		}
	}

	pipeHalf := func(dst, src net.Conn) {
		bp := GetCopyBuf()
		_, _ = io.CopyBuffer(dst, src, *bp)
		PutCopyBuf(bp)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		} else {
			_ = dst.Close()
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		pipeHalf(upConn, cliConn)
	}()
	pipeHalf(cliConn, upConn)
	<-done
}

func (s *Server) dialTunnelUpstream(ctx context.Context, targetAddr string) (net.Conn, []byte, error) {
	dialCtx, cancel := context.WithTimeout(ctx, s.cfg.DialTimeout)
	defer cancel()

	dialer := &net.Dialer{
		Timeout:   s.cfg.DialTimeout,
		KeepAlive: 30 * time.Second,
	}

	up := s.cfg.UpstreamProxyURL
	if up == nil {
		c, err := dialer.DialContext(dialCtx, "tcp", targetAddr)
		return c, nil, err
	}

	switch strings.ToLower(up.Scheme) {
	case "http", "https":
		return dialViaHTTPConnectProxy(dialCtx, dialer, up, targetAddr)
	case "socks5", "socks5h":
		c, err := dialViaSOCKS5Proxy(dialCtx, dialer, up, targetAddr)
		return c, nil, err
	default:
		return nil, nil, fmt.Errorf("unsupported upstream proxy scheme %q", up.Scheme)
	}
}

func dialViaHTTPConnectProxy(ctx context.Context, dialer *net.Dialer, proxyURL *url.URL, targetAddr string) (net.Conn, []byte, error) {
	defaultPort := "80"
	if strings.EqualFold(proxyURL.Scheme, "https") {
		defaultPort = "443"
	}
	proxyAddr := ensureHostPort(proxyURL.Host, defaultPort)

	rawConn, err := dialer.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, nil, err
	}

	conn := rawConn
	keepConn := false
	defer func() {
		if !keepConn {
			_ = conn.Close()
		}
	}()

	if strings.EqualFold(proxyURL.Scheme, "https") {
		tlsConn := tls.Client(rawConn, &tls.Config{
			ServerName: normalizeHostOnly(proxyURL.Host),
			MinVersion: tls.VersionTLS12,
		})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return nil, nil, err
		}
		conn = tlsConn
	}

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	var reqBuf strings.Builder
	fmt.Fprintf(&reqBuf, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", targetAddr, targetAddr)
	if proxyURL.User != nil {
		pw, _ := proxyURL.User.Password()
		creds := base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username() + ":" + pw))
		fmt.Fprintf(&reqBuf, "Proxy-Authorization: Basic %s\r\n", creds)
	}
	reqBuf.WriteString("\r\n")

	if _, err := io.WriteString(conn, reqBuf.String()); err != nil {
		return nil, nil, err
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return nil, nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("upstream proxy CONNECT returned %s", resp.Status)
	}

	var extra []byte
	if n := br.Buffered(); n > 0 {
		extra = make([]byte, n)
		_, _ = io.ReadFull(br, extra)
	}
	_ = conn.SetDeadline(time.Time{})
	keepConn = true
	return conn, extra, nil
}

// dialViaSOCKS5Proxy implements a minimal RFC 1928 / RFC 1929 SOCKS5 CONNECT handshake
// using only the Go standard library.
func dialViaSOCKS5Proxy(ctx context.Context, dialer *net.Dialer, proxyURL *url.URL, targetAddr string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return nil, err
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum <= 0 || portNum > 65535 {
		return nil, fmt.Errorf("invalid target port %q", portStr)
	}

	conn, err := dialer.DialContext(ctx, "tcp", ensureHostPort(proxyURL.Host, "1080"))
	if err != nil {
		return nil, err
	}
	keepConn := false
	defer func() {
		if !keepConn {
			_ = conn.Close()
		}
	}()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	methods := []byte{0x05, 0x01, 0x00}
	var user, pass string
	if proxyURL.User != nil {
		user = proxyURL.User.Username()
		pass, _ = proxyURL.User.Password()
		methods = []byte{0x05, 0x02, 0x00, 0x02}
	}
	if _, err := conn.Write(methods); err != nil {
		return nil, err
	}

	var choice [2]byte
	if _, err := io.ReadFull(conn, choice[:]); err != nil {
		return nil, err
	}
	if choice[0] != 0x05 {
		return nil, errors.New("invalid SOCKS5 version")
	}
	switch choice[1] {
	case 0x00:
	case 0x02:
		if len(user) > 255 || len(pass) > 255 {
			return nil, errors.New("SOCKS5 credentials too long")
		}
		authReq := make([]byte, 0, 3+len(user)+len(pass))
		authReq = append(authReq, 0x01, byte(len(user)))
		authReq = append(authReq, user...)
		authReq = append(authReq, byte(len(pass)))
		authReq = append(authReq, pass...)
		if _, err := conn.Write(authReq); err != nil {
			return nil, err
		}
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil || authResp[1] != 0x00 {
			return nil, errors.New("SOCKS5 authentication failed")
		}
	default:
		return nil, fmt.Errorf("SOCKS5 unsupported auth method 0x%02x", choice[1])
	}

	req := make([]byte, 0, 7+len(host))
	req = append(req, 0x05, 0x01, 0x00)
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, 0x01)
			req = append(req, ip4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			return nil, errors.New("SOCKS5 domain name too long")
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	req = append(req, byte(portNum>>8), byte(portNum))

	if _, err := conn.Write(req); err != nil {
		return nil, err
	}

	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return nil, err
	}
	if hdr[0] != 0x05 || hdr[1] != 0x00 {
		return nil, fmt.Errorf("SOCKS5 connect failed with code 0x%02x", hdr[1])
	}
	var skipLen int
	switch hdr[3] {
	case 0x01:
		skipLen = 4 + 2
	case 0x04:
		skipLen = 16 + 2
	case 0x03:
		var dlen [1]byte
		if _, err := io.ReadFull(conn, dlen[:]); err != nil {
			return nil, err
		}
		skipLen = int(dlen[0]) + 2
	default:
		return nil, fmt.Errorf("SOCKS5 unknown address type 0x%02x", hdr[3])
	}
	discard := make([]byte, skipLen)
	if _, err := io.ReadFull(conn, discard); err != nil {
		return nil, err
	}

	_ = conn.SetDeadline(time.Time{})
	keepConn = true
	return conn, nil
}
