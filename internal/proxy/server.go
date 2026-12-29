package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultHTTP2SendPingTimeout = 30 * time.Second
	defaultHTTP2PingTimeout     = 15 * time.Second
)

var errSSEIdleTimeout = errors.New("sse stream idle timeout")

var hopByHopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

type Snapshot struct {
	Service                 string        `json:"service"`
	Version                 string        `json:"version"`
	PID                     int           `json:"pid"`
	Listen                  string        `json:"listen"`
	Upstream                string        `json:"upstream"`
	UpstreamProxy           string        `json:"upstream_proxy,omitempty"`
	UptimeSec               int64         `json:"uptime_sec"`
	GzipLevel               int           `json:"gzip_level"`
	GzipMinBytes            int           `json:"gzip_min_bytes"`
	BlockTelemetry          bool          `json:"block_telemetry"`
	OffloadMedia            bool          `json:"offload_media"`
	OffloadKeepTurns        int           `json:"offload_keep_turns"`
	OffloadTurnBudget       int           `json:"offload_turn_budget,omitempty"`
	DedupTools              bool          `json:"dedup_tools,omitempty"`
	TrimVideo               bool          `json:"trim_video,omitempty"`
	ResponseHeaderTimeoutMs int64         `json:"response_header_timeout_ms,omitempty"`
	SSEIdleTimeoutMs        int64         `json:"sse_idle_timeout_ms,omitempty"`
	TierOverrides           TierOverrides `json:"tier_overrides,omitzero"`
	RequestsTotal           uint64        `json:"requests_total"`
	RequestsCompressed      uint64        `json:"requests_compressed"`
	RawUploadBytes          uint64        `json:"raw_upload_bytes"`
	SentUploadBytes         uint64        `json:"sent_upload_bytes"`
	SavedGzipBytes          uint64        `json:"saved_gzip_bytes"`
	CompressionRatio        float64       `json:"compression_ratio"`
	MediaOffloadRequests    uint64        `json:"media_offload_requests"`
	MediaOffloadItems       uint64        `json:"media_offload_items"`
	MediaDedupItems         uint64        `json:"media_dedup_items,omitempty"`
	SavedOffloadBytes       uint64        `json:"saved_offload_bytes"`
	ToolDedupRequests       uint64        `json:"tool_dedup_requests,omitempty"`
	ToolDedupItems          uint64        `json:"tool_dedup_items,omitempty"`
	SavedToolDedupBytes     uint64        `json:"saved_tool_dedup_bytes,omitempty"`
	VideoTrimRequests       uint64        `json:"video_trim_requests,omitempty"`
	VideoTrimItems          uint64        `json:"video_trim_items,omitempty"`
	VideoTrimCacheHits      uint64        `json:"video_trim_cache_hits,omitempty"`
	SavedVideoTrimBytes     uint64        `json:"saved_video_trim_bytes,omitempty"`
	TierRewriteRequests     uint64        `json:"tier_rewrite_requests"`
	TelemetryBlockedCount   uint64        `json:"telemetry_blocked_count"`
	ConnectTunnelsTotal     uint64        `json:"connect_tunnels_total"`
	ResponseHeaderTimeouts  uint64        `json:"response_header_timeouts"`
	SSEIdleTimeouts         uint64        `json:"sse_idle_timeouts"`
}

type serverStats struct {
	startedAt              time.Time
	requestsTotal          atomic.Uint64
	requestsCompressed     atomic.Uint64
	rawUploadBytes         atomic.Uint64
	sentUploadBytes        atomic.Uint64
	offloadRequests        atomic.Uint64
	offloadItems           atomic.Uint64
	offloadDedupItems      atomic.Uint64
	offloadSavedBytes      atomic.Uint64
	toolDedupRequests      atomic.Uint64
	toolDedupItems         atomic.Uint64
	toolDedupSavedBytes    atomic.Uint64
	videoTrimRequests      atomic.Uint64
	videoTrimItems         atomic.Uint64
	videoTrimCacheHits     atomic.Uint64
	videoTrimSavedBytes    atomic.Uint64
	tierRewriteRequests    atomic.Uint64
	telemetryBlocked       atomic.Uint64
	connectTunnels         atomic.Uint64
	responseHeaderTimeouts atomic.Uint64
	sseIdleTimeouts        atomic.Uint64
}

type Server struct {
	cfg               Config
	ln                net.Listener
	httpSrv           *http.Server
	transport         *http.Transport
	forwardTransport  *http.Transport
	baseCancel        context.CancelFunc
	blockedHosts      map[string]struct{}
	videoTrimmer      *VideoTrimmer
	unsupportedGzip   sync.Map // path -> bool (remembers any path returning HTTP 415 on gzip)
	stats             serverStats
	defaultDoneCb     DoneFunc
	logger            *log.Logger
	closeOnce         sync.Once
	tunnelMu          sync.Mutex
	tunnelClosed      bool
	activeTunnelConns map[net.Conn]struct{}
}

func Start(cfg Config, logger *log.Logger) (*Server, error) {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	listenAddr := cfg.ListenAddr
	if strings.TrimSpace(listenAddr) == "" {
		listenAddr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, err
	}

	actualAddr := ln.Addr().String()
	if err := cfg.Validate(actualAddr); err != nil {
		_ = ln.Close()
		return nil, err
	}

	var proxyFunc func(*http.Request) (*url.URL, error)
	if cfg.UpstreamProxyURL != nil {
		proxyFunc = http.ProxyURL(cfg.UpstreamProxyURL)
	}

	tr := &http.Transport{
		Proxy: proxyFunc,
		DialContext: (&net.Dialer{
			Timeout:   cfg.DialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		DisableCompression:    true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   cfg.DialTimeout,
		ResponseHeaderTimeout: cfg.ResponseHeaderTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: defaultHTTP2SendPingTimeout,
			PingTimeout:     defaultHTTP2PingTimeout,
		},
	}

	fwdTr := tr
	if cfg.ResponseHeaderTimeout > 0 {
		fwdTr = tr.Clone()
		fwdTr.ResponseHeaderTimeout = 0
	}

	blocked := make(map[string]struct{}, len(cfg.BlockedHosts))
	for _, h := range cfg.BlockedHosts {
		if nh := normalizeHostOnly(h); nh != "" {
			blocked[nh] = struct{}{}
		}
	}

	var trimmer *VideoTrimmer
	if cfg.TrimVideo {
		trimmer = NewVideoTrimmer(cfg.FFmpegBin)
		if resolved := trimmer.resolveFFmpeg(); resolved == "" {
			logger.Printf("warning: --trim-video enabled but ffmpeg executable %q not found in PATH (%v); video trimming will fall back to passthrough", cfg.FFmpegBin, trimmer.resolveErr)
		} else {
			logger.Printf("video trimmer ready: ffmpeg=%s min_bytes=%dB", resolved, cfg.VideoTrimMinBytes)
		}
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:               cfg,
		ln:                ln,
		transport:         tr,
		forwardTransport:  fwdTr,
		baseCancel:        baseCancel,
		blockedHosts:      blocked,
		videoTrimmer:      trimmer,
		stats:             serverStats{startedAt: time.Now()},
		logger:            logger,
		activeTunnelConns: make(map[net.Conn]struct{}),
	}
	s.defaultDoneCb = s.recordBodyStats
	s.httpSrv = &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       90 * time.Second,
		BaseContext: func(net.Listener) context.Context {
			return baseCtx
		},
	}

	go func() {
		_ = s.httpSrv.Serve(ln)
	}()
	return s, nil
}

func (s *Server) recordBodyStats(rawB, sentB int64, comp bool) {
	if rawB > 0 {
		s.stats.rawUploadBytes.Add(uint64(rawB))
	}
	if sentB > 0 {
		s.stats.sentUploadBytes.Add(uint64(sentB))
	}
	if comp {
		s.stats.requestsCompressed.Add(1)
	}
}

func (s *Server) Addr() string {
	if s == nil || s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

func (s *Server) URL() string {
	addr := s.Addr()
	if addr == "" {
		return ""
	}
	if norm, err := NormalizeClientDialURL(addr); err == nil {
		return norm
	}
	return "http://" + addr
}

func (s *Server) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		s.baseCancel()
		_ = s.httpSrv.Close()
		s.transport.CloseIdleConnections()
		if s.forwardTransport != s.transport {
			s.forwardTransport.CloseIdleConnections()
		}

		s.tunnelMu.Lock()
		s.tunnelClosed = true
		for c := range s.activeTunnelConns {
			_ = c.Close()
		}
		clear(s.activeTunnelConns)
		s.tunnelMu.Unlock()
	})
}

func (s *Server) registerTunnelPair(c1, c2 net.Conn) bool {
	s.tunnelMu.Lock()
	defer s.tunnelMu.Unlock()
	if s.tunnelClosed {
		return false
	}
	s.activeTunnelConns[c1] = struct{}{}
	s.activeTunnelConns[c2] = struct{}{}
	return true
}

func (s *Server) unregisterTunnelPair(c1, c2 net.Conn) {
	s.tunnelMu.Lock()
	delete(s.activeTunnelConns, c1)
	delete(s.activeTunnelConns, c2)
	s.tunnelMu.Unlock()
}

func (s *Server) Stats() Snapshot {
	raw := s.stats.rawUploadBytes.Load()
	sent := s.stats.sentUploadBytes.Load()
	var saved uint64
	if raw > sent {
		saved = raw - sent
	}
	ratio := 1.0
	if raw > 0 {
		ratio = float64(sent) / float64(raw)
	}
	var upProxy string
	if s.cfg.UpstreamProxyURL != nil {
		upProxy = s.cfg.UpstreamProxyURL.Redacted()
	}
	return Snapshot{
		Service:                 "agy-proxy",
		Version:                 Version,
		PID:                     os.Getpid(),
		Listen:                  s.Addr(),
		Upstream:                s.cfg.UpstreamURL.Redacted(),
		UpstreamProxy:           upProxy,
		UptimeSec:               int64(time.Since(s.stats.startedAt).Seconds()),
		GzipLevel:               s.cfg.GzipLevel,
		GzipMinBytes:            s.cfg.GzipMinBytes,
		BlockTelemetry:          s.cfg.BlockTelemetry,
		OffloadMedia:            s.cfg.OffloadMedia,
		OffloadKeepTurns:        s.cfg.OffloadKeepTurns,
		OffloadTurnBudget:       s.cfg.OffloadTurnBudget,
		DedupTools:              s.cfg.DedupTools,
		TrimVideo:               s.cfg.TrimVideo,
		ResponseHeaderTimeoutMs: s.cfg.ResponseHeaderTimeout.Milliseconds(),
		SSEIdleTimeoutMs:        s.cfg.SSEIdleTimeout.Milliseconds(),
		TierOverrides:           s.cfg.TierOverrides.Clone(),
		RequestsTotal:           s.stats.requestsTotal.Load(),
		RequestsCompressed:      s.stats.requestsCompressed.Load(),
		RawUploadBytes:          raw,
		SentUploadBytes:         sent,
		SavedGzipBytes:          saved,
		CompressionRatio:        ratio,
		MediaOffloadRequests:    s.stats.offloadRequests.Load(),
		MediaOffloadItems:       s.stats.offloadItems.Load(),
		MediaDedupItems:         s.stats.offloadDedupItems.Load(),
		SavedOffloadBytes:       s.stats.offloadSavedBytes.Load(),
		ToolDedupRequests:       s.stats.toolDedupRequests.Load(),
		ToolDedupItems:          s.stats.toolDedupItems.Load(),
		SavedToolDedupBytes:     s.stats.toolDedupSavedBytes.Load(),
		VideoTrimRequests:       s.stats.videoTrimRequests.Load(),
		VideoTrimItems:          s.stats.videoTrimItems.Load(),
		VideoTrimCacheHits:      s.stats.videoTrimCacheHits.Load(),
		SavedVideoTrimBytes:     s.stats.videoTrimSavedBytes.Load(),
		TierRewriteRequests:     s.stats.tierRewriteRequests.Load(),
		TelemetryBlockedCount:   s.stats.telemetryBlocked.Load(),
		ConnectTunnelsTotal:     s.stats.connectTunnels.Load(),
		ResponseHeaderTimeouts:  s.stats.responseHeaderTimeouts.Load(),
		SSEIdleTimeouts:         s.stats.sseIdleTimeouts.Load(),
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		s.handleConnect(w, r)
		return
	}

	if r.URL.Host != "" && !SameLoopbackEndpoint(r.URL.Host, s.Addr()) {
		s.handleForwardHTTP(w, r)
		return
	}

	if r.URL.Path == StatusPath && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_ = json.NewEncoder(w).Encode(s.Stats())
		return
	}

	s.handleCloudCodeReverseProxy(w, r)
}

func cloneOutboundRequest(r *http.Request, ctx context.Context) *http.Request {
	outReq := r.Clone(ctx)
	outReq.RequestURI = ""
	outReq.GetBody = nil
	stripHopByHopHeaders(outReq.Header)
	outReq.Header.Del("Expect")
	return outReq
}

func (s *Server) handleForwardHTTP(w http.ResponseWriter, r *http.Request) {
	if s.isBlockedTelemetryHost(r.URL.Host) {
		s.stats.telemetryBlocked.Add(1)
		http.Error(w, "blocked by agy-proxy telemetry filter", http.StatusForbidden)
		return
	}
	outReq := cloneOutboundRequest(r, r.Context())
	if outReq.Body == http.NoBody || outReq.ContentLength == 0 {
		outReq.Body = nil
	}
	if outReq.Body != nil {
		defer func() { _ = outReq.Body.Close() }()
	}
	resp, err := s.forwardTransport.RoundTrip(outReq)
	if err != nil {
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			return
		}
		http.Error(w, "forward request failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	s.writeStreamingResponse(w, resp, nil, nil, 0)
}

func (s *Server) handleCloudCodeReverseProxy(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	s.stats.requestsTotal.Add(1)

	reqCtx := r.Context()
	var cancelReq context.CancelCauseFunc
	if s.cfg.SSEIdleTimeout > 0 {
		reqCtx, cancelReq = context.WithCancelCause(r.Context())
		defer cancelReq(nil)
	}
	outReq := cloneOutboundRequest(r, reqCtx)
	outReq.URL = resolveUpstreamURL(s.cfg.UpstreamURL, r.URL)
	outReq.Host = s.cfg.UpstreamURL.Host
	rewriteTierResponse := r.Method != http.MethodHead && s.cfg.TierOverrides.Enabled() && IsFetchAvailableModelsPath(r.URL.Path)
	clientAcceptsGzip := false
	if rewriteTierResponse {
		clientAcceptsGzip = acceptsGzip(r.Header.Values("Accept-Encoding"))
		if clientAcceptsGzip {
			outReq.Header.Set("Accept-Encoding", "gzip")
		} else {
			outReq.Header.Set("Accept-Encoding", "identity")
		}
		outReq.Header.Del("If-None-Match")
		outReq.Header.Del("If-Modified-Since")
	}

	srcBody := r.Body
	contentLen := r.ContentLength
	eligiblePayload := isCompressibleMethod(r.Method) && srcBody != nil && srcBody != http.NoBody && contentLen != 0 && r.Header.Get("Content-Encoding") == ""

	if (s.cfg.OffloadMedia || s.cfg.TrimVideo || s.cfg.DedupTools) && eligiblePayload && IsInferenceGeneratePath(r.URL.Path) {
		var rerr error
		srcBody, contentLen, rerr = s.tryOffloadRequestBody(w, r)
		if rerr != nil {
			if r.Context().Err() != nil {
				return
			}
			http.Error(w, "read request body failed", http.StatusBadRequest)
			return
		}
	}

	var logRaw, logSent atomic.Int64
	doneCb := s.defaultDoneCb
	if s.cfg.LogRequests {
		doneCb = func(rawB, sentB int64, comp bool) {
			logRaw.Store(rawB)
			logSent.Store(sentB)
			s.recordBodyStats(rawB, sentB, comp)
		}
	}

	compressed := false
	if srcBody == nil || srcBody == http.NoBody || contentLen == 0 {
		if srcBody != nil && srcBody != http.NoBody {
			_ = srcBody.Close()
		}
		outReq.Body = nil
		outReq.ContentLength = 0
		outReq.TransferEncoding = nil
		outReq.Header.Del("Content-Length")
		doneCb(0, 0, false)
	} else {
		level := gzip.NoCompression
		if eligiblePayload && !s.isPathGzipUnsupported(r.URL.Path) {
			level = s.cfg.GzipLevel
		}
		preparedBody, newLen, comp, perr := PrepareRequestBody(srcBody, contentLen, level, s.cfg.GzipMinBytes, doneCb)
		if perr != nil {
			if r.Context().Err() != nil {
				return
			}
			http.Error(w, "read request body failed", http.StatusBadRequest)
			return
		}
		compressed = comp
		outReq.Body = preparedBody
		outReq.ContentLength = newLen
		outReq.TransferEncoding = nil
		outReq.Header.Del("Content-Length")
		if comp {
			outReq.Header.Set("Content-Encoding", "gzip")
		}
		if outReq.Body != nil {
			defer func() { _ = outReq.Body.Close() }()
		}
	}

	resp, err := s.transport.RoundTrip(outReq)
	if err != nil {
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			return
		}
		if isResponseHeaderTimeout(err) {
			s.stats.responseHeaderTimeouts.Add(1)
			s.logger.Printf("%s %s upstream response header timeout dur=%s",
				r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
		}
		http.Error(w, "upstream request failed: "+err.Error(), http.StatusBadGateway)
		return
	}

	if compressed && resp.StatusCode == http.StatusUnsupportedMediaType {
		s.unsupportedGzip.Store(r.URL.Path, true)
	}

	if s.cfg.LogRequests {
		defer func() {
			if outReq.Body != nil {
				_ = outReq.Body.Close()
			}
			s.logger.Printf("%s %s status=%d raw=%dB sent=%dB gzip=%v dur=%s",
				r.Method, r.URL.Path, resp.StatusCode,
				logRaw.Load(), logSent.Load(), compressed,
				time.Since(start).Round(time.Millisecond))
		}()
	}

	defer resp.Body.Close()
	if rewriteTierResponse && resp.StatusCode == http.StatusOK {
		s.writeTierRewrittenResponse(w, r, resp, clientAcceptsGzip)
		return
	}
	var idleTimeout time.Duration
	if s.cfg.SSEIdleTimeout > 0 && (strings.HasSuffix(r.URL.Path, ":streamGenerateContent") || isEventStreamResponse(resp.Header)) {
		idleTimeout = s.cfg.SSEIdleTimeout
	}
	s.writeStreamingResponse(w, resp, r, cancelReq, idleTimeout)
}

func acceptsGzip(vals []string) bool {
	explicitSeen := false
	explicitAllowed := false
	wildcardAllowed := false
	for _, v := range vals {
		for part := range strings.SplitSeq(v, ",") {
			enc, params, hasParams := strings.Cut(part, ";")
			coding := strings.ToLower(strings.TrimSpace(enc))
			if coding != "gzip" && coding != "x-gzip" && coding != "*" {
				continue
			}
			q, ok := parseQualityParam(params, hasParams)
			if !ok {
				continue
			}
			if coding == "*" {
				if q > 0 {
					wildcardAllowed = true
				}
				continue
			}
			explicitSeen = true
			if q == 0 {
				return false
			}
			explicitAllowed = true
		}
	}
	if explicitSeen {
		return explicitAllowed
	}
	return wildcardAllowed
}

func parseQualityParam(params string, hasParams bool) (float64, bool) {
	if !hasParams {
		return 1.0, true
	}
	q := 1.0
	for p := range strings.SplitSeq(params, ";") {
		k, qv, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
			continue
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(qv), 64)
		if err != nil || f < 0 || f > 1 {
			return 0, false
		}
		if f < q {
			q = f
		}
	}
	return q, true
}

func singleContentEncoding(vals []string) (coding string, ok bool) {
	for _, v := range vals {
		for part := range strings.SplitSeq(v, ",") {
			tok := strings.ToLower(strings.TrimSpace(part))
			if tok == "" {
				continue
			}
			if coding != "" {
				return "", false
			}
			coding = tok
		}
	}
	return coding, true
}

func deleteRepresentationValidators(h http.Header) {
	h.Del("ETag")
	h.Del("Content-MD5")
	h.Del("Digest")
	h.Del("Content-Digest")
	h.Del("Repr-Digest")
}

func ensureVaryAcceptEncoding(h http.Header) {
	for _, v := range h.Values("Vary") {
		for tok := range strings.SplitSeq(v, ",") {
			t := strings.TrimSpace(tok)
			if t == "*" || strings.EqualFold(t, "Accept-Encoding") {
				return
			}
		}
	}
	h.Add("Vary", "Accept-Encoding")
}

func (s *Server) writeTierRewrittenResponse(w http.ResponseWriter, r *http.Request, resp *http.Response, clientAcceptsGzip bool) {
	ce, singleCE := singleContentEncoding(resp.Header.Values("Content-Encoding"))
	if !singleCE || (ce != "" && ce != "identity" && ce != "gzip") || resp.ContentLength > DefaultTierMaxResponseBody {
		s.writeStreamingResponse(w, resp, nil, nil, 0)
		return
	}

	var growHint int64
	if resp.ContentLength > 0 {
		growHint = min(resp.ContentLength, 1<<20)
	}
	raw, exceeded, err := readWithLimit(resp.Body, DefaultTierMaxResponseBody, growHint)
	if err != nil {
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			return
		}
		http.Error(w, "upstream response read failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	if exceeded {
		respCopy := *resp
		respCopy.Body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), resp.Body))
		s.writeStreamingResponse(w, &respCopy, nil, nil, 0)
		return
	}

	var res TierRewriteResult
	var decodedPlain []byte
	if ce == "gzip" {
		plain, gerr := gunzipWithLimit(raw, DefaultTierMaxResponseBody)
		if gerr != nil {
			if s.cfg.LogRequests {
				s.logger.Printf("%s %s tier-rewrite gunzip skipped: %v", r.Method, r.URL.Path, gerr)
			}
		} else {
			decodedPlain = plain
			res = RewriteFetchAvailableModels(plain, s.cfg.TierOverrides)
		}
	} else {
		res = RewriteFetchAvailableModels(raw, s.cfg.TierOverrides)
	}

	dstHdr := w.Header()
	copyResponseHeaders(dstHdr, resp.Header)

	out := raw
	if res.Rewritten {
		s.stats.tierRewriteRequests.Add(1)
		dstHdr.Del("Content-Encoding")
		deleteRepresentationValidators(dstHdr)
		out = res.Body
	} else if ce == "gzip" && decodedPlain != nil && !clientAcceptsGzip {
		dstHdr.Del("Content-Encoding")
		deleteRepresentationValidators(dstHdr)
		out = decodedPlain
	} else if ce == "gzip" {
		ensureVaryAcceptEncoding(dstHdr)
	}
	dstHdr.Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(out)
}

func (s *Server) tryOffloadRequestBody(w http.ResponseWriter, r *http.Request) (io.ReadCloser, int64, error) {
	maxBytes := int64(s.cfg.OffloadMaxBody)
	if r.ContentLength > maxBytes {
		return r.Body, r.ContentLength, nil
	}

	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(60 * time.Second))
	defer func() { _ = rc.SetReadDeadline(time.Time{}) }()

	var growHint int64
	if r.ContentLength > 0 {
		growHint = min(r.ContentLength, 4<<20)
	}
	raw, exceeded, err := readWithLimit(r.Body, maxBytes, growHint)
	if err != nil {
		_ = r.Body.Close()
		return nil, 0, err
	}
	if exceeded {
		stitched := struct {
			io.Reader
			io.Closer
		}{
			Reader: io.MultiReader(bytes.NewReader(raw), r.Body),
			Closer: r.Body,
		}
		return stitched, -1, nil
	}
	_ = r.Body.Close()

	body := raw
	if s.cfg.OffloadMedia || s.cfg.TrimVideo {
		res := ProcessMediaPayload(r.Context(), body, MediaProcessOptions{
			OffloadMedia:      s.cfg.OffloadMedia,
			OffloadKeepTurns:  s.cfg.OffloadKeepTurns,
			OffloadMinBytes:   s.cfg.OffloadMinBytes,
			OffloadTurnBudget: s.cfg.OffloadTurnBudget,
			TrimVideo:         s.cfg.TrimVideo,
			VideoTrimMinBytes: s.cfg.VideoTrimMinBytes,
		}, s.videoTrimmer)
		if res.OffloadedItems > 0 {
			s.stats.offloadRequests.Add(1)
			s.stats.offloadItems.Add(uint64(res.OffloadedItems))
			if res.DedupItems > 0 {
				s.stats.offloadDedupItems.Add(uint64(res.DedupItems))
			}
			if res.SavedOffload > 0 {
				s.stats.offloadSavedBytes.Add(uint64(res.SavedOffload))
			}
		}
		if res.TrimmedItems > 0 {
			s.stats.videoTrimRequests.Add(1)
			s.stats.videoTrimItems.Add(uint64(res.TrimmedItems))
			if res.SavedTrim > 0 {
				s.stats.videoTrimSavedBytes.Add(uint64(res.SavedTrim))
			}
		}
		if res.TrimCacheHits > 0 {
			s.stats.videoTrimCacheHits.Add(uint64(res.TrimCacheHits))
		}
		body = res.Body
	}
	if s.cfg.DedupTools {
		tdRes := DedupSupersededTools(body, ToolDedupOptions{
			KeepTurns:     s.cfg.OffloadKeepTurns,
			MinBytes:      DefaultDedupToolMinBytes,
			MinSavedBytes: DefaultDedupToolMinSavedBytes,
		})
		if tdRes.SupersededItems > 0 {
			s.stats.toolDedupRequests.Add(1)
			s.stats.toolDedupItems.Add(uint64(tdRes.SupersededItems))
			if tdRes.SavedBytes > 0 {
				s.stats.toolDedupSavedBytes.Add(uint64(tdRes.SavedBytes))
			}
		}
		body = tdRes.Body
	}
	return io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
}

func (s *Server) isPathGzipUnsupported(path string) bool {
	_, blocked := s.unsupportedGzip.Load(path)
	return blocked
}

func isCompressibleMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
		return true
	default:
		return false
	}
}

func resolveUpstreamURL(base, reqURL *url.URL) *url.URL {
	out := *base
	basePath := strings.TrimRight(base.Path, "/")
	reqPath := reqURL.Path
	if reqPath == "" {
		reqPath = "/"
	} else if !strings.HasPrefix(reqPath, "/") {
		reqPath = "/" + reqPath
	}
	out.Path = basePath + reqPath
	out.RawPath = ""
	if base.RawQuery == "" || reqURL.RawQuery == "" {
		out.RawQuery = base.RawQuery + reqURL.RawQuery
	} else {
		out.RawQuery = base.RawQuery + "&" + reqURL.RawQuery
	}
	return &out
}

func stripHopByHopHeaders(h http.Header) {
	if connHdr := h.Values("Connection"); len(connHdr) > 0 {
		for _, v := range connHdr {
			for token := range strings.SplitSeq(v, ",") {
				if name := textproto.TrimString(token); name != "" {
					h.Del(name)
				}
			}
		}
	}
	for _, k := range hopByHopHeaders {
		h.Del(k)
	}
}

func copyResponseHeaders(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
	stripHopByHopHeaders(dst)
}

func isResponseHeaderTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout() && strings.Contains(err.Error(), "timeout awaiting response headers")
}

func isEventStreamResponse(h http.Header) bool {
	mediaType, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream")
}

func (s *Server) writeStreamingResponse(
	w http.ResponseWriter,
	resp *http.Response,
	req *http.Request,
	cancel context.CancelCauseFunc,
	idleTimeout time.Duration,
) {
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)

	flusher, canFlush := w.(http.Flusher)
	if canFlush {
		flusher.Flush()
	}

	var (
		timerMu  sync.Mutex
		timer    *time.Timer
		gen      uint64
		armed    bool
		timedOut bool
	)
	useIdleTimer := idleTimeout > 0 && cancel != nil

	armTimer := func() {
		if !useIdleTimer {
			return
		}
		timerMu.Lock()
		gen++
		myGen := gen
		armed = true
		if timer != nil {
			timer.Stop()
		}
		timer = time.AfterFunc(idleTimeout, func() {
			timerMu.Lock()
			if !armed || gen != myGen {
				timerMu.Unlock()
				return
			}
			armed = false
			timedOut = true
			timerMu.Unlock()
			cancel(errSSEIdleTimeout)
		})
		timerMu.Unlock()
	}

	disarmTimer := func() bool {
		if !useIdleTimer {
			return false
		}
		timerMu.Lock()
		armed = false
		if timer != nil {
			timer.Stop()
			timer = nil
		}
		fired := timedOut
		timerMu.Unlock()
		return fired
	}

	if useIdleTimer {
		defer disarmTimer()
	}

	bp := GetCopyBuf()
	buf := *bp
	defer PutCopyBuf(bp)

	var written uint64
	for {
		armTimer()
		n, rerr := resp.Body.Read(buf)
		fired := disarmTimer()
		if n > 0 {
			nw, werr := w.Write(buf[:n])
			if nw > 0 {
				written += uint64(nw)
			}
			if werr != nil {
				return
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return
			}
			if fired && req != nil && req.Context().Err() == nil {
				s.stats.sseIdleTimeouts.Add(1)
				s.logger.Printf("%s %s sse idle timeout timeout=%s forwarded=%dB",
					req.Method, req.URL.Path, idleTimeout, written)
			}
			// Abort downstream connection/stream rather than writing a normal chunked EOF frame
			// when upstream disconnects or times out mid-stream.
			panic(http.ErrAbortHandler)
		}
	}
}
