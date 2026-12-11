//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

// F14: scripts/generate-raft-certs.sh emits per-ordinal leaves whose SANs
// cover the pod FQDN and the headless service FQDN.
func TestGenerateRaftCertsSANs(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl is not installed")
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	script := filepath.Join(repoRoot, "scripts", "generate-raft-certs.sh")
	if _, err := os.Stat(script); err != nil {
		t.Skipf("script not found: %v", err)
	}

	out := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, script,
		"--out", out,
		"--name", "gohookbridge",
		"--replicas", "2",
		"--headless", "gohookbridge-server-headless",
		"--namespace", "gohookbridge",
		"--cluster-domain", "cluster.local",
		"--validity-days", "30",
	)
	assert.NilError(t, cmd.Run(), "generate-raft-certs.sh failed")

	for ordinal := 0; ordinal < 2; ordinal++ {
		certPath := filepath.Join(out, string(rune('0'+ordinal)), "tls.crt")
		data, err := os.ReadFile(certPath)
		assert.NilError(t, err)
		block, _ := pem.Decode(data)
		assert.Assert(t, block != nil, "no PEM block in %s", certPath)
		cert, err := x509.ParseCertificate(block.Bytes)
		assert.NilError(t, err)

		wantPod := "gohookbridge-server-" + string(rune('0'+ordinal)) + ".gohookbridge-server-headless.gohookbridge.svc.cluster.local"
		wantHeadless := "gohookbridge-server-headless.gohookbridge.svc.cluster.local"
		assert.Assert(t, containsString(cert.DNSNames, wantPod), "leaf %d missing pod SAN %q (has %v)", ordinal, wantPod, cert.DNSNames)
		assert.Assert(t, containsString(cert.DNSNames, wantHeadless), "leaf %d missing headless SAN", ordinal)
	}

	// The node-set directory feeds the shared Secret.
	for _, name := range []string{"ca.crt", "0.crt", "0.key", "1.crt", "1.key", "gohookbridge-server-0.crt", "gohookbridge-server-0.key", "gohookbridge-server-1.crt", "gohookbridge-server-1.key"} {
		_, err := os.Stat(filepath.Join(out, "nodes", name))
		assert.NilError(t, err, "nodes/%s missing", name)
	}
}

func containsString(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// TestGenerateRaftCertsReusesCA proves --ca-cert/--ca-key signs new leaves with
// the supplied CA and rejects a mismatched pair before issuing anything.
func TestGenerateRaftCertsReusesCA(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	script := filepath.Join(repoRoot, "scripts", "generate-raft-certs.sh")

	caDir := t.TempDir()
	runCommand(t, caDir, "genrsa", "-out", "ca.key", "2048")
	runCommand(t, caDir, "req", "-x509", "-new", "-nodes", "-key", "ca.key", "-sha256",
		"-days", "30", "-subj", "/CN=existing-raft-ca", "-out", "ca.crt")

	out := t.TempDir()
	runScript(t, script,
		"--out", out,
		"--name", "gohookbridge",
		"--replicas", "1",
		"--headless", "gohookbridge-server-headless",
		"--namespace", "gohookbridge",
		"--ca-cert", filepath.Join(caDir, "ca.crt"),
		"--ca-key", filepath.Join(caDir, "ca.key"),
	)
	original, err := os.ReadFile(filepath.Join(caDir, "ca.crt"))
	assert.NilError(t, err)
	copied, err := os.ReadFile(filepath.Join(out, "ca.crt"))
	assert.NilError(t, err)
	assert.Assert(t, bytes.Equal(original, copied), "the supplied CA must be reused, not regenerated")

	// Mismatched CA/key pair fails before issuing leaves.
	otherDir := t.TempDir()
	runCommand(t, otherDir, "genrsa", "-out", "ca.key", "2048")
	runCommand(t, otherDir, "req", "-x509", "-new", "-nodes", "-key", "ca.key", "-sha256",
		"-days", "30", "-subj", "/CN=other-ca", "-out", "ca.crt")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, script,
		"--out", t.TempDir(),
		"--name", "gohookbridge",
		"--replicas", "1",
		"--headless", "gohookbridge-server-headless",
		"--namespace", "gohookbridge",
		"--ca-cert", filepath.Join(caDir, "ca.crt"),
		"--ca-key", filepath.Join(otherDir, "ca.key"),
	)
	assert.Assert(t, cmd.Run() != nil, "a mismatched CA/key pair must fail")
}

// TestImportBootstrapSecretScript proves the importer refuses overwrites,
// generates identity fields, and prints no key material.
func TestImportBootstrapSecretScript(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	script := filepath.Join(repoRoot, "scripts", "import-raft-bootstrap-secret.sh")

	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "kubectl.log")
	writeFakeKubectl(t, binDir, "import", logPath)
	caDir := t.TempDir()
	runCommand(t, caDir, "genrsa", "-out", "ca.key", "2048")
	runCommand(t, caDir, "req", "-x509", "-new", "-nodes", "-key", "ca.key", "-sha256",
		"-days", "30", "-subj", "/CN=import-ca", "-out", "ca.crt")

	out, err := runScriptWithOutput(t, binDir, script,
		"--namespace", "gohookbridge",
		"--secret", "gohookbridge-server-raft-keyring",
		"--ca-cert", filepath.Join(caDir, "ca.crt"),
		"--ca-key", filepath.Join(caDir, "ca.key"),
		"--generation", "2",
	)
	assert.NilError(t, err)
	assert.Assert(t, !strings.Contains(out, "PRIVATE KEY"), "the importer must not print key material")

	logged, err := os.ReadFile(logPath)
	assert.NilError(t, err)
	logText := string(logged)
	assert.Assert(t, strings.Contains(logText, "--from-literal=cluster-id="), "cluster identity is generated")
	assert.Assert(t, strings.Contains(logText, "--from-literal=bootstrap-token="), "bootstrap token is generated")
	assert.Assert(t, strings.Contains(logText, "--from-literal=generation=2"), "supplied generation is preserved")
	assert.Assert(t, strings.Contains(logText, "--from-file=ca.key="), "the CA key is imported once")

	// Existing Secret: refuse overwrite.
	writeFakeKubectl(t, binDir, "exists", logPath)
	_, err = runScriptWithOutput(t, binDir, script,
		"--namespace", "gohookbridge",
		"--secret", "gohookbridge-server-raft-keyring",
		"--ca-cert", filepath.Join(caDir, "ca.crt"),
		"--ca-key", filepath.Join(caDir, "ca.key"),
	)
	assert.Assert(t, err != nil, "an existing managed Secret must not be overwritten")
}

// TestImportBootstrapSecretGeneratedPath proves the dual-trust generated
// import refuses a fingerprint mismatch, an existing Secret, a non-CA or
// expired legacy certificate, and a missing KEK, and never prints key material.
func TestImportBootstrapSecretGeneratedPath(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	script := filepath.Join(repoRoot, "scripts", "import-raft-bootstrap-secret.sh")

	caDir := t.TempDir()
	runCommand(t, caDir, "genrsa", "-out", "ca.key", "2048")
	runCommand(t, caDir, "req", "-x509", "-new", "-nodes", "-key", "ca.key", "-sha256",
		"-days", "30", "-subj", "/CN=legacy-raft-ca", "-out", "ca.crt")
	caCert := filepath.Join(caDir, "ca.crt")
	fingerprint := certificateFingerprint(t, caCert)

	kekPath := filepath.Join(t.TempDir(), "key.json")
	assert.NilError(t, os.WriteFile(kekPath, []byte(`{"primary":"k1","keys":{"k1":"c2VjcmV0LWtleS1tYXRlcmlhbA=="}}`), 0o600))

	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "gohookbridge.log")
	writeFakeGohookbridge(t, binDir, logPath)
	writeFakeKubectl(t, binDir, "missing", filepath.Join(t.TempDir(), "kubectl.log"))

	// Success: the script verifies the public certificate and delegates to the
	// go-raft v1.1.2 binary with metadata only.
	out, err := runScriptWithOutput(t, binDir+":"+os.Getenv("PATH"), script,
		"--namespace", "gohookbridge",
		"--secret", "gohookbridge-server-raft-keyring",
		"--generate-managed-ca",
		"--legacy-ca-cert", caCert,
		"--legacy-ca-sha256", fingerprint,
		"--cluster-id", "0123456789abcdef0123456789abcdef",
		"--generation", "3",
		"--at-rest-key-file", kekPath,
	)
	assert.NilError(t, err, "generated import failed:\n%s", out)

	logged, err := os.ReadFile(logPath)
	assert.NilError(t, err)
	args := string(logged)
	for _, want := range []string{
		"server raft-bootstrap-import",
		"--legacy-ca-cert " + caCert,
		"--legacy-ca-sha256 " + fingerprint,
		"--cluster-id 0123456789abcdef0123456789abcdef",
		"--generation 3",
		"--at-rest-key-file " + kekPath,
		"--ca-validity 262800h",
	} {
		assert.Assert(t, strings.Contains(args, want), "the binary must receive %q:\n%s", want, args)
	}
	assert.Assert(t, !strings.Contains(args, "--ca-key"), "the generated path must not pass a CA private key")
	assert.Assert(t, !strings.Contains(args, "--ca-cert"), "the generated path must not pass a raw CA cert")
	assert.Assert(t, !strings.Contains(args, "bootstrap-token"), "the script must never pass a token on argv")
	for _, forbidden := range []string{"PRIVATE KEY", "BEGIN CERTIFICATE", "c2VjcmV0LWtleS1tYXRlcmlhbA"} {
		assert.Assert(t, !strings.Contains(out, forbidden), "output leaked %q:\n%s", forbidden, out)
	}

	// The legacy and raw paths are mutually exclusive.
	_, err = runScriptWithOutput(t, binDir+":"+os.Getenv("PATH"), script,
		"--namespace", "gohookbridge", "--secret", "managed",
		"--generate-managed-ca", "--legacy-ca-cert", caCert,
		"--legacy-ca-sha256", fingerprint, "--cluster-id", "id", "--generation", "3",
		"--at-rest-key-file", kekPath,
		"--ca-cert", caCert, "--ca-key", filepath.Join(caDir, "ca.key"),
	)
	assert.Assert(t, err != nil, "combining both import paths must fail")

	// Fingerprint mismatch is refused before the binary runs.
	assert.NilError(t, os.Remove(logPath))
	_, err = runScriptWithOutput(t, binDir+":"+os.Getenv("PATH"), script,
		"--namespace", "gohookbridge", "--secret", "managed",
		"--generate-managed-ca", "--legacy-ca-cert", caCert,
		"--legacy-ca-sha256", strings.Repeat("0", 64),
		"--cluster-id", "id", "--generation", "3", "--at-rest-key-file", kekPath,
	)
	assert.Assert(t, err != nil, "a fingerprint mismatch must fail")
	_, statErr := os.Stat(logPath)
	assert.Assert(t, errors.Is(statErr, os.ErrNotExist), "the binary must not run on a fingerprint mismatch")

	// An existing Secret of any kind is refused.
	writeFakeKubectl(t, binDir, "exists", filepath.Join(t.TempDir(), "kubectl.log"))
	_, err = runScriptWithOutput(t, binDir+":"+os.Getenv("PATH"), script,
		"--namespace", "gohookbridge", "--secret", "managed",
		"--generate-managed-ca", "--legacy-ca-cert", caCert,
		"--legacy-ca-sha256", fingerprint,
		"--cluster-id", "id", "--generation", "3", "--at-rest-key-file", kekPath,
	)
	assert.Assert(t, err != nil, "an existing Secret must not be overwritten")
	writeFakeKubectl(t, binDir, "missing", filepath.Join(t.TempDir(), "kubectl.log"))

	// A missing or empty KEK file is refused.
	for _, kek := range []string{filepath.Join(t.TempDir(), "absent.json"), writeEmptyFile(t)} {
		_, err = runScriptWithOutput(t, binDir+":"+os.Getenv("PATH"), script,
			"--namespace", "gohookbridge", "--secret", "managed",
			"--generate-managed-ca", "--legacy-ca-cert", caCert,
			"--legacy-ca-sha256", fingerprint,
			"--cluster-id", "id", "--generation", "3", "--at-rest-key-file", kek,
		)
		assert.Assert(t, err != nil, "KEK %q must be refused", kek)
	}

	// An expired CA certificate is refused.
	expiredDir := t.TempDir()
	runCommand(t, expiredDir, "genrsa", "-out", "ca.key", "2048")
	runCommand(t, expiredDir, "req", "-x509", "-new", "-nodes", "-key", "ca.key", "-sha256",
		"-subj", "/CN=expired-raft-ca",
		"-not_before", "20190101000000Z", "-not_after", "20200101000000Z", "-out", "ca.crt")
	expired := filepath.Join(expiredDir, "ca.crt")
	_, err = runScriptWithOutput(t, binDir+":"+os.Getenv("PATH"), script,
		"--namespace", "gohookbridge", "--secret", "managed",
		"--generate-managed-ca", "--legacy-ca-cert", expired,
		"--legacy-ca-sha256", certificateFingerprint(t, expired),
		"--cluster-id", "id", "--generation", "3", "--at-rest-key-file", kekPath,
	)
	assert.Assert(t, err != nil, "an expired legacy CA must fail")

	// A non-CA certificate is refused.
	leafDir := t.TempDir()
	runCommand(t, leafDir, "genrsa", "-out", "leaf.key", "2048")
	runCommand(t, leafDir, "req", "-x509", "-new", "-nodes", "-key", "leaf.key", "-sha256",
		"-days", "30", "-subj", "/CN=leaf-not-a-ca",
		"-addext", "basicConstraints=critical,CA:FALSE", "-out", "leaf.crt")
	leaf := filepath.Join(leafDir, "leaf.crt")
	_, err = runScriptWithOutput(t, binDir+":"+os.Getenv("PATH"), script,
		"--namespace", "gohookbridge", "--secret", "managed",
		"--generate-managed-ca", "--legacy-ca-cert", leaf,
		"--legacy-ca-sha256", certificateFingerprint(t, leaf),
		"--cluster-id", "id", "--generation", "3", "--at-rest-key-file", kekPath,
	)
	assert.Assert(t, err != nil, "a non-CA legacy certificate must fail")
}

func certificateFingerprint(t *testing.T, path string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "openssl", "x509", "-in", path, "-noout", "-fingerprint", "-sha256")
	out, err := cmd.Output()
	assert.NilError(t, err)
	line := strings.TrimSpace(string(out))
	_, value, ok := strings.Cut(line, "=")
	assert.Assert(t, ok, "unexpected fingerprint output: %q", line)
	return strings.ToLower(strings.ReplaceAll(value, ":", ""))
}

func writeEmptyFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "empty.json")
	assert.NilError(t, os.WriteFile(path, nil, 0o600))
	return path
}

// writeFakeGohookbridge stands in for the go-raft v1.1.2 binary. It records
// its arguments and prints metadata only.
func writeFakeGohookbridge(t *testing.T, dir, logPath string) {
	t.Helper()
	script := `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> ` + logPath + `
cat <<'EOF'
Imported managed Raft bootstrap Secret gohookbridge/managed.
cluster-id: 0123456789abcdef0123456789abcdef
generation: 3
bootstrap-state: ready
keyring: phase=staged term=1 index=0 keys=2 active=raft-trust-0000000000000000
legacy-ca-sha256: 0000000000000000000000000000000000000000000000000000000000000000
new-ca-sha256: 1111111111111111111111111111111111111111111111111111111111111111
ca.key: empty (STAGED trust-only active key)
No private key, token, PEM, or KEK material was printed.
EOF
`
	path := filepath.Join(dir, "gohookbridge")
	assert.NilError(t, os.WriteFile(path, []byte(script), 0o755))
}

// TestExportSharedCAScript proves the exporter writes 0600 files, prints no key
// material, and refuses a STAGED/ACTIVE_DUAL keyring.
func TestExportSharedCAScript(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	script := filepath.Join(repoRoot, "scripts", "export-raft-shared-ca.sh")

	caDir := t.TempDir()
	runCommand(t, caDir, "genrsa", "-out", "ca.key", "2048")
	runCommand(t, caDir, "req", "-x509", "-new", "-nodes", "-key", "ca.key", "-sha256",
		"-days", "30", "-subj", "/CN=export-ca", "-out", "ca.crt")

	binDir := t.TempDir()
	exportData := t.TempDir()
	writeFakeKubectlForExport(t, binDir, filepath.Join(caDir, "ca.crt"), filepath.Join(caDir, "ca.key"), "", exportData)

	outDir := t.TempDir()
	out, err := runScriptWithOutput(t, binDir, script,
		"--namespace", "gohookbridge",
		"--secret", "gohookbridge-server-raft-keyring",
		"--out", outDir,
	)
	assert.NilError(t, err, "export failed:\n%s", out)
	assert.Assert(t, !strings.Contains(out, "PRIVATE KEY"), "the exporter must not print key material")
	info, err := os.Stat(filepath.Join(outDir, "ca.key"))
	assert.NilError(t, err)
	assert.Equal(t, info.Mode().Perm(), os.FileMode(0o600))
	assert.Assert(t, strings.Contains(out, "single-key SharedCA"), "the exporter documents the settled requirement")

	// STAGED/ACTIVE_DUAL keyring is refused.
	writeFakeKubectlForExport(t, binDir, filepath.Join(caDir, "ca.crt"), filepath.Join(caDir, "ca.key"),
		`{"keys":[{"id":"k1"},{"id":"k2"}]}`, exportData)
	_, err = runScriptWithOutput(t, binDir, script,
		"--namespace", "gohookbridge",
		"--secret", "gohookbridge-server-raft-keyring",
		"--out", t.TempDir(),
	)
	assert.Assert(t, err != nil, "export during rotation must fail")
}

func runCommand(t *testing.T, dir string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "openssl", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	assert.NilError(t, err, "openssl %v failed:\n%s", args, string(out))
}

func runScript(t *testing.T, script string, args ...string) {
	t.Helper()
	_, err := runScriptWithOutput(t, "", script, args...)
	assert.NilError(t, err)
}

func runScriptWithOutput(t *testing.T, extraPath, script string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, script, args...)
	if extraPath != "" {
		env := os.Environ()
		for i, entry := range env {
			if strings.HasPrefix(entry, "PATH=") {
				env[i] = "PATH=" + extraPath + ":" + os.Getenv("PATH")
			}
		}
		cmd.Env = env
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// writeFakeKubectl emulates the create/get calls used by the importer.
// A missing Secret exits 0 with empty output, matching
// `kubectl get --ignore-not-found -o name`.
func writeFakeKubectl(t *testing.T, dir, mode, logPath string) {
	t.Helper()
	script := `#!/usr/bin/env bash
set -euo pipefail
if [ "$1" = "-n" ]; then shift 2; fi
if [ "$1" = "get" ] && [ "$2" = "secret" ]; then
  if [ "` + mode + `" = "exists" ]; then
    echo "secret/gohookbridge-server-raft-keyring"
  fi
  exit 0
fi
if [ "$1" = "create" ]; then
  printf '%s\n' "$*" >> ` + logPath + `
  exit 0
fi
exit 0
`
	path := filepath.Join(dir, "kubectl")
	assert.NilError(t, os.WriteFile(path, []byte(script), 0o755))
}

// writeFakeKubectlForExport emulates the two jsonpath reads and the keyring
// probe used by the exporter.
func writeFakeKubectlForExport(t *testing.T, dir, certPath, keyPath, keyring, dataDir string) {
	t.Helper()
	assert.NilError(t, os.WriteFile(filepath.Join(dataDir, "cert.b64"), []byte(base64File(t, certPath)), 0o600))
	assert.NilError(t, os.WriteFile(filepath.Join(dataDir, "key.b64"), []byte(base64File(t, keyPath)), 0o600))
	assert.NilError(t, os.WriteFile(filepath.Join(dataDir, "keyring.b64"), []byte(keyring), 0o600))
	script := `#!/usr/bin/env bash
set -euo pipefail
if [ "$1" = "-n" ]; then shift 2; fi
if [ "$1" = "get" ] && [ "$2" = "secret" ]; then
  printf '%s\n' "$*" >> ` + filepath.Join(dataDir, "calls.log") + `
  last="${!#}"
  case "$last" in
    *keyring*) cat ` + filepath.Join(dataDir, "keyring.b64") + ` ;;
    *crt*) cat ` + filepath.Join(dataDir, "cert.b64") + ` ;;
    *key*) cat ` + filepath.Join(dataDir, "key.b64") + ` ;;
    *) exit 1 ;;
  esac
  exit 0
fi
exit 0
`
	path := filepath.Join(dir, "kubectl")
	assert.NilError(t, os.WriteFile(path, []byte(script), 0o755))
}

func base64File(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	assert.NilError(t, err)
	return base64.StdEncoding.EncodeToString(raw)
}
