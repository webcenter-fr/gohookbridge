package pipeline

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"gotest.tools/v3/assert"
)

func TestTrimVersionTag(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"v-prefixed", "v1.2.3", "1.2.3"},
		{"plain", "1.2.3", "1.2.3"},
		{"whitespace", "  dev ", "dev"},
		{"empty", "", ""},
		{"only v", "v", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, TrimVersionTag(tt.input))
		})
	}
}

func TestResolveVersion(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"v-prefixed", "v1.2.3", "1.2.3"},
		{"empty falls back to dev", "", "dev"},
		{"only v falls back to dev", "v", "dev"},
		{"dev stays dev", "dev", "dev"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ResolveVersion(tt.input))
		})
	}
}

func TestNewRunNonce(t *testing.T) {
	first, err := NewRunNonce()
	assert.NilError(t, err)
	assert.Assert(t, first != "", "nonce must be non-empty")
	assert.Equal(t, 32, len(first), "nonce must be 16 bytes hex-encoded")

	second, err := NewRunNonce()
	assert.NilError(t, err)
	assert.Assert(t, second != "", "nonce must be non-empty")
	assert.Assert(t, first != second, "successive nonces must differ")
}

func TestRenderHelmValues(t *testing.T) {
	rendered, err := RenderHelmValues(ImageRepositories{
		Server: "registry:5000/gohookbridge",
		Client: "registry:5000/gohookbridge-client",
		Proxy:  "registry:5000/gohookbridge-proxy",
	}, "1.2.3", "dagger-smoke")
	assert.NilError(t, err)

	var values map[string]any
	assert.NilError(t, yaml.Unmarshal([]byte(rendered), &values))

	server := nestedMap(t, values, "server")
	assert.Equal(t, 1, nested(t, server, "replicas"))
	assert.Equal(t, "registry:5000/gohookbridge", nested(t, nestedMap(t, server, "image"), "repository"))
	assert.Equal(t, "1.2.3", nested(t, nestedMap(t, server, "image"), "tag"))

	raftTLS := nestedMap(t, nestedMap(t, server, "raft"), "tls")
	assert.Equal(t, false, nested(t, raftTLS, "enabled"))

	bootstrap := nestedMap(t, server, "bootstrap")
	assert.Equal(t, true, nested(t, bootstrap, "enabled"))
	config := nestedMap(t, bootstrap, "config")

	users, ok := nested(t, config, "users").([]any)
	assert.Assert(t, ok, "users must be a list, got %T", nested(t, config, "users"))
	assert.Equal(t, 1, len(users))
	admin, ok := users[0].(map[string]any)
	assert.Assert(t, ok, "user must be a map, got %T", users[0])
	assert.Equal(t, "admin", nested(t, admin, "username"))
	assert.Assert(t, nested(t, admin, "password") != "")

	channels, ok := nested(t, config, "channels").([]any)
	assert.Assert(t, ok, "channels must be a list, got %T", nested(t, config, "channels"))
	assert.Equal(t, 1, len(channels))
	channel, ok := channels[0].(map[string]any)
	assert.Assert(t, ok, "channel must be a map, got %T", channels[0])
	assert.Equal(t, "dagger-smoke", nested(t, channel, "id"))

	client := nestedMap(t, values, "client")
	assert.Equal(t, true, nested(t, client, "enabled"))
	assert.Equal(t, "registry:5000/gohookbridge-client", nested(t, nestedMap(t, client, "image"), "repository"))
	assert.Equal(t, "1.2.3", nested(t, nestedMap(t, client, "image"), "tag"))
	assert.Equal(t, "http://gohookbridge-server:3333/dagger-smoke", nested(t, client, "channelURL"))
	assert.Equal(t, "http://127.0.0.1:1", nested(t, client, "targetURL"))

	proxy := nestedMap(t, values, "proxy")
	assert.Equal(t, true, nested(t, proxy, "enabled"))
	assert.Equal(t, "registry:5000/gohookbridge-proxy", nested(t, nestedMap(t, proxy, "image"), "repository"))
	assert.Equal(t, "1.2.3", nested(t, nestedMap(t, proxy, "image"), "tag"))
	assert.Assert(t, nested(t, proxy, "publicKey") != "", "proxy publicKey must be set")
	assert.Equal(t, "http://127.0.0.1:1", nested(t, proxy, "targetURL"))

	assert.Assert(t, strings.Contains(rendered, "fullnameOverride: gohookbridge"))
}

func TestBuildReport(t *testing.T) {
	tests := []struct {
		name     string
		sections []ReportSection
		want     string
	}{
		{
			name:     "no sections yields only the title",
			sections: nil,
			want:     "# Gohookbridge Dagger validation report\n",
		},
		{
			name: "sections render in order with titles and bodies",
			sections: []ReportSection{
				{Title: "Inputs", Body: "- Version: 1.2.3"},
				{Title: "Result", Body: "- Result: **PASSED**\n\nvalidation passed"},
			},
			want: "# Gohookbridge Dagger validation report\n" +
				"\n## Inputs\n\n- Version: 1.2.3\n" +
				"\n## Result\n\n- Result: **PASSED**\n\nvalidation passed\n",
		},
		{
			name:     "body whitespace is trimmed",
			sections: []ReportSection{{Title: "T", Body: "  body  "}},
			want:     "# Gohookbridge Dagger validation report\n\n## T\n\nbody\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := BuildReport(tt.sections...)
			assert.Equal(t, tt.want, got)
			// The report renders only titles and bodies: no credential
			// material can ever appear unless a caller puts it in a section.
			assert.Assert(t, !strings.Contains(got, "registry-password"))
			assert.Assert(t, !strings.Contains(got, "DaggerSmoke"))
		})
	}
}

func TestSmokeScriptConstant(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{"version json check", `"version\":\"$EXPECTED_VERSION\"`},
		{"version header check", "X-Gohookbridge-Version"},
		{"health check", "$BASE_URL/health"},
		{"ui index check", "index.html not served"},
		{"webhook post returns 202", "POST /$CHANNEL_ID"},
		{"sse connected message", `{"message":"connected"}`},
		{"sse bodyB round-trip", "bodyB"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Assert(t, strings.Contains(SmokeScript, tt.want),
				"smoke script must contain %q", tt.want)
		})
	}
}

func TestValidateVersion(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{"plain semver", "0.0.1", false},
		{"v-prefixed semver", "v0.0.1", false},
		{"prerelease and build", "1.2.3-rc.1+build5", false},
		{"dev", "dev", false},
		{"spaces rejected", "1.0 ; rm -rf /", true},
		{"empty rejected", "", true},
		{"shell metacharacters rejected", "0.0.1$(id)", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateVersion(tt.input)
			if tt.wantErr {
				assert.Assert(t, err != nil, "ValidateVersion(%q) should fail", tt.input)
				return
			}
			assert.NilError(t, err)
		})
	}
}

func TestValidateRegistryPath(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{"host only", "ghcr.io", false},
		{"host with repository", "webcenter-fr/gohookbridge", false},
		{"deep path", "webcenter-fr/charts/gohookbridge", false},
		{"spaces rejected", "webcenter-fr/evil path", true},
		{"leading slash rejected", "/ghcr.io", true},
		{"empty rejected", "", true},
		{"semicolon rejected", "ghcr.io;rm", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRegistryPath(tt.input)
			if tt.wantErr {
				assert.Assert(t, err != nil, "ValidateRegistryPath(%q) should fail", tt.input)
				return
			}
			assert.NilError(t, err)
		})
	}
}

// nested returns the value at key in m, failing the test when it is absent.
func nested(t *testing.T, m map[string]any, key string) any {
	t.Helper()
	value, ok := m[key]
	assert.Assert(t, ok, "missing key %q in %#v", key, m)
	return value
}

// nestedMap returns the nested map at key in m, failing the test when the
// value is missing or not a map.
func nestedMap(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	value, ok := nested(t, m, key).(map[string]any)
	assert.Assert(t, ok, "key %q must be a map, got %T", key, m[key])
	return value
}

// F04: the source allowlist drops secrets, local-only values, and VCS/docs.
func TestSourceAllowlistFiltersSecrets(t *testing.T) {
	in := []string{
		"README.md",
		"internal/main.go",
		"values-home.yaml",
		"AGENTS.local.md",
		"SECURITY_AUDIT_REPORT.md",
		".git/config",
		"web/node_modules/left-pad/index.js",
	}
	kept := FilterSourcePaths(in)
	assert.Equal(t, 2, len(kept))
	for _, o := range kept {
		for _, bad := range ForbiddenSourcePatterns {
			assert.Assert(t, !strings.Contains(o, bad), "filtered-out pattern %q leaked in %q", bad, o)
		}
	}
}

// F06: the embedded ingress probe checks the fail-closed exposure rules and
// stays in sync with scripts/verify-ingress.sh.
func TestVerifyIngressScript(t *testing.T) {
	assert.Assert(t, strings.Contains(VerifyIngressScript, "$PUBLIC_URL/api/auth/methods"))
	assert.Assert(t, strings.Contains(VerifyIngressScript, "INTERNAL_HOST"))
	assert.Assert(t, strings.Contains(VerifyIngressScript, "$PUBLIC_URL/health"))

	repoScript := filepath.Join("..", "..", "..", "..", "scripts", "verify-ingress.sh")
	if data, err := os.ReadFile(repoScript); err == nil {
		assert.Assert(t, strings.Contains(string(data), "/api/auth/methods"))
		assert.Assert(t, strings.Contains(string(data), "--internal-host"))
		assert.Assert(t, strings.Contains(string(data), "--public-url"))
	}
}

func TestRaftLifecycleHelmValues(t *testing.T) {
	repos := ImageRepositories{Server: "registry:5000/gohookbridge", Client: "c", Proxy: "p"}
	rendered, err := RaftLifecycleHelmValues(repos, "dev", "raft-lifecycle", "shared-ca", 60)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	var values map[string]any
	if err := yaml.Unmarshal([]byte(rendered), &values); err != nil {
		t.Fatalf("decode: %v", err)
	}
	server := values["server"].(map[string]any)
	if server["replicas"] != 3 {
		t.Fatalf("replicas = %v", server["replicas"])
	}
	tls := server["raft"].(map[string]any)["tls"].(map[string]any)
	if tls["enabled"] != true || tls["pkiMode"] != "shared-ca" || tls["mode"] != "in-band" {
		t.Fatalf("unexpected TLS values: %+v", tls)
	}
	if tls["rotationPeriod"] != "20s" || tls["rotationCheckInterval"] != "1s" {
		t.Fatalf("rotation values not short: %+v", tls)
	}
	if _, err := RaftLifecycleHelmValues(repos, "dev", "c", "bogus", 60); err == nil {
		t.Fatal("invalid pkiMode must fail")
	}
}
