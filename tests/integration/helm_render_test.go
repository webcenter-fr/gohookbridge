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
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

	args := append(helmTemplateDefaults(chartPath), extraArgs...)
	cmd := exec.CommandContext(ctx, "helm", args...)
	var stderr strings.Builder
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stderr.String(), err
}

// helmTemplateDefaults makes offline rendering deterministic and advertises
// the admission API that a supported cluster exposes (helm template does not
// query discovery).
func helmTemplateDefaults(chartPath string) []string {
	return []string{
		"template", "gohookbridge", chartPath,
		"--namespace", "default",
		"--api-versions", "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy",
	}
}

// runHelmTemplateOut is like runHelmTemplate but also captures stdout.
func runHelmTemplateOut(t *testing.T, chartPath string, extraArgs ...string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	args := append(helmTemplateDefaults(chartPath), extraArgs...)
	cmd := exec.CommandContext(ctx, "helm", args...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// runHelmInstallDryRun renders the chart client-side and includes NOTES.
func runHelmInstallDryRun(t *testing.T, chartPath string, extraArgs ...string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	args := append([]string{
		"install", "gohookbridge", chartPath,
		"--dry-run=client",
		"--namespace", "default",
	}, extraArgs...)
	cmd := exec.CommandContext(ctx, "helm", args...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// runHelmTemplateRaw is the offline render without the admission API
// advertisement, used to prove the fail-closed capability check.
func runHelmTemplateRaw(t *testing.T, chartPath string, extraArgs ...string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	args := append([]string{"template", "gohookbridge", chartPath, "--namespace", "default"}, extraArgs...)
	cmd := exec.CommandContext(ctx, "helm", args...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// homeAPIEgress is the complete frontend+backend pair required on the home
// k3s cluster: the Service ClusterIP (pre-DNAT) and the real API endpoint
// (post-DNAT). Either one alone is ineffective under kube-router.
const homeAPIEgress = `[{"address":"10.43.0.1","port":443},{"address":"192.168.0.1","port":6443}]`

// F05: enabling NetworkPolicy renders default-deny plus the allow rules.
func TestNetworkPolicyRendered(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	out, stderr, err := runHelmTemplateOut(t, chartPath,
		"--set", "networkPolicy.enabled=true",
		// Offline renders cannot lookup the API Service or EndpointSlice; the
		// documented explicit complete list is required.
		"--set-json", "networkPolicy.kubernetesApiEndpoints="+homeAPIEgress,
	)
	assert.NilError(t, err, "helm template failed:\n%s", stderr)
	assert.Assert(t, strings.Contains(out, "kind: NetworkPolicy"), "expected NetworkPolicy resources")
	assert.Assert(t, strings.Contains(out, "-default-deny"), "expected a default-deny policy")
	assert.Assert(t, strings.Contains(out, "-allow-peer-server"), "expected a peer allow policy")
}

// TestServerEgressNetworkPolicy is the regression for the real-cluster
// rollout failure where every new server pod crash-looped on "read StatefulSet
// desired replicas ... connection refused": with networkPolicy.enabled=true
// the server egress policy only allowed DNS, so the Kubernetes API on TCP 443
// was denied. Decoded YAML proves the complete egress allow-list: DNS, every
// resolved API frontend/backend host route on its own TCP port, the
// same-release peers (Raft, NATS cluster, leader forwarding), and only opt-in
// external CIDRs.
func TestServerEgressNetworkPolicy(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	renderEgress := func(endpoints string, extraArgs ...string) []any {
		t.Helper()
		args := make([]string, 0, 4+len(extraArgs))
		args = append(args,
			"--set", "networkPolicy.enabled=true",
			"--set-json", "networkPolicy.kubernetesApiEndpoints="+endpoints,
		)
		args = append(args, extraArgs...)
		objects := renderObjects(t, chartPath, args...)
		policy := findObject(t, objects, "NetworkPolicy", "gohookbridge-gohookbridge-allow-server-egress")
		assert.DeepEqual(t, stringSlice(t, asMap(t, policy["spec"])["policyTypes"]), []string{"Egress"})
		return asSlice(t, asMap(t, policy["spec"])["egress"])
	}

	t.Run("home renders both the frontend and the DNAT backend pair", func(t *testing.T) {
		rules := renderEgress(homeAPIEgress)
		assert.Equal(t, len(rules), 4, "the server egress policy must be the complete allow-list")

		parts := classifyEgress(t, rules)
		assert.Assert(t, parts.dns != nil, "DNS must render without a destination restriction")
		assert.Assert(t, parts.dns["to"] == nil, "DNS is allowed on port 53 without a destination restriction")
		assert.Assert(t, hasPort(rulePorts(t, parts.dns), "UDP", 53), "DNS UDP 53 must stay allowed")
		assert.Assert(t, hasPort(rulePorts(t, parts.dns), "TCP", 53), "DNS TCP 53 must stay allowed")

		assert.DeepEqual(t, apiEgressPairs(t, parts.api), []string{
			"10.43.0.1/32:443",
			"192.168.0.1/32:6443",
		})

		assert.Assert(t, parts.peer != nil, "the server peer rule must stay unchanged")
		to := asSlice(t, parts.peer["to"])
		assert.Equal(t, len(to), 1)
		matchLabels := asMap(t, asMap(t, asMap(t, to[0])["podSelector"])["matchLabels"])
		assert.Equal(t, matchLabels["app.kubernetes.io/name"], "gohookbridge")
		assert.Equal(t, matchLabels["app.kubernetes.io/component"], "server")
		assert.Assert(t, matchLabels["app.kubernetes.io/instance"] == nil,
			"the peer selector must not require instance: chart 0.1.0 pods do not carry it")
		peerPorts := rulePorts(t, parts.peer)
		for _, want := range []float64{6001, 6222, 3333} {
			assert.Assert(t, hasPort(peerPorts, "TCP", want), "server peers need TCP %v", want)
		}

		assert.Equal(t, len(parts.external), 0, "no external rule is rendered by default")
	})

	t.Run("dual-stack and multiple endpoints keep their own ports", func(t *testing.T) {
		endpoints := `[` +
			`{"address":"fd00::1","port":443},` +
			`{"address":"10.43.0.1","port":443},` +
			`{"address":"192.168.0.1","port":6443},` +
			`{"address":"fd00::2","port":6443},` +
			`{"address":"192.168.0.1","port":6444},` +
			`{"address":"192.168.0.1","port":6443}` + // duplicate
			`]`
		parts := classifyEgress(t, renderEgress(endpoints))
		assert.DeepEqual(t, apiEgressPairs(t, parts.api), []string{
			"10.43.0.1/32:443",
			"192.168.0.1/32:6443",
			"192.168.0.1/32:6444",
			"fd00::1/128:443",
			"fd00::2/128:6443",
		})
	})

	t.Run("offline renders are byte-identical", func(t *testing.T) {
		args := []string{
			"--set", "networkPolicy.enabled=true",
			"--set-json", "networkPolicy.kubernetesApiEndpoints=" + homeAPIEgress,
			"--show-only", "templates/networkpolicy.yaml",
		}
		first, stderr, err := runHelmTemplateOut(t, chartPath, args...)
		assert.NilError(t, err, "helm template failed:\n%s", stderr)
		second, stderr, err := runHelmTemplateOut(t, chartPath, args...)
		assert.NilError(t, err, "helm template failed:\n%s", stderr)
		assert.Equal(t, first, second, "two identical offline renders must produce identical output")
	})

	t.Run("serverEgressCIDRs adds opt-in rules and nothing more", func(t *testing.T) {
		rules := renderEgress(homeAPIEgress, "--set", "networkPolicy.serverEgressCIDRs[0]=203.0.113.0/24")
		assert.Equal(t, len(rules), 5, "one configured CIDR must render exactly one additional rule")
		parts := classifyEgress(t, rules)
		assert.Equal(t, len(parts.api), 2, "the API pair set must stay additive-only")
		assert.Equal(t, len(parts.external), 1)
		extra := parts.external[0]
		assert.DeepEqual(t, ipBlockCIDRs(t, extra), []string{"203.0.113.0/24"})
		assert.Assert(t, extra["ports"] == nil, "an operator-provided external CIDR keeps the all-port contract")
	})

	t.Run("no wildcard egress is ever rendered", func(t *testing.T) {
		objects := renderObjects(t, chartPath,
			"--set", "networkPolicy.enabled=true",
			"--set-json", "networkPolicy.kubernetesApiEndpoints="+homeAPIEgress,
			"--set", "networkPolicy.serverEgressCIDRs[0]=203.0.113.0/24",
		)
		rule := findObject(t, objects, "NetworkPolicy", "gohookbridge-gohookbridge-allow-server-egress")
		for _, cidr := range allIPBlockCIDRs(t, asSlice(t, asMap(t, rule["spec"])["egress"])) {
			assert.Assert(t, cidr != "0.0.0.0/0" && cidr != "::/0", "egress must never be widened to %q", cidr)
			assert.Assert(t, !strings.HasSuffix(cidr, "/0"), "egress must never be a network-wide CIDR: %q", cidr)
		}
	})

	t.Run("a wildcard serverEgressCIDRs entry fails the render", func(t *testing.T) {
		for _, wildcard := range []string{"0.0.0.0/0", "::/0"} {
			_, stderr, err := runHelmTemplateOut(t, chartPath,
				"--set", "networkPolicy.enabled=true",
				"--set-json", "networkPolicy.kubernetesApiEndpoints="+homeAPIEgress,
				"--set", "networkPolicy.serverEgressCIDRs[0]="+wildcard,
			)
			assert.Assert(t, err != nil, "a wildcard external CIDR must fail closed")
			assert.Assert(t, strings.Contains(stderr, "networkPolicy.serverEgressCIDRs"),
				"stderr must name the offending value:\n%s", stderr)
		}
	})

	t.Run("offline render fails with the documented message", func(t *testing.T) {
		_, stderr, err := runHelmTemplateOut(t, chartPath, "--set", "networkPolicy.enabled=true")
		assert.Assert(t, err != nil, "helm template without a lookup result must fail closed")
		assert.Assert(t, strings.Contains(stderr, "networkPolicy.kubernetesApiEndpoints"),
			"stderr must name the documented override:\n%s", stderr)
		assert.Assert(t, strings.Contains(stderr, "default/kubernetes"),
			"stderr must explain the missing lookup:\n%s", stderr)
	})

	t.Run("the legacy kubernetesApiCIDR value fails with migration text", func(t *testing.T) {
		_, stderr, err := runHelmTemplateOut(t, chartPath,
			"--set", "networkPolicy.enabled=true",
			"--set", "networkPolicy.kubernetesApiCIDR=10.43.0.1",
		)
		assert.Assert(t, err != nil, "the pre-DNAT-only value must no longer render")
		assert.Assert(t, strings.Contains(stderr, "networkPolicy.kubernetesApiEndpoints"),
			"stderr must name the replacement:\n%s", stderr)
		assert.Assert(t, strings.Contains(stderr, "no longer supported"),
			"stderr must explain that the old value is unsupported:\n%s", stderr)
	})

	t.Run("invalid explicit endpoints fail the render", func(t *testing.T) {
		cases := []struct {
			name      string
			endpoints string
		}{
			{"empty address", `[{"address":"","port":443}]`},
			{"IPv4 prefix", `[{"address":"10.43.0.1/32","port":443}]`},
			{"IPv6 prefix", `[{"address":"fd00::1/128","port":443}]`},
			{"unspecified IPv4", `[{"address":"0.0.0.0","port":443}]`},
			{"unspecified IPv6", `[{"address":"::","port":443}]`},
			{"bracketed IPv6", `[{"address":"[fd00::1]","port":443}]`},
			{"surrounding whitespace", `[{"address":" 10.43.0.1","port":443}]`},
			{"invalid IPv4", `[{"address":"10.43.0.256","port":443}]`},
			{"invalid IPv6", `[{"address":"fd00:::1","port":443}]`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, stderr, err := runHelmTemplateOut(t, chartPath,
					"--set", "networkPolicy.enabled=true",
					"--set-json", "networkPolicy.kubernetesApiEndpoints="+tc.endpoints,
				)
				assert.Assert(t, err != nil, "an invalid endpoint must fail the render:\n%s", stderr)
			})
		}

		for _, port := range []string{"0", "65536"} {
			t.Run("port "+port, func(t *testing.T) {
				_, stderr, err := runHelmTemplateOut(t, chartPath,
					"--set", "networkPolicy.enabled=true",
					"--set-json", `networkPolicy.kubernetesApiEndpoints=[{"address":"10.43.0.1","port":`+port+`}]`,
				)
				assert.Assert(t, err != nil, "an out-of-range port must fail the render:\n%s", stderr)
			})
		}
	})

	t.Run("a release without a server needs no API rule", func(t *testing.T) {
		objects := renderObjects(t, chartPath,
			"--set", "networkPolicy.enabled=true",
			"--set", "server.enabled=false",
		)
		policy := findObject(t, objects, "NetworkPolicy", "gohookbridge-gohookbridge-allow-server-egress")
		rules := asSlice(t, asMap(t, policy["spec"])["egress"])
		assert.Equal(t, len(rules), 1, "a release without a server only needs the DNS rule")
		assert.Equal(t, len(allIPBlockCIDRs(t, rules)), 0, "no ipBlock rule is rendered without a server")
	})
}

// egressClassification splits a server egress rule list by shape: the DNS
// rule, the API host-route rules (ipBlock plus ports), the same-release peer
// rule, and the operator-provided all-port external rules.
type egressClassification struct {
	dns      map[string]any
	api      []map[string]any
	peer     map[string]any
	external []map[string]any
}

func classifyEgress(t *testing.T, rules []any) egressClassification {
	t.Helper()
	var out egressClassification
	for _, raw := range rules {
		rule := asMap(t, raw)
		to := asSlice(t, rule["to"])
		if len(to) == 0 {
			out.dns = rule
			continue
		}
		first := asMap(t, to[0])
		if _, ok := first["ipBlock"].(map[string]any); ok {
			if rule["ports"] == nil {
				out.external = append(out.external, rule)
			} else {
				out.api = append(out.api, rule)
			}
			continue
		}
		out.peer = rule
	}
	return out
}

// apiEgressPairs renders each API rule as "cidr:port" and requires exactly one
// host route and one TCP port per rule.
func apiEgressPairs(t *testing.T, rules []map[string]any) []string {
	t.Helper()
	pairs := make([]string, 0, len(rules))
	for _, rule := range rules {
		cidrs := ipBlockCIDRs(t, rule)
		assert.Equal(t, len(cidrs), 1, "each API rule must target exactly one host route")
		ports := rulePorts(t, rule)
		assert.Equal(t, len(ports), 1, "each API rule must be port-scoped")
		assert.Equal(t, ports[0]["protocol"], "TCP")
		port, ok := ports[0]["port"].(float64)
		assert.Assert(t, ok, "the API port must decode as a number")
		pairs = append(pairs, formatPair(cidrs[0], port))
	}
	return pairs
}

func formatPair(cidr string, port float64) string {
	return cidr + ":" + strconv.FormatInt(int64(port), 10)
}

// previousChartServerPodLabels is the exact server Pod label set rendered by
// chart 0.1.0: it predates the app.kubernetes.io/instance template label that
// the release-scoped preStop helper needs. These literals are deliberately
// explicit. The StatefulSet rolls one ordinal at a time, so an instance-keyed
// policy would select only the new pods and cut the old peers off from
// Raft/NATS (the home migration crash-looped pod-2 on "wait for raft leader"
// until the labels were patched by hand).
var previousChartServerPodLabels = map[string]string{
	"app.kubernetes.io/name":      "gohookbridge",
	"app.kubernetes.io/component": "server",
}

// currentChartServerPodLabels is the label set the current chart renders on
// the server Pod template (it keeps instance for the preStop helper).
var currentChartServerPodLabels = map[string]string{
	"app.kubernetes.io/name":      "gohookbridge",
	"app.kubernetes.io/instance":  "gohookbridge",
	"app.kubernetes.io/component": "server",
}

// TestServerNetworkPolicySelectsPreInstancePods locks the upgrade path from
// chart 0.1.0. Every policy that governs server traffic must select the old
// label set as well as the current one; otherwise the first rollout isolates
// the not-yet-replaced pods from their new peers.
func TestServerNetworkPolicySelectsPreInstancePods(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	objects := renderObjects(t, chartPath,
		"--set", "networkPolicy.enabled=true",
		"--set-json", "networkPolicy.kubernetesApiEndpoints="+homeAPIEgress,
	)

	// The release-scoped default-deny stays instance-keyed: it cannot select
	// 0.1.0 pods, and its allow-list companions keep them reachable. These are
	// the policies that must bridge the two label generations.
	for _, name := range []string{
		"gohookbridge-gohookbridge-allow-public-edge",
		"gohookbridge-gohookbridge-allow-internal-edge",
		"gohookbridge-gohookbridge-allow-peer-server",
		"gohookbridge-gohookbridge-allow-server-egress",
	} {
		policy := findObject(t, objects, "NetworkPolicy", name)
		spec := asMap(t, policy["spec"])
		selector := asMap(t, spec["podSelector"])
		assertSelectorCoversPodLabels(t, name+" spec.podSelector", selector, previousChartServerPodLabels)
		assertSelectorCoversPodLabels(t, name+" spec.podSelector", selector, currentChartServerPodLabels)

		for i, rawRule := range asSlice(t, spec["ingress"]) {
			for j, rawPeer := range asSlice(t, asMap(t, rawRule)["from"]) {
				peer := asMap(t, rawPeer)
				rawSelector, ok := peer["podSelector"]
				if !ok {
					continue
				}
				context := fmt.Sprintf("%s ingress[%d].from[%d].podSelector", name, i, j)
				assertSelectorCoversPodLabels(t, context, asMap(t, rawSelector), previousChartServerPodLabels)
				assertSelectorCoversPodLabels(t, context, asMap(t, rawSelector), currentChartServerPodLabels)
			}
		}
		for i, rawRule := range asSlice(t, spec["egress"]) {
			for j, rawPeer := range asSlice(t, asMap(t, rawRule)["to"]) {
				peer := asMap(t, rawPeer)
				rawSelector, ok := peer["podSelector"]
				if !ok {
					continue
				}
				context := fmt.Sprintf("%s egress[%d].to[%d].podSelector", name, i, j)
				assertSelectorCoversPodLabels(t, context, asMap(t, rawSelector), previousChartServerPodLabels)
				assertSelectorCoversPodLabels(t, context, asMap(t, rawSelector), currentChartServerPodLabels)
			}
		}
	}
}

// assertSelectorCoversPodLabels proves a rendered podSelector matches a Pod
// label set: every required label must exist with the same value. It rejects
// matchExpressions so the contract stays portable across CNIs.
func assertSelectorCoversPodLabels(t *testing.T, context string, selector map[string]any, podLabels map[string]string) {
	t.Helper()
	assert.Assert(t, selector["matchExpressions"] == nil, "%s must use matchLabels only", context)
	matchLabels := asMap(t, selector["matchLabels"])
	assert.Assert(t, len(matchLabels) > 0, "%s must select at least one label", context)
	for key, want := range matchLabels {
		got, ok := podLabels[key]
		assert.Assert(t, ok, "%s requires %s=%v, which this Pod label set does not carry: %v", context, key, want, podLabels)
		assert.Equal(t, want, got, "%s requires %s=%v but the Pod has %q", context, key, want, got)
	}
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
// that the server never writes Secrets. Decoded YAML proves reads and updates
// are scoped to the single managed bootstrap Secret, create is granted without
// resource names (Kubernetes RBAC cannot name-restrict create and the
// upstream first-boot contract requires the bootstrap node to create the
// Secret), and there is no delete, list, or wildcard verb.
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
	createRules := 0
	for _, raw := range rules {
		rule := asMap(t, raw)
		if resources := asSlice(t, rule["resources"]); len(resources) == 1 && resources[0] == "secrets" {
			verbs := stringSlice(t, rule["verbs"])
			if containsString(verbs, "create") {
				createRules++
				assert.Assert(t, rule["resourceNames"] == nil,
					"create cannot be name-restricted; a resourceNames create rule grants nothing")
			}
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
	assert.DeepEqual(t, stringSlice(t, secretRule["verbs"]), []string{"get", "update"})
	assert.DeepEqual(t, stringSlice(t, secretRule["resourceNames"]), []string{"gohookbridge-gohookbridge-server-raft-keyring"})
	assert.Equal(t, createRules, 1, "exactly one create rule for the bootstrap Secret")

	for _, raw := range rules {
		rule := asMap(t, raw)
		if resources := stringSlice(t, rule["resources"]); len(resources) == 1 && resources[0] == "secrets" {
			for _, verb := range stringSlice(t, rule["verbs"]) {
				assert.Assert(t, verb != "delete", "no Secret delete verb is allowed")
				assert.Assert(t, verb != "list", "no Secret list verb is allowed")
				assert.Assert(t, verb != "*", "no wildcard Secret verb is allowed")
			}
		}
	}
}

// TestRaftSecretAdmissionGuard proves the namespace-wide Secret create grant is
// constrained by a decoded per-release ValidatingAdmissionPolicy and binding.
func TestRaftSecretAdmissionGuard(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	_, statErr := os.Stat(filepath.Join(chartPath, "templates", "server-raft-bootstrap-secret.yaml"))
	assert.Assert(t, errors.Is(statErr, os.ErrNotExist), "the empty bootstrap-Secret stub must stay deleted")

	objects := renderObjects(t, chartPath)
	const guardName = "gohookbridge-gohookbridge-default-raft-secret-create"
	policy := findObject(t, objects, "ValidatingAdmissionPolicy", guardName)
	assert.Equal(t, policy["apiVersion"], "admissionregistration.k8s.io/v1")
	spec := asMap(t, policy["spec"])
	assert.Equal(t, spec["failurePolicy"], "Fail")

	rules := asSlice(t, asMap(t, spec["matchConstraints"])["resourceRules"])
	assert.Equal(t, len(rules), 1)
	rule := asMap(t, rules[0])
	assert.DeepEqual(t, stringSlice(t, rule["apiGroups"]), []string{""})
	assert.DeepEqual(t, stringSlice(t, rule["apiVersions"]), []string{"v1"})
	assert.DeepEqual(t, stringSlice(t, rule["operations"]), []string{"CREATE"})
	assert.DeepEqual(t, stringSlice(t, rule["resources"]), []string{"secrets"})

	conditions := asSlice(t, spec["matchConditions"])
	assert.Equal(t, len(conditions), 1)
	condition := asMap(t, conditions[0])
	assert.Equal(t, condition["name"], "release-server-service-account-only")
	assert.Equal(t, condition["expression"],
		"request.userInfo.username == 'system:serviceaccount:default:gohookbridge-gohookbridge'")

	validations := asSlice(t, spec["validations"])
	assert.Equal(t, len(validations), 1)
	expression, ok := asMap(t, validations[0])["expression"].(string)
	assert.Assert(t, ok, "validation expression must be a string")
	for _, required := range []string{
		`object.metadata.namespace == "default"`,
		`object.metadata.name == "gohookbridge-gohookbridge-server-raft-keyring"`,
		"!has(object.metadata.labels)",
		`object.metadata.labels["app.kubernetes.io/name"] == "gohookbridge"`,
		`object.metadata.labels["app.kubernetes.io/instance"] == "gohookbridge"`,
		`object.metadata.labels["app.kubernetes.io/managed-by"] == "Helm"`,
		`object.metadata.labels["app.kubernetes.io/component"] == "server"`,
	} {
		assert.Assert(t, strings.Contains(expression, required), "validation must contain %q:\n%s", required, expression)
	}
	assert.Equal(t, asMap(t, validations[0])["message"], "server ServiceAccount may create only the managed Raft bootstrap Secret")

	binding := findObject(t, objects, "ValidatingAdmissionPolicyBinding", guardName)
	assert.Equal(t, binding["apiVersion"], "admissionregistration.k8s.io/v1")
	bindingSpec := asMap(t, binding["spec"])
	assert.Equal(t, bindingSpec["policyName"], guardName)
	assert.DeepEqual(t, stringSlice(t, bindingSpec["validationActions"]), []string{"Deny", "Audit"})

	t.Run("disabled guard renders no policy and warns", func(t *testing.T) {
		disabled := renderObjects(t, chartPath, "--set", "server.raft.secretCreateGuard.enabled=false")
		assert.Assert(t, findObjectOptional(disabled, "ValidatingAdmissionPolicy", guardName) == nil)
		assert.Assert(t, findObjectOptional(disabled, "ValidatingAdmissionPolicyBinding", guardName) == nil)
		stdout, stderr, err := runHelmInstallDryRun(t, chartPath,
			"--set", "server.raft.secretCreateGuard.enabled=false",
		)
		assert.NilError(t, err, "helm template failed:\n%s", stderr)
		assert.Assert(t, strings.Contains(stdout, "secretCreateGuard.enabled=false"), "NOTES must warn:\n%s", stdout)
	})

	t.Run("external service account renders no policy", func(t *testing.T) {
		external := renderObjects(t, chartPath, "--set", "serviceAccount.create=false")
		assert.Assert(t, findObjectOptional(external, "ValidatingAdmissionPolicy", guardName) == nil)
	})

	t.Run("unsupported admission API fails the render", func(t *testing.T) {
		_, stderr, err := runHelmTemplateRaw(t, chartPath)
		assert.Assert(t, err != nil, "the guard must fail closed without the admission API")
		assert.Assert(t, strings.Contains(stderr, "secretCreateGuard requires the admissionregistration.k8s.io/v1 ValidatingAdmissionPolicy API"), "stderr must explain the capability:\n%s", stderr)
	})

	t.Run("schema rejects preStop drift", func(t *testing.T) {
		_, stderr, err := runHelmTemplateOut(t, chartPath, "--set", "server.raft.preStopWaitTimeoutSeconds=50")
		assert.Assert(t, err != nil, "an unsupported wait must be rejected by the schema")
		assert.Assert(t, strings.Contains(stderr, "preStopWaitTimeoutSeconds") || strings.Contains(stderr, "must be one of"), "stderr must explain the rejection:\n%s", stderr)
	})
}

// TestRaftPreStopBudgetRendering asserts the rendered zero-wait and H4
// grace/wait/drain/cleanup numbers and the serialization inequality.
func TestRaftPreStopBudgetRendering(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	defaults := renderObjects(t, chartPath)
	defaultSts := findObject(t, defaults, "StatefulSet", "gohookbridge-gohookbridge-server")
	defaultPodSpec := asMap(t, asMap(t, asMap(t, defaultSts["spec"])["template"])["spec"])
	assert.Equal(t, defaultPodSpec["terminationGracePeriodSeconds"], float64(60))
	defaultArgs := stringSlice(t, serverContainer(t, defaultSts)["args"])
	assert.Assert(t, !hasArg(defaultArgs, "--raft-prestop-wait-timeout"), "the zero-wait default renders no preStop flag")
	defaultCommand := stringSlice(t, asMap(t, asMap(t, asMap(t, serverContainer(t, defaultSts)["lifecycle"])["preStop"])["exec"])["command"])
	assert.DeepEqual(t, defaultCommand, []string{"/bin/sh", "-c", "kill -TERM 1"})

	h4 := renderObjects(t, chartPath,
		"--set", "server.terminationGracePeriodSeconds=180",
		"--set", "server.raft.preStopWaitTimeoutSeconds=100",
	)
	sts := findObject(t, h4, "StatefulSet", "gohookbridge-gohookbridge-server")
	spec := asMap(t, sts["spec"])
	podSpec := asMap(t, asMap(t, spec["template"])["spec"])
	assert.Equal(t, podSpec["terminationGracePeriodSeconds"], float64(180))
	container := serverContainer(t, sts)
	args := stringSlice(t, container["args"])
	assert.Equal(t, argValue(args, "--raft-prestop-wait-timeout"), "100s")
	assert.Equal(t, argValue(args, "--raft-termination-grace-period"), "180s")

	command := stringSlice(t, asMap(t, asMap(t, asMap(t, container["lifecycle"])["preStop"])["exec"])["command"])
	joined := strings.Join(command, " ")
	assert.Assert(t, strings.Contains(joined, "server raft-prestop"))
	assert.Assert(t, strings.Contains(joined, "--timeout 100s"))
	assert.Assert(t, !strings.Contains(joined, "sleep"))

	const grace, wait, cleanup = 180, 100, 10
	drain := grace - wait - cleanup
	assert.Equal(t, drain, 70)
	assert.Assert(t, wait >= drain+10, "preStop wait must cover the higher-ordinal drain + 10s margin")

	assert.Assert(t, !roleAllowsPodsList(t, findObject(t, defaults, "Role", "gohookbridge-gohookbridge-server")),
		"the zero-wait preStop must not request Pod list")
	assert.Assert(t, roleAllowsPodsList(t, findObject(t, h4, "Role", "gohookbridge-gohookbridge-server")),
		"the H4 preStop helper needs Pod list to observe higher ordinals")

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{name: "H4 wait requires H4 grace", args: []string{"--set", "server.terminationGracePeriodSeconds=120", "--set", "server.raft.preStopWaitTimeoutSeconds=100"}, wantErr: true},
		{name: "unsupported wait", args: []string{"--set", "server.terminationGracePeriodSeconds=180", "--set", "server.raft.preStopWaitTimeoutSeconds=50"}, wantErr: true},
		{name: "H4 combination renders", args: []string{"--set", "server.terminationGracePeriodSeconds=180", "--set", "server.raft.preStopWaitTimeoutSeconds=100"}, wantErr: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, err := runHelmTemplateOut(t, chartPath, tc.args...)
			if tc.wantErr {
				assert.Assert(t, err != nil, "render must fail:\n%s", stderr)
				return
			}
			assert.NilError(t, err, "render must succeed:\n%s", stderr)
		})
	}
}

// TestRaftDesiredPeerReapAfterRendering asserts the managed dead-server reap
// threshold is rendered explicitly only when set, and that the chart rejects a
// value below 2x the termination grace period (the go-raft minimum).
func TestRaftDesiredPeerReapAfterRendering(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	defaults := renderObjects(t, chartPath)
	defaultSts := findObject(t, defaults, "StatefulSet", "gohookbridge-gohookbridge-server")
	defaultArgs := stringSlice(t, serverContainer(t, defaultSts)["args"])
	assert.Assert(t, !hasArg(defaultArgs, "--raft-desired-peer-reap-after"),
		"zero must leave the go-raft default (2x grace) implicit")

	explicit := renderObjects(t, chartPath, "--set", "server.raft.desiredPeerReapAfterSeconds=120")
	sts := findObject(t, explicit, "StatefulSet", "gohookbridge-gohookbridge-server")
	args := stringSlice(t, serverContainer(t, sts)["args"])
	assert.Equal(t, argValue(args, "--raft-desired-peer-reap-after"), "120s")

	_, stderr, err := runHelmTemplateOut(t, chartPath,
		"--set", "server.terminationGracePeriodSeconds=15",
		"--set", "server.raft.desiredPeerReapAfterSeconds=30")
	assert.NilError(t, err, "a value at twice the custom grace must render:\n%s", stderr)

	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "below twice the default grace", args: []string{"--set", "server.raft.desiredPeerReapAfterSeconds=119"}},
		{name: "below twice a custom grace", args: []string{"--set", "server.terminationGracePeriodSeconds=15", "--set", "server.raft.desiredPeerReapAfterSeconds=29"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, err := runHelmTemplateOut(t, chartPath, tc.args...)
			assert.Assert(t, err != nil, "render must fail:\n%s", stderr)
			assert.Assert(t, strings.Contains(stderr, "desiredPeerReapAfterSeconds") && strings.Contains(stderr, "at least 2x"),
				"stderr must explain the threshold:\n%s", stderr)
		})
	}
}

// TestServerStatefulSetSelectorLocked asserts the StatefulSet selector is
// exactly the pre-existing {name, component} pair. The selector is immutable
// on upgrade (Kubernetes rejects any change), and the preStop helper's pod
// list selector depends on the separate template labels, which must include
// the release instance label added for release-scoped listing.
func TestServerStatefulSetSelectorLocked(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	// The selector must be value-independent: check the default and the H4
	// renders produce byte-identical selectors.
	renders := [][]string{
		nil,
		{"--set", "server.terminationGracePeriodSeconds=180", "--set", "server.raft.preStopWaitTimeoutSeconds=100"},
	}
	for _, extra := range renders {
		objects := renderObjects(t, chartPath, extra...)
		sts := findObject(t, objects, "StatefulSet", "gohookbridge-gohookbridge-server")
		spec := asMap(t, sts["spec"])

		selector := asMap(t, spec["selector"])
		matchLabels := asMap(t, selector["matchLabels"])
		assert.Equal(t, len(matchLabels), 2, "the selector must stay exactly the pre-existing pair (it is immutable on upgrade)")
		assert.Equal(t, matchLabels["app.kubernetes.io/name"], "gohookbridge")
		assert.Equal(t, matchLabels["app.kubernetes.io/component"], "server")
		assert.Assert(t, selector["matchExpressions"] == nil, "the selector must not grow match expressions")

		templateLabels := asMap(t, asMap(t, asMap(t, spec["template"])["metadata"])["labels"])
		for key, value := range matchLabels {
			assert.Equal(t, templateLabels[key], value, "template label %q must keep matching the selector", key)
		}
		assert.Equal(t, templateLabels["app.kubernetes.io/instance"], "gohookbridge",
			"the template must carry the release instance label the preStop helper lists by")
	}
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
	assert.Assert(t, argValue(args, "--raft-tls-keyring-rotation-gate") == "off", "manual mode must force the operator gate off")
	assert.Assert(t, argValue(args, "--raft-tls-pki-mode") == "shared-ca")

	mounts := asSlice(t, container["volumeMounts"])
	assert.Assert(t, hasMount(t, mounts, "server-tls"), "manual mode mounts the node-set Secret")
	stsSpec := asMap(t, sts["spec"])
	podSpec := asMap(t, asMap(t, stsSpec["template"])["spec"])
	volumes := asSlice(t, podSpec["volumes"])
	assert.Assert(t, hasVolume(t, volumes, "server-tls", "gohookbridge-gohookbridge-server-tls-nodes"))
}

// TestRaftKeyringRotationGate proves the operator gate value is rendered as an
// explicit argument in every mode and that the schema rejects unknown phases.
func TestRaftKeyringRotationGate(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("the helm binary is not installed")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	assert.NilError(t, err)
	chartPath := filepath.Join(repoRoot, "helm", "gohookbridge")

	for _, phase := range []string{"off", "staged", "active-dual", "prune"} {
		t.Run(phase, func(t *testing.T) {
			objects := renderObjects(t, chartPath, "--set", "server.raft.tls.keyringRotationGate="+phase)
			sts := findObject(t, objects, "StatefulSet", "gohookbridge-gohookbridge-server")
			args := stringSlice(t, serverContainer(t, sts)["args"])
			assert.Equal(t, argValue(args, "--raft-tls-keyring-rotation-gate"), phase)
			assert.Equal(t, argValue(args, "--raft-tls-keyring-rotation"), "true", "in-band rotation stays enabled")
		})
	}

	t.Run("manual forces off", func(t *testing.T) {
		objects := renderObjects(t, chartPath,
			"--set", "server.raft.tls.mode=manual",
			"--set", "server.raft.tls.pkiMode=shared-ca",
			"--set", "server.raft.tls.keyringRotationGate=prune",
		)
		sts := findObject(t, objects, "StatefulSet", "gohookbridge-gohookbridge-server")
		args := stringSlice(t, serverContainer(t, sts)["args"])
		assert.Equal(t, argValue(args, "--raft-tls-keyring-rotation-gate"), "off")
		assert.Equal(t, argValue(args, "--raft-tls-keyring-rotation"), "false")
	})

	t.Run("schema rejects unknown phase", func(t *testing.T) {
		_, stderr, err := runHelmTemplateOut(t, chartPath, "--set", "server.raft.tls.keyringRotationGate=stable")
		assert.Assert(t, err != nil, "an unknown gate must fail schema validation")
		assert.Assert(t, strings.Contains(stderr, "keyringRotationGate"), "the error must name the value:\n%s", stderr)
	})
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
	assert.Assert(t, argValue(args, "--raft-tls-keyring-rotation-gate") == "off", "the gate defaults to off for existing deployments")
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

func roleAllowsPodsList(t *testing.T, role map[string]any) bool {
	t.Helper()
	for _, raw := range asSlice(t, role["rules"]) {
		rule := asMap(t, raw)
		if resources := stringSlice(t, rule["resources"]); len(resources) == 1 && resources[0] == "pods" {
			return containsString(stringSlice(t, rule["verbs"]), "list")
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

// rulePorts decodes a NetworkPolicy rule's ports into protocol/number pairs.
func rulePorts(t *testing.T, rule map[string]any) []map[string]any {
	t.Helper()
	raw := asSlice(t, rule["ports"])
	ports := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		ports = append(ports, asMap(t, entry))
	}
	return ports
}

func hasPort(ports []map[string]any, protocol string, port float64) bool {
	for _, entry := range ports {
		if entry["protocol"] == protocol && entry["port"] == port {
			return true
		}
	}
	return false
}

// ipBlockCIDRs returns the ipBlock CIDRs of a rule's `to` peers.
func ipBlockCIDRs(t *testing.T, rule map[string]any) []string {
	t.Helper()
	to := asSlice(t, rule["to"])
	cidrs := make([]string, 0, len(to))
	for _, raw := range to {
		peer := asMap(t, raw)
		block, ok := peer["ipBlock"].(map[string]any)
		if !ok {
			continue
		}
		cidr, ok := block["cidr"].(string)
		assert.Assert(t, ok, "ipBlock cidr must be a string")
		cidrs = append(cidrs, cidr)
	}
	return cidrs
}

// allIPBlockCIDRs collects every ipBlock CIDR across all egress rules.
func allIPBlockCIDRs(t *testing.T, rules []any) []string {
	t.Helper()
	cidrs := make([]string, 0, len(rules))
	for _, raw := range rules {
		cidrs = append(cidrs, ipBlockCIDRs(t, asMap(t, raw))...)
	}
	return cidrs
}
