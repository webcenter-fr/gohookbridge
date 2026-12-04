package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/disaster37/go-raft/transport"
	"gotest.tools/v3/assert"
)

func selfSignedLeaf(t *testing.T, commonName string, dnsNames []string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	assert.NilError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		DNSNames:              dnsNames,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	assert.NilError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	assert.NilError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	assert.NilError(t, err)
	return cert
}

func pinnedView(cert tls.Certificate, keyID string) transport.KeyringView {
	return transport.KeyringView{
		Presentation:      cert,
		PresentationKeyID: keyID,
		Leaves:            []transport.KeyringLeaf{{KeyID: keyID, PKIMode: "self-signed", Cert: cert}},
		SelfSignedCerts:   map[string]string{string(cert.Certificate[0]): keyID},
		SelfSigned:        true,
		ClientAuth:        true,
	}
}

func TestClusterTLSConfigSelfSignedPinsExactCertificate(t *testing.T) {
	trusted := selfSignedLeaf(t, "trusted", []string{"trusted.test"})
	provider := transport.NewDynamicTLSProvider(trusted, nil, nil, true)
	provider.UpdateKeyringViewV2(pinnedView(trusted, "k1"))
	clientCfg := clusterTLSConfig(provider)

	t.Run("pinned certificate and hostname are accepted", func(t *testing.T) {
		serverCfg := &tls.Config{Certificates: []tls.Certificate{trusted}, MinVersion: tls.VersionTLS12}
		conn, err := tlsDial(context.Background(), startTLSServer(t, serverCfg), clientCfg)
		assert.NilError(t, err)
		_ = conn.Close()
	})

	t.Run("unknown certificate is rejected", func(t *testing.T) {
		unknown := selfSignedLeaf(t, "unknown", []string{"trusted.test"})
		serverCfg := &tls.Config{Certificates: []tls.Certificate{unknown}, MinVersion: tls.VersionTLS12}
		_, err := tlsDial(context.Background(), startTLSServer(t, serverCfg), clientCfg)
		assert.Assert(t, err != nil, "a certificate outside the pinned keyring must be rejected")
	})
}

func TestClusterTLSConfigSharedCAVerification(t *testing.T) {
	ca := selfSignedLeaf(t, "ca", []string{"ca.test"})
	roots := x509.NewCertPool()
	parsed, err := x509.ParseCertificate(ca.Certificate[0])
	assert.NilError(t, err)
	roots.AddCert(parsed)

	// For a SharedCA trust test the leaf must chain to the CA.
	leaf := issueLeafViaCA(t, ca, "node", []string{"node.test"})
	provider := transport.NewDynamicTLSProvider(leaf, roots, roots, true)
	clientCfg := clusterTLSConfig(provider)

	serverCfg := &tls.Config{Certificates: []tls.Certificate{leaf}, MinVersion: tls.VersionTLS12}
	addr := startTLSServer(t, serverCfg)

	t.Run("valid chain and hostname succeed", func(t *testing.T) {
		cfg := clientCfg.Clone()
		cfg.ServerName = "node.test"
		conn, err := tlsDial(context.Background(), addr, cfg)
		assert.NilError(t, err)
		_ = conn.Close()
	})

	t.Run("wrong hostname is rejected", func(t *testing.T) {
		cfg := clientCfg.Clone()
		cfg.ServerName = "wrong.test"
		_, err := tlsDial(context.Background(), addr, cfg)
		assert.Assert(t, err != nil)
	})
}

func TestClusterTLSConfigDelegatesInbound(t *testing.T) {
	leaf := selfSignedLeaf(t, "node", []string{"node.test"})
	provider := transport.NewDynamicTLSProvider(leaf, nil, nil, true)
	cfg := clusterTLSConfig(provider)
	assert.Assert(t, cfg.InsecureSkipVerify, "outbound verification is provided by VerifyConnection")
	assert.Assert(t, cfg.VerifyConnection != nil)
	assert.NilError(t, cfg.VerifyConnection(tls.ConnectionState{}), "inbound handshakes defer to GetConfigForClient")
}

func tlsDial(ctx context.Context, addr string, cfg *tls.Config) (*tls.Conn, error) {
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 2 * time.Second}, Config: cfg}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("expected a TLS connection")
	}
	return tlsConn, nil
}

func startTLSServer(t *testing.T, cfg *tls.Config) string {
	t.Helper()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	assert.NilError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				if tlsConn, ok := conn.(*tls.Conn); ok {
					_ = tlsConn.HandshakeContext(context.Background())
				}
				_ = conn.Close()
			}()
		}
	}()
	return listener.Addr().String()
}

// issueLeafViaCA signs a leaf with the provided self-signed CA material.
func issueLeafViaCA(t *testing.T, ca tls.Certificate, commonName string, dnsNames []string) tls.Certificate {
	t.Helper()
	caCert, err := x509.ParseCertificate(ca.Certificate[0])
	assert.NilError(t, err)
	caKey, ok := ca.PrivateKey.(*ecdsa.PrivateKey)
	assert.Assert(t, ok)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	assert.NilError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano() + 1),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     dnsNames,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, caCert, &key.PublicKey, caKey)
	assert.NilError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	assert.NilError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	assert.NilError(t, err)
	return cert
}

func TestInternalHTTPSConfigServesWithoutClientCerts(t *testing.T) {
	leaf := selfSignedLeaf(t, "node", []string{"node.test"})
	provider := transport.NewDynamicTLSProvider(leaf, nil, nil, true)
	cfg := internalHTTPSConfig(provider)
	assert.Equal(t, cfg.ClientAuth, tls.NoClientCert)
	assert.Assert(t, cfg.GetCertificate != nil)
	assert.Assert(t, cfg.GetConfigForClient == nil)
}
