package server

import (
	"crypto/tls"
	"crypto/x509"
	"errors"

	"github.com/disaster37/go-raft/transport"
)

// clusterTLSConfig builds a NATS cluster TLS config backed by the Raft dynamic
// TLS provider. The same config is used by nats-server for inbound accepts and
// outbound route dials:
//
//   - inbound client certificates are verified by the provider's
//     GetConfigForClient/VerifyPeerCertificate hooks (self-signed pinning or
//     SharedCA), so the outbound VerifyConnection closure returns nil when no
//     server name is present;
//   - outbound verification delegates to DialTLSConfig(serverName) so
//     self-signed pinning is never forked, or performs a standard x509
//     server-auth verification against the provider's current root pool for
//     SharedCA.
func clusterTLSConfig(provider *transport.DynamicTLSProvider) *tls.Config {
	cfg := provider.ServerTLSConfig()
	cfg.GetClientCertificate = provider.GetClientCertificate
	// #nosec G402 -- InsecureSkipVerify is a client-side setting paired with the
	// complete VerifyConnection closure below; server-side client verification
	// continues through GetConfigForClient.
	cfg.InsecureSkipVerify = true
	cfg.VerifyConnection = func(state tls.ConnectionState) error {
		if state.ServerName == "" {
			// Inbound (server-side) handshake: the provider's
			// GetConfigForClient decides client-certificate verification.
			return nil
		}
		dial := provider.DialTLSConfig(state.ServerName)
		if dial.VerifyConnection != nil {
			return dial.VerifyConnection(state)
		}
		if len(state.PeerCertificates) == 0 {
			return errors.New("nats cluster TLS: peer presented no certificate")
		}
		roots := provider.CurrentCertPool()
		if roots == nil {
			return errors.New("nats cluster TLS: trust pool unavailable")
		}
		intermediates := x509.NewCertPool()
		for _, cert := range state.PeerCertificates[1:] {
			intermediates.AddCert(cert)
		}
		_, err := state.PeerCertificates[0].Verify(x509.VerifyOptions{
			DNSName:       state.ServerName,
			Roots:         roots,
			Intermediates: intermediates,
			KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		})
		if err != nil {
			return err
		}
		return nil
	}
	return cfg
}

// internalHTTPSConfig serves the internal listener with the Raft server
// certificate but without requiring client certificates: browsers and API
// clients do not present one. The provider's GetConfigForClient (which would
// re-enable RequireAndVerifyClientCert) is removed.
func internalHTTPSConfig(provider *transport.DynamicTLSProvider) *tls.Config {
	cfg := provider.ServerTLSConfig()
	cfg.ClientAuth = tls.NoClientCert
	cfg.ClientCAs = nil
	cfg.VerifyPeerCertificate = nil
	cfg.GetConfigForClient = nil
	return cfg
}

// externalClusterTLSConfig preserves the pre-existing behavior for explicit
// external NATS certificate files (CLI compatibility).
func externalClusterTLSConfig(provider *transport.DynamicTLSProvider) *tls.Config {
	pool := provider.CurrentCertPool()
	return &tls.Config{
		MinVersion:           tls.VersionTLS12,
		ClientAuth:           tls.RequireAndVerifyClientCert,
		GetCertificate:       provider.GetCertificate,
		GetClientCertificate: provider.GetClientCertificate,
		GetConfigForClient:   provider.GetConfigForClient,
		RootCAs:              pool,
		ClientCAs:            pool,
	}
}
