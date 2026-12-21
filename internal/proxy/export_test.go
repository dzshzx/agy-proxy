package proxy

import "crypto/tls"

// SetTransportTLSConfigForTest overrides the outbound transport TLS configuration in tests.
func (s *Server) SetTransportTLSConfigForTest(cfg *tls.Config) {
	s.transport.TLSClientConfig = cfg
}
