//go:build integration

// Package integration_test contains the black-box end-to-end tests. This file
// renders the Helm chart with `helm template` to prove the "at least one auth
// provider" invariant is enforced at render time. It is env-guarded because it
// needs the helm binary on PATH.
package integration_test

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func TestHelmRenderAuthInvariant(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err, "resolve repository root: %s", err)

	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	t.Run("defaults render", func(t *testing.T) {
		stderr, err := runHelmTemplate(t, chartPath)
		assert.NilError(t, err, "helm template failed:\n%s", stderr)
	})

	t.Run("internal disabled without providers fails", func(t *testing.T) {
		stderr, err := runHelmTemplate(t, chartPath, "--set", "server.auth.internal.enabled=false")
		assert.Assert(t, err != nil, "helm template should have failed")
		assert.Assert(t, strings.Contains(stderr, "at least one auth provider"),
			"stderr must mention the invariant:\n%s", stderr)
	})

	t.Run("internal disabled with OIDC provider renders", func(t *testing.T) {
		stderr, err := runHelmTemplate(t, chartPath,
			"--set", "server.auth.internal.enabled=false",
			"--set", "server.auth.oidc.providers[0].id=google",
			"--set", "server.auth.oidc.providers[0].issuer_url=https://accounts.google.com",
			"--set", "server.auth.oidc.providers[0].client_id=x",
			"--set", "server.auth.oidc.providers[0].client_secret_ref.name=s",
			"--set", "server.auth.oidc.providers[0].client_secret_ref.key=k",
		)
		assert.NilError(t, err, "helm template failed:\n%s", stderr)
	})
}

// runHelmTemplate runs `helm template gohookbridge <chartPath> [extraArgs...]`
// and returns stderr and the command error.
func runHelmTemplate(t *testing.T, chartPath string, extraArgs ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	args := append([]string{"template", "gohookbridge", chartPath}, extraArgs...)
	cmd := exec.CommandContext(ctx, "helm", args...)
	var stderr strings.Builder
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stderr.String(), err
}

// runHelmTemplateOut is like runHelmTemplate but also captures stdout.
func runHelmTemplateOut(t *testing.T, chartPath string, extraArgs ...string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	args := append([]string{"template", "gohookbridge", chartPath}, extraArgs...)
	cmd := exec.CommandContext(ctx, "helm", args...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// F05: enabling NetworkPolicy renders default-deny plus the allow rules.
func TestNetworkPolicyRendered(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	out, stderr, err := runHelmTemplateOut(t, chartPath, "--set", "networkPolicy.enabled=true")
	assert.NilError(t, err, "helm template failed:\n%s", stderr)
	assert.Assert(t, strings.Contains(out, "kind: NetworkPolicy"), "expected NetworkPolicy resources")
	assert.Assert(t, strings.Contains(out, "-default-deny"), "expected a default-deny policy")
	assert.Assert(t, strings.Contains(out, "-allow-peer-server"), "expected a peer allow policy")
}

// F06: private ingress without an internal LB or allowlist fails the render.
func TestInternalIngressFailsClosedOnMissingPrivateExposure(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	_, stderr, err := runHelmTemplateOut(t, chartPath,
		"--set", "server.ingress.enabled=true",
		"--set", "server.ingress.private=true",
	)
	assert.Assert(t, err != nil, "private ingress with no exposure must fail")
	assert.Assert(t, strings.Contains(stderr, "allowlistSourceRange"), "stderr must explain the fail-closed rule:\n%s", stderr)

	_, stderr, err = runHelmTemplateOut(t, chartPath,
		"--set", "server.ingress.enabled=true",
		"--set", "server.ingress.private=true",
		"--set", "server.ingress.internalLoadBalancer=true",
	)
	assert.NilError(t, err, "internal LB should satisfy the rule:\n%s", stderr)

	_, stderr, err = runHelmTemplateOut(t, chartPath,
		"--set", "server.ingress.enabled=true",
		"--set", "server.ingress.allowlistSourceRange[0]=10.0.0.0/8",
	)
	assert.NilError(t, err, "allowlist should satisfy the rule:\n%s", stderr)
}

// TestServerSAWritesOnlyManagedBootstrapSecret replaces the pre-F14 assumption
// that the server never writes Secrets. Decoded YAML proves the runtime grant
// is get/update scoped to the single managed bootstrap Secret (the chart
// pre-creates that Secret as an empty stub because Kubernetes RBAC cannot
// name-restrict create), with no wildcard, create, or delete verb.
func TestServerSAWritesOnlyManagedBootstrapSecret(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	objects := renderObjects(t, chartPath)
	role := findObject(t, objects, "Role", "gohookbridge-gohookbridge-server")
	rules := asSlice(t, role["rules"])

	var secretRule map[string]any
	for _, raw := range rules {
		rule := asMap(t, raw)
		if resources := asSlice(t, rule["resources"]); len(resources) == 1 && resources[0] == "secrets" {
			names := asSlice(t, rule["resourceNames"])
			for _, name := range names {
				str, ok := name.(string)
				assert.Assert(t, ok, "resource name must be a string")
				if strings.Contains(str, "raft-keyring") {
					secretRule = rule
				}
			}
		}
	}
	assert.Assert(t, secretRule != nil, "expected a scoped managed-Secret rule")
	verbs := stringSlice(t, secretRule["verbs"])
	assert.DeepEqual(t, verbs, []string{"get", "update"})
	names := stringSlice(t, secretRule["resourceNames"])
	assert.DeepEqual(t, names, []string{"gohookbridge-gohookbridge-server-raft-keyring"})

	for _, raw := range rules {
		rule := asMap(t, raw)
		if resources := stringSlice(t, rule["resources"]); len(resources) == 1 && resources[0] == "secrets" {
			for _, verb := range stringSlice(t, rule["verbs"]) {
				assert.Assert(t, verb != "delete", "no Secret delete verb is allowed")
				assert.Assert(t, verb != "create", "the chart owns Secret creation; the server must not need create")
				assert.Assert(t, verb != "*", "no wildcard Secret verb is allowed")
			}
		}
	}
}

// TestManagedBootstrapSecretStub proves the chart pre-creates the managed
// bootstrap Secret empty (fresh template/lookup-miss renders an empty data
// map), so the server's provider populates it via update without needing the
// RBAC create verb.
func TestManagedBootstrapSecretStub(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	objects := renderObjects(t, chartPath)
	stub := findObject(t, objects, "Secret", "gohookbridge-gohookbridge-server-raft-keyring")
	assert.Equal(t, stub["type"], "Opaque")
	data := asMap(t, stub["data"])
	assert.Equal(t, len(data), 0, "a fresh render must not fabricate CA/keyring data")
}

// TestManualCertMode proves mode=manual keeps the pre-provisioned PEM
// compatibility path and disables in-band rotation.
func TestManualCertMode(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	objects := renderObjects(t, chartPath,
		"--set", "server.raft.tls.mode=manual",
		"--set", "server.raft.tls.pkiMode=shared-ca",
		"--set", "server.raft.tls.keyringRotation=true",
	)
	sts := findObject(t, objects, "StatefulSet", "gohookbridge-gohookbridge-server")
	container := serverContainer(t, sts)
	args := stringSlice(t, container["args"])
	assert.Assert(t, argValue(args, "--raft-tls-ca-cert") == "/etc/gohookbridge/tls/ca.crt")
	assert.Assert(t, argValue(args, "--raft-tls-cert") == "/etc/gohookbridge/tls/tls.crt")
	assert.Assert(t, argValue(args, "--raft-tls-key") == "/etc/gohookbridge/tls/tls.key")
	assert.Assert(t, argValue(args, "--raft-tls-keyring-rotation") == "false", "manual mode must force rotation off")
	assert.Assert(t, argValue(args, "--raft-tls-pki-mode") == "shared-ca")

	mounts := asSlice(t, container["volumeMounts"])
	assert.Assert(t, hasMount(t, mounts, "server-tls"), "manual mode mounts the node-set Secret")
	stsSpec := asMap(t, sts["spec"])
	podSpec := asMap(t, asMap(t, stsSpec["template"])["spec"])
	volumes := asSlice(t, podSpec["volumes"])
	assert.Assert(t, hasVolume(t, volumes, "server-tls", "gohookbridge-gohookbridge-server-tls-nodes"))
}

// TestManagedRaftDefaults decodes the rendered YAML and asserts every lifecycle
// invariant instead of relying on substring checks.
func TestManagedRaftDefaults(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	objects := renderObjects(t, chartPath)
	sts := findObject(t, objects, "StatefulSet", "gohookbridge-gohookbridge-server")
	spec := asMap(t, sts["spec"])
	assert.Equal(t, spec["podManagementPolicy"], "Parallel")
	strategy := asMap(t, spec["updateStrategy"])
	assert.Equal(t, strategy["type"], "RollingUpdate")
	assert.Equal(t, asMap(t, strategy["rollingUpdate"])["partition"], float64(0))

	podSpec := asMap(t, asMap(t, spec["template"])["spec"])
	assert.Equal(t, podSpec["terminationGracePeriodSeconds"], float64(60))

	container := serverContainer(t, sts)
	args := stringSlice(t, container["args"])
	assert.Assert(t, hasArg(args, "--raft-tls-enabled"))
	assert.Assert(t, argValue(args, "--raft-tls-pki-mode") == "self-signed")
	assert.Assert(t, argValue(args, "--raft-tls-keyring-rotation") == "true")
	assert.Assert(t, argValue(args, "--raft-termination-grace-period") == "60s")
	assert.Assert(t, argValue(args, "--raft-tls-ca-secret") == "gohookbridge-gohookbridge-server-raft-keyring")
	assert.Assert(t, argValue(args, "--at-rest-key-file") == "/etc/gohookbridge/kek/key.json")
	assert.Assert(t, !hasArg(args, "--raft-peers"), "static peers must not be rendered")
	assert.Assert(t, !hasArg(args, "--nats-routes"), "NATS routes must follow live desired peers")
	assert.Assert(t, !hasArg(args, "--nats-disable-cluster"), "the cluster listener must stay enabled")
	assert.Assert(t, !hasArg(args, "--raft-tls-ca-cert"), "managed mode renders no manual PEM args")

	probes := []map[string]any{
		asMap(t, container["startupProbe"]),
		asMap(t, container["readinessProbe"]),
		asMap(t, container["livenessProbe"]),
	}
	for _, probe := range probes {
		assert.Equal(t, asMap(t, probe["httpGet"])["scheme"], "HTTPS", "Raft TLS requires HTTPS probes")
	}

	lifecycle := asMap(t, container["lifecycle"])
	command := stringSlice(t, asMap(t, asMap(t, lifecycle["preStop"])["exec"])["command"])
	assert.DeepEqual(t, command, []string{"/bin/sh", "-c", "kill -TERM 1"})
	for _, arg := range command {
		assert.Assert(t, !strings.Contains(arg, "sleep"), "preStop must not sleep")
	}

	assert.Assert(t, hasVolume(t, asSlice(t, podSpec["volumes"]), "kek", "gohookbridge-gohookbridge-at-rest"))
	assert.Assert(t, !hasVolume(t, asSlice(t, podSpec["volumes"]), "server-tls", ""), "managed mode mounts no node-set Secret")

	for _, obj := range objects {
		assert.Assert(t, obj["kind"] != "HorizontalPodAutoscaler", "no HPA is supported")
	}
}

// TestManagedRaftSingleReplicaProbesHTTPS proves initial replica 1 still uses
// HTTPS probes because Raft TLS is enabled.
func TestManagedRaftSingleReplicaProbesHTTPS(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	objects := renderObjects(t, chartPath, "--set", "server.replicas=1")
	sts := findObject(t, objects, "StatefulSet", "gohookbridge-gohookbridge-server")
	container := serverContainer(t, sts)
	for _, key := range []string{"startupProbe", "readinessProbe", "livenessProbe"} {
		assert.Equal(t, asMap(t, asMap(t, container[key])["httpGet"])["scheme"], "HTTPS")
	}
}

func TestKEKSecretGenerationAndPreservation(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	objects := renderObjects(t, chartPath)
	secret := findObject(t, objects, "Secret", "gohookbridge-gohookbridge-at-rest")
	data := asMap(t, secret["data"])
	encoded, ok := data["key.json"].(string)
	assert.Assert(t, ok, "expected a generated key.json")
	raw, err := base64.StdEncoding.DecodeString(encoded)
	assert.NilError(t, err)
	var parsed map[string]any
	assert.NilError(t, json.Unmarshal(raw, &parsed))
	assert.Equal(t, parsed["primary"], "k1")
	keyValue, ok := asMap(t, parsed["keys"])["k1"].(string)
	assert.Assert(t, ok, "k1 key must be a string")
	key, err := base64.StdEncoding.DecodeString(keyValue)
	assert.NilError(t, err)
	assert.Equal(t, len(key), 32)

	existing := renderObjects(t, chartPath,
		"--set", "encryption.kek.createSecret=false",
		"--set", "encryption.kek.existingSecret=my-kek",
	)
	assert.Assert(t, findObjectOptional(existing, "Secret", "gohookbridge-gohookbridge-at-rest") == nil, "existingSecret must suppress generation")
	sts := findObject(t, existing, "StatefulSet", "gohookbridge-gohookbridge-server")
	podSpec := asMap(t, asMap(t, asMap(t, sts["spec"])["template"])["spec"])
	assert.Assert(t, hasVolume(t, asSlice(t, podSpec["volumes"]), "kek", "my-kek"))
}

func TestRaftValidationFailsClosed(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"missing KEK", []string{"--set", "encryption.kek.createSecret=false"}, "shared KEK"},
		{"invalid mode", []string{"--set", "server.raft.tls.mode=bogus"}, "value must be one of"},
		{"invalid pki", []string{"--set", "server.raft.tls.pkiMode=bogus"}, "value must be one of"},
		{"manual self-signed", []string{"--set", "server.raft.tls.mode=manual"}, "requires pkiMode=shared-ca"},
		{"grace too small", []string{"--set", "server.terminationGracePeriodSeconds=14"}, "minimum: got 14"},
		{"no TLS", []string{"--set", "server.raft.tls.enabled=false"}, "must be true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, err := runHelmTemplateOut(t, chartPath, tc.args...)
			assert.Assert(t, err != nil, "render should fail")
			assert.Assert(t, strings.Contains(stderr, tc.want), "stderr must explain %q:\n%s", tc.want, stderr)
		})
	}
}

func TestHeadlessServicePublishesNotReadyAddresses(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	objects := renderObjects(t, chartPath)
	svc := findObject(t, objects, "Service", "gohookbridge-gohookbridge-server-headless")
	assert.Equal(t, asMap(t, svc["spec"])["publishNotReadyAddresses"], true)
}

// F28: workloads run locked down.
func TestPodSecurityContextRendered(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	out, stderr, err := runHelmTemplateOut(t, chartPath,
		"--set", "client.enabled=true",
		"--set", "proxy.enabled=true",
	)
	assert.NilError(t, err, "helm template failed:\n%s", stderr)
	assert.Assert(t, strings.Contains(out, "runAsNonRoot: true"))
	assert.Assert(t, strings.Contains(out, "allowPrivilegeEscalation: false"))
	assert.Assert(t, strings.Contains(out, "readOnlyRootFilesystem: true"))
	assert.Assert(t, strings.Contains(out, `drop: ["ALL"]`))
	assert.Assert(t, strings.Contains(out, "automountServiceAccountToken: false"))
}

// F04: helm package must exclude forbidden files (secrets, local values, docs).
func TestHelmPackageExcludesForbiddenFiles(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	dest := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "helm", "package", chartPath, "--destination", dest)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	assert.NilError(t, cmd.Run(), "helm package failed:\n%s", stderr.String())

	entries, err := os.ReadDir(dest)
	assert.NilError(t, err)
	assert.Assert(t, len(entries) == 1, "expected exactly one package, got %d", len(entries))

	f, err := os.Open(filepath.Join(dest, entries[0].Name()))
	assert.NilError(t, err)
	defer f.Close()
	gz, err := gzip.NewReader(f)
	assert.NilError(t, err)
	defer gz.Close()
	tr := tar.NewReader(gz)

	forbidden := []string{"values-home.yaml", "SECURITY_AUDIT_REPORT.md", "AGENTS.local.md", ".git/"}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		assert.NilError(t, err)
		for _, bad := range forbidden {
			assert.Assert(t, !strings.Contains(hdr.Name, bad), "packaged forbidden entry %q", hdr.Name)
		}
		assert.Assert(t, !strings.HasSuffix(hdr.Name, ".md"), "packaged markdown file %q", hdr.Name)
	}
}

// renderObjects decodes every rendered manifest into a generic JSON-shaped map
// (string keys) so assertions check decoded types and structure, not
// substrings.
func renderObjects(t *testing.T, chartPath string, extraArgs ...string) []map[string]any {
	t.Helper()
	out, stderr, err := runHelmTemplateOut(t, chartPath, extraArgs...)
	assert.NilError(t, err, "helm template failed:\n%s", stderr)

	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(out), 4096)
	var objects []map[string]any
	for {
		var obj map[string]any
		if err := decoder.Decode(&obj); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			assert.NilError(t, err, "decode rendered manifest")
		}
		if len(obj) > 0 {
			objects = append(objects, obj)
		}
	}
	return objects
}

func findObject(t *testing.T, objects []map[string]any, kind, name string) map[string]any {
	t.Helper()
	obj := findObjectOptional(objects, kind, name)
	assert.Assert(t, obj != nil, "expected %s %q in rendered manifests", kind, name)
	return obj
}

func findObjectOptional(objects []map[string]any, kind, name string) map[string]any {
	for _, obj := range objects {
		if obj["kind"] != kind {
			continue
		}
		meta, _ := obj["metadata"].(map[string]any)
		if meta != nil && meta["name"] == name {
			return obj
		}
	}
	return nil
}

func serverContainer(t *testing.T, sts map[string]any) map[string]any {
	t.Helper()
	stsSpec := asMap(t, sts["spec"])
	spec := asMap(t, asMap(t, stsSpec["template"])["spec"])
	for _, raw := range asSlice(t, spec["containers"]) {
		container := asMap(t, raw)
		if container["name"] == "server" {
			return container
		}
	}
	t.Fatal("server container not found")
	return nil
}

func asMap(t *testing.T, raw any) map[string]any {
	t.Helper()
	value, ok := raw.(map[string]any)
	assert.Assert(t, ok, "expected a map, got %T", raw)
	return value
}

func asSlice(t *testing.T, raw any) []any {
	t.Helper()
	if raw == nil {
		return nil
	}
	value, ok := raw.([]any)
	assert.Assert(t, ok, "expected a slice, got %T", raw)
	return value
}

func stringSlice(t *testing.T, raw any) []string {
	t.Helper()
	values := asSlice(t, raw)
	out := make([]string, 0, len(values))
	for _, value := range values {
		str, ok := value.(string)
		assert.Assert(t, ok, "expected a string, got %T", value)
		out = append(out, str)
	}
	return out
}

// argValue returns the value that follows flag in a rendered args list, or ""
// when the flag is absent.
func argValue(args []string, flag string) string {
	for i, arg := range args {
		if arg == flag && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(arg, flag+"=") {
			return strings.TrimPrefix(arg, flag+"=")
		}
	}
	return ""
}

func hasArg(args []string, flag string) bool {
	for _, arg := range args {
		if arg == flag || strings.HasPrefix(arg, flag+"=") {
			return true
		}
	}
	return false
}

func hasMount(t *testing.T, mounts []any, name string) bool {
	t.Helper()
	for _, raw := range mounts {
		if asMap(t, raw)["name"] == name {
			return true
		}
	}
	return false
}

func hasVolume(t *testing.T, volumes []any, name, secretName string) bool {
	t.Helper()
	for _, raw := range volumes {
		volume := asMap(t, raw)
		if volume["name"] != name {
			continue
		}
		if secretName == "" {
			return true
		}
		secret, _ := volume["secret"].(map[string]any)
		return secret != nil && secret["secretName"] == secretName
	}
	return false
}
