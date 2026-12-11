package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/disaster37/go-raft/config"
	raftk8s "github.com/disaster37/go-raft/k8s"
	"github.com/disaster37/go-raft/keyring"
	"github.com/disaster37/go-raft/pki"
	"github.com/disaster37/go-raft/storage"
	"github.com/webcenter-fr/gohookbridge/internal/repository"
	"k8s.io/client-go/kubernetes"
)

// raftBootstrapImportOptions is the operator-supplied input for the generated
// dual-trust managed-CA import.
type raftBootstrapImportOptions struct {
	Namespace      string
	Secret         string
	LegacyCAPath   string
	LegacyCASHA256 string
	ClusterID      string
	Generation     uint64
	AtRestKeyFile  string
	CACommonName   string
	Organization   string
	CAValidity     time.Duration
	Now            time.Time
}

// raftBootstrapImportSummary is the only output of the import. It carries
// metadata and public fingerprints, never tokens, PEM, or sealed key material.
type raftBootstrapImportSummary struct {
	Namespace         string
	Secret            string
	ClusterID         string
	Generation        uint64
	BootstrapState    string
	LegacyFingerprint string
	NewCAFingerprint  string
	NewCASubject      string
	BundleFingerprint string
	Phase             string
	Term              uint64
	Index             uint64
	Digest            string
	KeyCount          int
	ActiveKeyID       string
	CAKeyEmpty        bool
}

// runRaftBootstrapImport validates the public legacy CA, requires a real KEK
// file, and asks go-raft v1.1.2 to create the initial two-key STAGED Secret.
// Existing Secrets of any kind are refused by the provider itself.
func runRaftBootstrapImport(ctx context.Context, client kubernetes.Interface, opts raftBootstrapImportOptions) (*raftBootstrapImportSummary, error) {
	if client == nil {
		return nil, errors.New("raft bootstrap import requires a Kubernetes clientset")
	}
	if opts.Namespace == "" || opts.Secret == "" {
		return nil, errors.New("raft bootstrap import requires a namespace and Secret name")
	}
	if opts.ClusterID == "" {
		return nil, errors.New("raft bootstrap import requires a cluster ID")
	}
	if opts.Generation == 0 {
		return nil, errors.New("raft bootstrap import requires a non-zero generation")
	}
	if opts.AtRestKeyFile == "" {
		return nil, errors.New("raft bootstrap import requires a real KEK file; a nil sealer would store the new private key in plaintext")
	}

	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	legacyPEM, err := os.ReadFile(opts.LegacyCAPath)
	if err != nil {
		return nil, fmt.Errorf("read legacy CA certificate: %w", err)
	}
	legacyCert, err := parseLegacyCACertificate(legacyPEM, opts.LegacyCASHA256, now)
	if err != nil {
		return nil, err
	}
	sealer, err := storage.LoadAESGCMKeeper(opts.AtRestKeyFile, repository.AtRestAAD)
	if err != nil {
		return nil, fmt.Errorf("at-rest key file: %w", err)
	}
	if sealer == nil {
		return nil, errors.New("raft bootstrap import requires a non-nil sealer")
	}

	commonName := opts.CACommonName
	if commonName == "" {
		commonName = "raft-ca"
	}
	organization := opts.Organization
	if organization == "" {
		organization = "gohookbridge-raft"
	}
	validity := opts.CAValidity
	if validity <= 0 {
		validity = 30 * 365 * 24 * time.Hour
	}

	token, err := randomHex(32)
	if err != nil {
		return nil, fmt.Errorf("generate bootstrap token: %w", err)
	}

	provider := raftk8s.NewSecretBootstrapProvider(raftk8s.SecretBootstrapConfig{
		Clientset:                client,
		Namespace:                opts.Namespace,
		SecretName:               opts.Secret,
		CACommonName:             commonName,
		Organization:             organization,
		CAValidity:               validity,
		PKIMode:                  config.PKIModeSharedCA,
		Sealer:                   sealer,
		AdditionalTrustAnchorPEM: legacyPEM,
	})
	material, err := provider.ImportGeneratedBootstrap(ctx, pki.ClusterIdentity{
		ClusterID:      opts.ClusterID,
		BootstrapToken: token,
		BootstrapState: "ready",
		Generation:     opts.Generation,
	})
	if err != nil {
		return nil, err
	}
	if material == nil {
		return nil, errors.New("raft bootstrap import returned no material")
	}
	if len(material.CAKeyPEM) != 0 {
		return nil, errors.New("raft bootstrap import produced a raw ca.key while the active key must be trust-only during STAGED")
	}

	var kr keyring.TLSKeyring
	if len(material.KeyringJSON) == 0 {
		return nil, errors.New("raft bootstrap import produced no structured keyring.json")
	}
	if err := json.Unmarshal(material.KeyringJSON, &kr); err != nil {
		return nil, fmt.Errorf("decode imported keyring: %w", err)
	}
	if err := kr.Validate(); err != nil {
		return nil, fmt.Errorf("validate imported keyring: %w", err)
	}
	phase := string(kr.Phase())
	if phase != string(keyring.PhaseStaged) {
		return nil, fmt.Errorf("imported keyring phase is %q, want %q", phase, keyring.PhaseStaged)
	}
	if len(kr.Keys) != 2 {
		return nil, fmt.Errorf("imported keyring has %d keys, want 2", len(kr.Keys))
	}

	var (
		newCA        *keyring.TLSKey
		legacyAnchor *keyring.TLSKey
	)
	for _, key := range kr.Keys {
		if key == nil {
			continue
		}
		if key.TrustOnly {
			legacyAnchor = key
			continue
		}
		newCA = key
	}
	if newCA == nil || legacyAnchor == nil {
		return nil, errors.New("imported keyring must contain exactly one trust-only legacy anchor and one full managed CA key")
	}
	newCACert, err := newCA.ParseCert()
	if err != nil {
		return nil, fmt.Errorf("parse generated CA certificate: %w", err)
	}
	if !newCACert.IsCA {
		return nil, errors.New("generated managed key is not a CA")
	}
	if string(material.CACertPEM) != string(legacyAnchor.CertPEM) {
		return nil, errors.New("imported active certificate is not the legacy trust anchor during STAGED")
	}
	expectedFingerprint, err := normalizeSHA256Fingerprint(opts.LegacyCASHA256)
	if err != nil {
		return nil, fmt.Errorf("legacy CA fingerprint: %w", err)
	}
	if certificateSHA256(legacyCert) != expectedFingerprint {
		return nil, errors.New("legacy CA certificate changed during import")
	}

	return &raftBootstrapImportSummary{
		Namespace:         opts.Namespace,
		Secret:            opts.Secret,
		ClusterID:         material.ClusterID,
		Generation:        material.Generation,
		BootstrapState:    material.BootstrapState,
		LegacyFingerprint: certificateSHA256(legacyCert),
		NewCAFingerprint:  certificateSHA256(newCACert),
		NewCASubject:      newCACert.Subject.String(),
		BundleFingerprint: sha256Hex(material.TrustBundlePEM),
		Phase:             phase,
		Term:              material.KeyringTerm,
		Index:             material.KeyringIndex,
		Digest:            material.KeyringDigest,
		KeyCount:          len(kr.Keys),
		ActiveKeyID:       kr.ActiveKeyID,
		CAKeyEmpty:        len(material.CAKeyPEM) == 0,
	}, nil
}

// parseLegacyCACertificate enforces exactly one currently valid CA certificate
// whose SHA-256 matches the operator-supplied fingerprint.
func parseLegacyCACertificate(certPEM []byte, expectedFingerprint string, now time.Time) (*x509.Certificate, error) {
	expected, err := normalizeSHA256Fingerprint(expectedFingerprint)
	if err != nil {
		return nil, fmt.Errorf("legacy CA fingerprint: %w", err)
	}
	var certs []*x509.Certificate
	for rest := certPEM; len(rest) > 0; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse legacy CA certificate: %w", err)
		}
		certs = append(certs, cert)
	}
	if len(certs) != 1 {
		return nil, fmt.Errorf("legacy CA file must contain exactly one certificate, found %d", len(certs))
	}
	cert := certs[0]
	if now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
		return nil, fmt.Errorf("legacy CA certificate is not currently valid (NotBefore %s, NotAfter %s)",
			cert.NotBefore.UTC().Format(time.RFC3339), cert.NotAfter.UTC().Format(time.RFC3339))
	}
	if !cert.IsCA {
		return nil, errors.New("legacy certificate is not a CA")
	}
	if got := certificateSHA256(cert); got != expected {
		return nil, fmt.Errorf("legacy CA SHA-256 mismatch: got %s, want %s", got, expected)
	}
	return cert, nil
}

// normalizeSHA256Fingerprint accepts the OpenSSL colon form and a plain hex
// digest, case-insensitively, and returns lowercase hex.
func normalizeSHA256Fingerprint(fingerprint string) (string, error) {
	normalized := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(fingerprint), ":", ""))
	if len(normalized) != sha256.Size*2 {
		return "", fmt.Errorf("must be a 64-character hex SHA-256, got %d characters", len(normalized))
	}
	if _, err := hex.DecodeString(normalized); err != nil {
		return "", fmt.Errorf("must be a hex SHA-256: %w", err)
	}
	return normalized, nil
}

// certificateSHA256 returns the lowercase hex SHA-256 of the DER certificate.
func certificateSHA256(cert *x509.Certificate) string {
	return sha256Hex(cert.Raw)
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// formatRaftBootstrapImportSummary prints only metadata and public
// fingerprints. It never prints a token, PEM, sealed key, or the KEK.
func formatRaftBootstrapImportSummary(summary *raftBootstrapImportSummary) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Imported managed Raft bootstrap Secret %s/%s.\n", summary.Namespace, summary.Secret)
	fmt.Fprintf(&out, "cluster-id: %s\n", summary.ClusterID)
	fmt.Fprintf(&out, "generation: %d\n", summary.Generation)
	fmt.Fprintf(&out, "bootstrap-state: %s\n", summary.BootstrapState)
	fmt.Fprintf(&out, "keyring: phase=%s term=%d index=%d keys=%d active=%s\n",
		summary.Phase, summary.Term, summary.Index, summary.KeyCount, summary.ActiveKeyID)
	fmt.Fprintf(&out, "keyring-digest: %s\n", summary.Digest)
	fmt.Fprintf(&out, "legacy-ca-sha256: %s\n", summary.LegacyFingerprint)
	fmt.Fprintf(&out, "new-ca-sha256: %s\n", summary.NewCAFingerprint)
	fmt.Fprintf(&out, "new-ca-subject: %s\n", summary.NewCASubject)
	fmt.Fprintf(&out, "ca-bundle-sha256: %s\n", summary.BundleFingerprint)
	if summary.CAKeyEmpty {
		out.WriteString("ca.key: empty (STAGED trust-only active key)\n")
	}
	out.WriteString("No private key, token, PEM, or KEK material was printed.\n")
	return out.String()
}
