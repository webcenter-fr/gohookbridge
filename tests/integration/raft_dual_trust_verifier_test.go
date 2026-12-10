package integration_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

// dualTrustProbeTimeout bounds the TCP/TLS handshake of one probe.
const dualTrustProbeTimeout = 5 * time.Second

// dualTrustTrust is the public verification material for one phase: the CA
// pool plus, for self-signed managed keyrings, the exact certificates that
// upstream pins (self-signed verification deliberately ignores DNS SANs).
type dualTrustTrust struct {
	roots      *x509.CertPool
	selfSigned []*x509.Certificate
}

// tlsProbeVerdict is the peer's answer about the presented client certificate.
// A nil probe error is required for it to be meaningful.
type tlsProbeVerdict struct {
	Accepted bool
	Version  uint16
	// Reason explains a rejection: the TLS alert or the close the probe saw.
	Reason string
}

func (v tlsProbeVerdict) String() string {
	if v.Accepted {
		return fmt.Sprintf("accepted over %s", tls.VersionName(v.Version))
	}
	if v.Version == 0 {
		return "rejected during the handshake: " + v.Reason
	}
	return fmt.Sprintf("rejected over %s: %s", tls.VersionName(v.Version), v.Reason)
}

// probeFreshTLS performs one fresh handshake and returns the peer's verdict on
// the presented client certificate.
//
// The probe is capped at TLS 1.2 on purpose. TLS 1.3 verifies the client
// certificate only after the client Finished, so Dial returns as soon as the
// client is done and a rejection arrives later as a fatal alert; a Dial
// followed by an immediate Close reports a rejected leaf as accepted. At
// TLS 1.2 the server verifies the client certificate inside the handshake, so
// Dial success positively means accepted and a certificate alert positively
// means rejected, with no post-handshake ambiguity (and no extra latency that
// could race an in-band rotation). The server certificate is still verified
// against the current trust material on every port.
//
// A nil error means the verdict is an answer about the client certificate. A
// non-nil error means the probe was inconclusive (connection refused, timeout,
// untrusted server certificate, ...) and is never counted as either acceptance
// or rejection.
func probeFreshTLS(ctx context.Context, addr, serverName string, client tls.Certificate, trust dualTrustTrust) (tlsProbeVerdict, error) {
	cfg := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		MaxVersion:   tls.VersionTLS12,
		RootCAs:      trust.roots,
		Certificates: []tls.Certificate{client},
	}
	// Mirror go-raft's provider: always present the source leaf, even when it
	// does not match the server's advertised CA list. Without this, crypto/tls
	// may decline to send any certificate and the peer reports a generic
	// "certificate required"/"handshake failure" instead of refusing the leaf.
	cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		return &client, nil
	}
	if len(trust.selfSigned) > 0 {
		// Mirror go-raft's self-signed contract: exact-certificate pinning,
		// no DNS SAN check.
		// #nosec G402 -- verification is the exact-pin callback below.
		cfg.InsecureSkipVerify = true
		cfg.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return fmt.Errorf("peer presented no certificate")
			}
			leaf, err := x509.ParseCertificate(rawCerts[0])
			if err != nil {
				return err
			}
			now := time.Now()
			for _, pin := range trust.selfSigned {
				if bytes.Equal(pin.Raw, leaf.Raw) {
					if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
						return fmt.Errorf("pinned certificate is not currently valid")
					}
					return nil
				}
			}
			return fmt.Errorf("presented self-signed certificate is not pinned")
		}
	} else {
		cfg.ServerName = serverName
	}
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: dualTrustProbeTimeout}, Config: cfg}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		if reason, rejected := classifyClientCertificateRejection(err); rejected {
			return tlsProbeVerdict{Reason: reason}, nil
		}
		return tlsProbeVerdict{}, fmt.Errorf("handshake: %w", err)
	}
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		_ = conn.Close()
		return tlsProbeVerdict{}, fmt.Errorf("dial %s returned %T, not *tls.Conn", addr, conn)
	}
	defer func() { _ = tlsConn.Close() }()
	return tlsProbeVerdict{Accepted: true, Version: tlsConn.ConnectionState().Version}, nil
}

// RFC 8446 alert codes that indicate the peer refused the client certificate.
// crypto/tls exports AlertError but not the individual code constants.
const (
	alertBadCertificate         = 42
	alertUnsupportedCertificate = 43
	alertCertificateRevoked     = 44
	alertCertificateExpired     = 45
	alertCertificateUnknown     = 46
	alertUnknownCA              = 48
	alertAccessDenied           = 49
	alertCertificateRequired    = 116
)

// clientCertificateAlertMessages maps the received alert text to the same
// codes. Received alerts surface as a net.OpError whose Err is crypto/tls's
// unexported alert type, so the message is the stable public representation.
var clientCertificateAlertMessages = func() map[string]struct{} {
	alerts := []uint8{
		alertBadCertificate,
		alertUnsupportedCertificate,
		alertCertificateRevoked,
		alertCertificateExpired,
		alertCertificateUnknown,
		alertUnknownCA,
		alertAccessDenied,
		alertCertificateRequired,
	}
	messages := make(map[string]struct{}, len(alerts))
	for _, alert := range alerts {
		messages[tls.AlertError(alert).Error()] = struct{}{}
	}
	return messages
}()

// classifyClientCertificateRejection recognises the peer refusing the client
// certificate: an explicit certificate alert, or a close during the handshake.
// Any other failure stays inconclusive.
func classifyClientCertificateRejection(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "remote error" && opErr.Err != nil {
		if _, known := clientCertificateAlertMessages[opErr.Err.Error()]; known {
			return err.Error(), true
		}
		return "", false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) {
		return "peer closed the connection during/after the handshake", true
	}
	return "", false
}

// raftKeyringStatus mirrors the authenticated keyring metadata returned by
// GET /api/raft/status. It intentionally contains no key or certificate
// material.
type raftKeyringStatus struct {
	Enabled           bool   `json:"enabled"`
	Term              uint64 `json:"term"`
	AppliedIndex      uint64 `json:"applied_index"`
	Digest            string `json:"digest,omitempty"`
	ActiveKeyID       string `json:"active_key_id,omitempty"`
	PresentationKeyID string `json:"presentation_key_id,omitempty"`
	Phase             string `json:"phase,omitempty"`
	KeyCount          int    `json:"key_count"`
	InstallError      string `json:"install_error,omitempty"`
	RecoveryReadError string `json:"recovery_read_error,omitempty"`
}

// dualTrustPhase is the read-only verifier's expected live phase. It never
// changes cluster state; it only selects the assertions.
type dualTrustPhase string

const (
	// dualTrustReport prints the observed state and runs the identity matrix
	// without asserting a phase.
	dualTrustReport dualTrustPhase = "report"
	// dualTrustStaged expects STAGED with two keys and legacy-leaf acceptance.
	dualTrustStaged dualTrustPhase = "staged"
	// dualTrustActiveDual expects ACTIVE_DUAL with two keys and legacy-leaf
	// acceptance.
	dualTrustActiveDual dualTrustPhase = "active-dual"
	// dualTrustPostPrune expects a settled single key and legacy-leaf rejection.
	dualTrustPostPrune dualTrustPhase = "post-prune"
)

func parseDualTrustPhase(raw string) (dualTrustPhase, error) {
	switch strings.TrimSpace(raw) {
	case "", string(dualTrustReport):
		return dualTrustReport, nil
	case string(dualTrustStaged):
		return dualTrustStaged, nil
	case string(dualTrustActiveDual):
		return dualTrustActiveDual, nil
	case string(dualTrustPostPrune):
		return dualTrustPostPrune, nil
	default:
		return "", fmt.Errorf("invalid RAFT_DUAL_TRUST_PHASE %q: expected report, staged, active-dual or post-prune", raw)
	}
}

// dualTrustExpectation is the assertion set for one phase.
type dualTrustExpectation struct {
	phase                string // keyring phase; empty means report-only
	keyCount             int
	presentationIsActive bool
	requireLegacy        bool
	legacyAccepted       bool
}

func expectationFor(phase dualTrustPhase) dualTrustExpectation {
	switch phase {
	case dualTrustStaged:
		return dualTrustExpectation{phase: "staged", keyCount: 2, requireLegacy: true, legacyAccepted: true}
	case dualTrustActiveDual:
		return dualTrustExpectation{phase: "active-dual", keyCount: 2, presentationIsActive: true, requireLegacy: true, legacyAccepted: true}
	case dualTrustPostPrune:
		return dualTrustExpectation{phase: "stable", keyCount: 1, presentationIsActive: true, requireLegacy: true, legacyAccepted: false}
	case dualTrustReport:
		return dualTrustExpectation{}
	default:
		return dualTrustExpectation{}
	}
}

// nodeKeyringView pairs one node's identity with its keyring metadata.
type nodeKeyringView struct {
	nodeID  string
	keyring raftKeyringStatus
}

// checkKeyringConvergence reports the first difference across nodes. Every
// configured voter must report the same committed tuple; a mixed tuple is a
// migration stop condition.
func checkKeyringConvergence(views []nodeKeyringView) error {
	if len(views) == 0 {
		return fmt.Errorf("no keyring views to compare")
	}
	ordered := append([]nodeKeyringView(nil), views...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].nodeID < ordered[j].nodeID })
	base := ordered[0]
	if base.keyring.Digest == "" {
		return fmt.Errorf("node %s reports an empty keyring digest", base.nodeID)
	}
	for _, view := range ordered[1:] {
		switch {
		case view.keyring.Term != base.keyring.Term:
			return fmt.Errorf("keyring term diverged: %s=%d %s=%d", base.nodeID, base.keyring.Term, view.nodeID, view.keyring.Term)
		case view.keyring.AppliedIndex != base.keyring.AppliedIndex:
			return fmt.Errorf("keyring applied index diverged: %s=%d %s=%d", base.nodeID, base.keyring.AppliedIndex, view.nodeID, view.keyring.AppliedIndex)
		case view.keyring.Digest != base.keyring.Digest:
			return fmt.Errorf("keyring digest diverged: %s=%s %s=%s", base.nodeID, base.keyring.Digest, view.nodeID, view.keyring.Digest)
		case view.keyring.Phase != base.keyring.Phase:
			return fmt.Errorf("keyring phase diverged: %s=%q %s=%q", base.nodeID, base.keyring.Phase, view.nodeID, view.keyring.Phase)
		case view.keyring.KeyCount != base.keyring.KeyCount:
			return fmt.Errorf("keyring key count diverged: %s=%d %s=%d", base.nodeID, base.keyring.KeyCount, view.nodeID, view.keyring.KeyCount)
		case view.keyring.ActiveKeyID != base.keyring.ActiveKeyID:
			return fmt.Errorf("active key id diverged: %s=%s %s=%s", base.nodeID, base.keyring.ActiveKeyID, view.nodeID, view.keyring.ActiveKeyID)
		case view.keyring.PresentationKeyID != base.keyring.PresentationKeyID:
			return fmt.Errorf("presentation key id diverged: %s=%s %s=%s", base.nodeID, base.keyring.PresentationKeyID, view.nodeID, view.keyring.PresentationKeyID)
		case view.keyring.InstallError != "" || view.keyring.RecoveryReadError != "":
			return fmt.Errorf("node %s reports keyring errors: install=%q recovery=%q", view.nodeID, view.keyring.InstallError, view.keyring.RecoveryReadError)
		}
	}
	if base.keyring.InstallError != "" || base.keyring.RecoveryReadError != "" {
		return fmt.Errorf("node %s reports keyring errors: install=%q recovery=%q", base.nodeID, base.keyring.InstallError, base.keyring.RecoveryReadError)
	}
	return nil
}

// checkKeyringExpectation validates one node against the selected phase.
func checkKeyringExpectation(nodeID string, keyring raftKeyringStatus, expected dualTrustExpectation) error {
	if !keyring.Enabled {
		return fmt.Errorf("node %s has no managed keyring; the phase verifier requires managed TLS", nodeID)
	}
	if expected.phase == "" {
		return nil
	}
	if keyring.Phase != expected.phase {
		return fmt.Errorf("node %s keyring phase=%q, expected %q", nodeID, keyring.Phase, expected.phase)
	}
	if keyring.KeyCount != expected.keyCount {
		return fmt.Errorf("node %s keyring key_count=%d, expected %d", nodeID, keyring.KeyCount, expected.keyCount)
	}
	if keyring.ActiveKeyID == "" || keyring.PresentationKeyID == "" {
		return fmt.Errorf("node %s must report both active and presentation key ids", nodeID)
	}
	if expected.presentationIsActive && keyring.PresentationKeyID != keyring.ActiveKeyID {
		return fmt.Errorf("node %s presentation key %q must equal active key %q", nodeID, keyring.PresentationKeyID, keyring.ActiveKeyID)
	}
	if expected.phase == "staged" && keyring.PresentationKeyID == keyring.ActiveKeyID {
		return fmt.Errorf("node %s STAGED must present the pending key, not the active key", nodeID)
	}
	if keyring.InstallError != "" || keyring.RecoveryReadError != "" {
		return fmt.Errorf("node %s keyring errors: install=%q recovery=%q", nodeID, keyring.InstallError, keyring.RecoveryReadError)
	}
	return nil
}

func TestParseDualTrustPhase(t *testing.T) {
	for raw, want := range map[string]dualTrustPhase{
		"":            dualTrustReport,
		"report":      dualTrustReport,
		"staged":      dualTrustStaged,
		"active-dual": dualTrustActiveDual,
		"post-prune":  dualTrustPostPrune,
	} {
		got, err := parseDualTrustPhase(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if got != want {
			t.Fatalf("parse %q = %q, want %q", raw, got, want)
		}
	}
	for _, raw := range []string{"stable", "prune", "STAGED"} {
		if _, err := parseDualTrustPhase(raw); err == nil {
			t.Fatalf("parse %q must fail", raw)
		}
	}
}

func TestCheckKeyringExpectation(t *testing.T) {
	staged := raftKeyringStatus{Enabled: true, Phase: "staged", KeyCount: 2, ActiveKeyID: "legacy", PresentationKeyID: "new", Digest: "d"}
	if err := checkKeyringExpectation("n0", staged, expectationFor(dualTrustStaged)); err != nil {
		t.Fatalf("valid STAGED rejected: %v", err)
	}
	if err := checkKeyringExpectation("n0", staged, expectationFor(dualTrustActiveDual)); err == nil {
		t.Fatal("STAGED must fail the ACTIVE_DUAL expectation")
	}
	active := raftKeyringStatus{Enabled: true, Phase: "active-dual", KeyCount: 2, ActiveKeyID: "new", PresentationKeyID: "new", Digest: "d"}
	if err := checkKeyringExpectation("n0", active, expectationFor(dualTrustActiveDual)); err != nil {
		t.Fatalf("valid ACTIVE_DUAL rejected: %v", err)
	}
	if err := checkKeyringExpectation("n0", active, expectationFor(dualTrustPostPrune)); err == nil {
		t.Fatal("ACTIVE_DUAL must fail the post-prune expectation")
	}
	settled := raftKeyringStatus{Enabled: true, Phase: "stable", KeyCount: 1, ActiveKeyID: "new", PresentationKeyID: "new", Digest: "d"}
	if err := checkKeyringExpectation("n0", settled, expectationFor(dualTrustPostPrune)); err != nil {
		t.Fatalf("valid post-prune state rejected: %v", err)
	}
	if err := checkKeyringExpectation("n0", raftKeyringStatus{}, expectationFor(dualTrustReport)); err == nil {
		t.Fatal("a missing managed keyring must fail")
	}
}

func TestCheckKeyringConvergence(t *testing.T) {
	base := nodeKeyringView{nodeID: "n0", keyring: raftKeyringStatus{
		Enabled: true, Term: 2, AppliedIndex: 10, Digest: "d", Phase: "staged",
		ActiveKeyID: "legacy", PresentationKeyID: "new", KeyCount: 2,
	}}
	same := nodeKeyringView{nodeID: "n1", keyring: base.keyring}
	if err := checkKeyringConvergence([]nodeKeyringView{base, same}); err != nil {
		t.Fatalf("identical tuples rejected: %v", err)
	}
	diverged := same
	diverged.keyring.Digest = "other"
	if err := checkKeyringConvergence([]nodeKeyringView{base, diverged}); err == nil {
		t.Fatal("digest divergence must fail")
	}
	empty := nodeKeyringView{nodeID: "n2"}
	if err := checkKeyringConvergence([]nodeKeyringView{empty, empty}); err == nil {
		t.Fatal("an empty digest must fail")
	}
}

// testCA is a throwaway certificate authority for the local probe tests.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestCA(t *testing.T, name string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA certificate: %v", err)
	}
	return &testCA{cert: cert, key: key}
}

func (ca *testCA) pool(t *testing.T) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	return pool
}

func (ca *testCA) issue(t *testing.T, commonName string, serial int64, server bool) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	if server {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		tmpl.DNSNames = []string{"localhost"}
		tmpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	} else {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatalf("create leaf certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// startTestTLSServer serves TLS 1.2+ and records the negotiated version. It
// never writes application bytes, mirroring the Raft listener.
func startTestTLSServer(t *testing.T, serverCert tls.Certificate, clientCAs *x509.CertPool, clientAuth tls.ClientAuthType) (string, chan uint16) {
	t.Helper()
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	versions := make(chan uint16, 16)
	cfg := &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   clientAuth,
		ClientCAs:    clientCAs,
		MinVersion:   tls.VersionTLS12,
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				tlsConn := tls.Server(conn, cfg)
				handshakeErr := tlsConn.HandshakeContext(context.Background())
				versions <- tlsConn.ConnectionState().Version
				if handshakeErr != nil {
					return
				}
				_, _ = io.Copy(io.Discard, tlsConn)
			}(conn)
		}
	}()
	return listener.Addr().String(), versions
}

// TestProbeFreshTLSDetectsClientCertRejection is the regression for the
// post-prune verifier false positive: under TLS 1.3 the server verifies the
// client certificate after the client Finished, so Dial+Close reports a
// rejected leaf as accepted. The probe caps at TLS 1.2, where the verdict is
// part of the handshake, and must positively report acceptance while the
// legacy anchor exists and rejection once it is pruned.
func TestProbeFreshTLSDetectsClientCertRejection(t *testing.T) {
	legacyCA := newTestCA(t, "legacy-ca")
	newCA := newTestCA(t, "new-ca")
	serverCert := newCA.issue(t, "server", 2, true)
	legacyLeaf := legacyCA.issue(t, "legacy-node", 3, false)
	newLeaf := newCA.issue(t, "new-node", 4, false)

	dualPool := legacyCA.pool(t)
	dualPool.AddCert(newCA.cert)
	dualAddr, dualVersions := startTestTLSServer(t, serverCert, dualPool, tls.RequireAndVerifyClientCert)
	prunedAddr, prunedVersions := startTestTLSServer(t, serverCert, newCA.pool(t), tls.RequireAndVerifyClientCert)
	noClientCertAddr, _ := startTestTLSServer(t, serverCert, nil, tls.NoClientCert)

	trust := dualTrustTrust{roots: newCA.pool(t)}
	ctx := context.Background()

	verdict, err := probeFreshTLS(ctx, dualAddr, "localhost", legacyLeaf, trust)
	if err != nil {
		t.Fatalf("dual-trust probe: %v", err)
	}
	if !verdict.Accepted {
		t.Fatalf("dual trust must accept the legacy leaf, got %s", verdict)
	}
	if got := <-dualVersions; got != tls.VersionTLS12 {
		t.Fatalf("the probe must cap the client-certificate check at TLS 1.2, got %s", tls.VersionName(got))
	}

	verdict, err = probeFreshTLS(ctx, prunedAddr, "localhost", legacyLeaf, trust)
	if err != nil {
		t.Fatalf("post-prune probe must reach a verdict, not fail: %v", err)
	}
	if verdict.Accepted {
		t.Fatal("post-prune must reject the legacy leaf; a TLS 1.3 Dial+Close cannot see the post-handshake alert")
	}
	if verdict.Reason == "" {
		t.Fatal("a rejection must report the alert or close that proved it")
	}
	if got := <-prunedVersions; got != tls.VersionTLS12 {
		t.Fatalf("the rejection must be observed inside the TLS 1.2 handshake, got %s", tls.VersionName(got))
	}

	verdict, err = probeFreshTLS(ctx, prunedAddr, "localhost", newLeaf, trust)
	if err != nil {
		t.Fatalf("current-leaf probe: %v", err)
	}
	if !verdict.Accepted {
		t.Fatalf("post-prune must accept the current leaf, got %s", verdict)
	}

	// :3333 models the internal HTTPS listener: it requests no client
	// certificate, so the legacy leaf is neither trusted nor rejected. The
	// verifier must never claim a client-certificate verdict there.
	verdict, err = probeFreshTLS(ctx, noClientCertAddr, "localhost", legacyLeaf, trust)
	if err != nil {
		t.Fatalf("no-client-cert probe: %v", err)
	}
	if !verdict.Accepted {
		t.Fatalf("a listener that requests no client certificate must accept any leaf, got %s", verdict)
	}

	// An unreachable listener is inconclusive, never evidence of rejection.
	var closedListenConfig net.ListenConfig
	closed, err := closedListenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closedAddr := closed.Addr().String()
	_ = closed.Close()
	if _, err := probeFreshTLS(ctx, closedAddr, "localhost", legacyLeaf, trust); err == nil {
		t.Fatal("a refused connection must stay inconclusive, not become a rejection verdict")
	}
}
