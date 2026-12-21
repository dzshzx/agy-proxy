package proxy

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"time"
)

// SetTransportTLSConfigForTest overrides the outbound transport TLS configuration in tests.
func (s *Server) SetTransportTLSConfigForTest(cfg *tls.Config) {
	s.transport.TLSClientConfig = cfg
	if s.forwardTransport != nil && s.forwardTransport != s.transport {
		if cfg != nil {
			s.forwardTransport.TLSClientConfig = cfg.Clone()
		} else {
			s.forwardTransport.TLSClientConfig = nil
		}
	}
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
	apply := func(tr *http.Transport) {
		if tr == nil {
			return
		}
		if tr.HTTP2 == nil {
			tr.HTTP2 = &http.HTTP2Config{}
		}
		tr.HTTP2.SendPingTimeout = sendPing
		tr.HTTP2.PingTimeout = pingTimeout
	}
	apply(s.transport)
	if s.forwardTransport != s.transport {
		apply(s.forwardTransport)
	}
}

// SetTransportDialContextForTest overrides the outbound transport DialContext in tests.
func (s *Server) SetTransportDialContextForTest(fn func(ctx context.Context, network, addr string) (net.Conn, error)) {
	s.transport.DialContext = fn
	if s.forwardTransport != nil && s.forwardTransport != s.transport {
		s.forwardTransport.DialContext = fn
	}
}
