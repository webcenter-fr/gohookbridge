package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/disaster37/go-raft/storage"
	"gotest.tools/v3/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func testCertificate(t *testing.T, template *x509.Certificate) []byte {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	assert.NilError(t, err)
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	assert.NilError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestParseLegacyCACertificate(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	valid := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "legacy-raft-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	validPEM := testCertificate(t, valid)
	validCert, err := x509.ParseCertificate(mustPEM(t, validPEM).Bytes)
	assert.NilError(t, err)
	fingerprint := certificateSHA256(validCert)

	t.Run("valid CA with colon-form fingerprint", func(t *testing.T) {
		colon := strings.ToUpper(strings.Join(splitEvery(fingerprint, 2), ":"))
		got, err := parseLegacyCACertificate(validPEM, colon, now)
		assert.NilError(t, err)
		assert.Equal(t, certificateSHA256(got), fingerprint)
	})

	t.Run("fingerprint mismatch", func(t *testing.T) {
		_, err := parseLegacyCACertificate(validPEM, strings.Repeat("0", 64), now)
		assert.Assert(t, err != nil)
		assert.ErrorContains(t, err, "SHA-256 mismatch")
	})

	t.Run("expired certificate", func(t *testing.T) {
		expired := *valid
		expired.NotBefore = now.Add(-48 * time.Hour)
		expired.NotAfter = now.Add(-24 * time.Hour)
		expiredPEM := testCertificate(t, &expired)
		expiredCert, err := x509.ParseCertificate(mustPEM(t, expiredPEM).Bytes)
		assert.NilError(t, err)
		_, err = parseLegacyCACertificate(expiredPEM, certificateSHA256(expiredCert), now)
		assert.Assert(t, err != nil)
		assert.ErrorContains(t, err, "not currently valid")
	})

	t.Run("non-CA certificate", func(t *testing.T) {
		leaf := *valid
		leaf.IsCA = false
		leaf.KeyUsage = x509.KeyUsageDigitalSignature
		leafPEM := testCertificate(t, &leaf)
		leafCert, err := x509.ParseCertificate(mustPEM(t, leafPEM).Bytes)
		assert.NilError(t, err)
		_, err = parseLegacyCACertificate(leafPEM, certificateSHA256(leafCert), now)
		assert.Assert(t, err != nil)
		assert.ErrorContains(t, err, "not a CA")
	})

	t.Run("multiple certificates", func(t *testing.T) {
		two := append(append([]byte(nil), validPEM...), validPEM...)
		_, err := parseLegacyCACertificate(two, fingerprint, now)
		assert.Assert(t, err != nil)
		assert.ErrorContains(t, err, "exactly one certificate")
	})

	t.Run("malformed fingerprint", func(t *testing.T) {
		_, err := parseLegacyCACertificate(validPEM, "not-hex", now)
		assert.Assert(t, err != nil)
		assert.ErrorContains(t, err, "SHA-256")
	})
}

func TestRunRaftBootstrapImportCreatesStructuredSecret(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	caPEM := testCertificate(t, &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "legacy-raft-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	})
	caPath := filepath.Join(t.TempDir(), "legacy-ca.pem")
	assert.NilError(t, os.WriteFile(caPath, caPEM, 0o600))
	cert, err := x509.ParseCertificate(mustPEM(t, caPEM).Bytes)
	assert.NilError(t, err)
	fingerprint := certificateSHA256(cert)

	kekPath := filepath.Join(t.TempDir(), "key.json")
	assert.NilError(t, storage.GenerateKeyFile(kekPath))

	const ns, secret = "gohookbridge", "managed"
	client := fake.NewSimpleClientset()
	summary, err := runRaftBootstrapImport(context.Background(), client, raftBootstrapImportOptions{
		Namespace:      ns,
		Secret:         secret,
		LegacyCAPath:   caPath,
		LegacyCASHA256: fingerprint,
		ClusterID:      "0123456789abcdef0123456789abcdef",
		Generation:     3,
		AtRestKeyFile:  kekPath,
		Now:            now,
	})
	assert.NilError(t, err)
	assert.Equal(t, summary.Phase, "staged")
	assert.Equal(t, summary.KeyCount, 2)
	assert.Assert(t, summary.CAKeyEmpty, "the STAGED active trust-only key must leave ca.key empty")
	assert.Equal(t, summary.LegacyFingerprint, fingerprint)
	assert.Assert(t, summary.NewCAFingerprint != fingerprint, "the managed CA must be a distinct certificate")

	created, err := client.CoreV1().Secrets(ns).Get(context.Background(), secret, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Assert(t, len(created.Data["keyring.json"]) > 0, "the structured keyring must be stored")
	assert.Assert(t, len(created.Data["ca-bundle.crt"]) > 0, "the dual-trust bundle must be stored")
	assert.Assert(t, len(created.Data["ca.key"]) == 0, "STAGED must not publish a raw ca.key")
	assert.Assert(t, len(created.Data["bootstrap-token"]) > 0, "the generated bootstrap token is stored in the Secret")
	assert.Assert(t, !strings.Contains(string(created.Data["keyring.json"]), "\"key_pem\":\"-----BEGIN"), "the private key must be sealed, never plaintext")

	assert.NilError(t, requireImportedBootstrapSecret(context.Background(), client, ns, secret),
		"the admission guard must accept the structured generated import")

	// A resumed import must refuse even an identity-matching existing Secret.
	_, err = runRaftBootstrapImport(context.Background(), client, raftBootstrapImportOptions{
		Namespace:      ns,
		Secret:         secret,
		LegacyCAPath:   caPath,
		LegacyCASHA256: fingerprint,
		ClusterID:      "0123456789abcdef0123456789abcdef",
		Generation:     3,
		AtRestKeyFile:  kekPath,
		Now:            now,
	})
	assert.Assert(t, err != nil)
	assert.ErrorContains(t, err, "refusing to import over existing secret")

	// A non-KEK file fails before any Secret is created.
	garbageKEK := filepath.Join(t.TempDir(), "garbage.json")
	assert.NilError(t, os.WriteFile(garbageKEK, []byte("not a key file"), 0o600))
	_, err = runRaftBootstrapImport(context.Background(), fake.NewSimpleClientset(), raftBootstrapImportOptions{
		Namespace:      ns,
		Secret:         secret,
		LegacyCAPath:   caPath,
		LegacyCASHA256: fingerprint,
		ClusterID:      "id",
		Generation:     3,
		AtRestKeyFile:  garbageKEK,
		Now:            now,
	})
	assert.Assert(t, err != nil)
	assert.ErrorContains(t, err, "at-rest key file")
}

func TestFormatRaftBootstrapImportSummaryOmitsSecretMaterial(t *testing.T) {
	out := formatRaftBootstrapImportSummary(&raftBootstrapImportSummary{
		Namespace:         "gohookbridge",
		Secret:            "managed",
		ClusterID:         "id",
		Generation:        3,
		BootstrapState:    "ready",
		LegacyFingerprint: "aa",
		NewCAFingerprint:  "bb",
		NewCASubject:      "CN=raft-ca",
		BundleFingerprint: "cc",
		Phase:             "staged",
		Term:              1,
		Index:             0,
		Digest:            "dd",
		KeyCount:          2,
		ActiveKeyID:       "raft-trust-00",
		CAKeyEmpty:        true,
	})
	for _, forbidden := range []string{"BEGIN", "PRIVATE KEY", "bootstrap-token:", "sealed"} {
		assert.Assert(t, !strings.Contains(out, forbidden), "summary must not contain %q:\n%s", forbidden, out)
	}
	assert.Assert(t, strings.Contains(out, "phase=staged"))
	assert.Assert(t, strings.Contains(out, "ca.key: empty"))
}

func mustPEM(t *testing.T, raw []byte) *pem.Block {
	t.Helper()
	block, _ := pem.Decode(raw)
	assert.Assert(t, block != nil, "expected a PEM block")
	return block
}

func splitEvery(s string, n int) []string {
	var out []string
	for len(s) > n {
		out = append(out, s[:n])
		s = s[n:]
	}
	if s != "" {
		out = append(out, s)
	}
	return out
}
