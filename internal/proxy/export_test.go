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
		if cfg != nil {
			tr.TLSClientConfig = cfg.Clone()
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
