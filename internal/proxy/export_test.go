package proxy

import "crypto/tls"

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
