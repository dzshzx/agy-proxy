package proxy

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"time"
)

func (s *Server) forEachTransport(fn func(*http.Transport)) {
	if s.transport != nil {
		fn(s.transport)
	}
	if s.forwardTransport != nil && s.forwardTransport != s.transport {
		fn(s.forwardTransport)
	}
}

// SetTransportTLSConfigForTest overrides the outbound transport TLS configuration in tests.
func (s *Server) SetTransportTLSConfigForTest(cfg *tls.Config) {
	s.forEachTransport(func(tr *http.Transport) {
		var prevNextProtos []string
		if tr.TLSClientConfig != nil && len(tr.TLSClientConfig.NextProtos) > 0 {
			prevNextProtos = append([]string(nil), tr.TLSClientConfig.NextProtos...)
		}
		if cfg != nil {
			cloned := cfg.Clone()
			if len(cloned.NextProtos) == 0 && len(prevNextProtos) > 0 {
				cloned.NextProtos = prevNextProtos
			}
			tr.TLSClientConfig = cloned
		} else {
			tr.TLSClientConfig = nil
		}
	})
}

// HTTP2ConfigForTest returns copies of the primary and forward transport HTTP/2 configs.
func (s *Server) HTTP2ConfigForTest() (primary, forward http.HTTP2Config) {
	if s.transport != nil && s.transport.HTTP2 != nil {
		primary = *s.transport.HTTP2
	}
	if s.forwardTransport != nil && s.forwardTransport.HTTP2 != nil {
		forward = *s.forwardTransport.HTTP2
	}
	return primary, forward
}

// SetHTTP2PingTimeoutsForTest overrides HTTP/2 PING health-check intervals before connections are dialed.
func (s *Server) SetHTTP2PingTimeoutsForTest(sendPing, pingTimeout time.Duration) {
	s.forEachTransport(func(tr *http.Transport) {
		if tr.HTTP2 == nil {
			tr.HTTP2 = &http.HTTP2Config{}
		}
		tr.HTTP2.SendPingTimeout = sendPing
		tr.HTTP2.PingTimeout = pingTimeout
	})
}

// SetTransportDialContextForTest overrides the outbound transport DialContext in tests.
func (s *Server) SetTransportDialContextForTest(fn func(ctx context.Context, network, addr string) (net.Conn, error)) {
	s.forEachTransport(func(tr *http.Transport) {
		tr.DialContext = fn
	})
}

// NewVideoTrimmerForTest constructs a VideoTrimmer with an injected trim hook.
func NewVideoTrimmerForTest(hook func(ctx context.Context, rawVideo []byte, spec VideoMetadataSpec) ([]byte, error)) *VideoTrimmer {
	vt := NewVideoTrimmer("ffmpeg")
	vt.testHook = hook
	return vt
}
