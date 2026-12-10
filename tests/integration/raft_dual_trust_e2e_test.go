//go:build e2e

package integration_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	dualTrustManualCertPath    = "/etc/gohookbridge/tls/tls.crt"
	dualTrustManualKeyPath     = "/etc/gohookbridge/tls/tls.key"
	dualTrustDefaultLegacyName = "gohookbridge-server-tls-nodes"
	dualTrustRaftPort          = 6001
	dualTrustNATSPort          = 6222
	dualTrustInternalHTTPPort  = 3333
)

// tlsProbeClient is one source identity: the exact leaf the source pod
// currently presents.
type tlsProbeClient struct {
	name string
	cert tls.Certificate
}

// TestRaftDualTrustPhaseVerifierE2E is the read-only §5.4 verifier. It reports
// each voter's keyring phase/term/index/digest/key ids and asserts cross-node
// convergence, then proves the handshake matrix with a fresh TLS handshake for
// every ordered source→destination pair on the Raft, NATS cluster, and internal
// HTTPS ports. A preserved legacy leaf must be accepted while the trust anchor
// exists and rejected after prune.
//
// Client-certificate verdicts are asserted only on the mTLS ports :6001 and
// :6222. The internal HTTPS port :3333 intentionally uses
// internalHTTPSConfig, which requests no client certificate, so no trust
// decision exists there. The probe is capped at TLS 1.2: TLS 1.3 verifies the
// client certificate after the client Finished, so a Dial followed by an
// immediate Close would report a rejected leaf as accepted. At TLS 1.2 the
// verdict is part of the handshake.
//
// It never changes values, Secrets, membership, or Pods. Credentials are read
// with read-only `cat` execs from each source pod; the verifier process itself
// must run inside the cluster because it dials pod IPs.
//
// RAFT_DUAL_TRUST_PHASE selects the expected phase: report (default), staged,
// active-dual, or post-prune. RAFT_DUAL_TRUST_LEGACY_SECRET overrides the
// preserved manual leaf Secret; RAFT_E2E_ADMIN_PASSWORD overrides the
// Dagger-only admin password. No secret value is logged.
func TestRaftDualTrustPhaseVerifierE2E(t *testing.T) {
	expectedPhase, err := parseDualTrustPhase(os.Getenv("RAFT_DUAL_TRUST_PHASE"))
	if err != nil {
		t.Fatal(err)
	}
	expected := expectationFor(expectedPhase)

	cluster, ctx, cancel := newE2ECluster(t)
	defer cancel()

	args, err := cluster.serverArgs(ctx)
	if err != nil {
		t.Fatalf("read server args: %v", err)
	}
	pods := cluster.waitPodsReady(ctx, 3)

	// Wait for the exact tuple on every configured voter. A read failure or a
	// mixed tuple is a stop condition, never a reason to advance the phase.
	// Pods are re-listed every tick so a restart during a long hold cannot
	// leave the verifier polling stale pod IPs.
	deadline := time.Now().Add(e2eMemberTimeout)
	var statuses []raftStatus
	var convergeErr error
	for {
		current, listErr := cluster.readyServerPods(ctx)
		switch {
		case listErr != nil:
			convergeErr = listErr
		case len(current) != 3:
			convergeErr = fmt.Errorf("expected 3 Ready server pods, got %d", len(current))
		default:
			pods = current
			statuses, convergeErr = cluster.dualTrustStatuses(ctx, pods)
			if convergeErr == nil {
				convergeErr = checkDualTrustStatuses(statuses, expected)
			}
		}
		if convergeErr == nil {
			break
		}
		if time.Now().After(deadline) {
			cluster.dumpDualTrustStatuses(statuses)
			t.Fatalf("dual-trust state did not converge to %q: %v", expectedPhase, convergeErr)
		}
		time.Sleep(2 * time.Second)
	}
	defer cluster.dumpDualTrustStatuses(statuses)
	cluster.logDualTrustStatuses(statuses, expectedPhase)

	sources, err := cluster.dualTrustSources(ctx, pods, statuses, args)
	if err != nil {
		t.Fatalf("read source leaves: %v", err)
	}
	trust, err := cluster.dualTrustRoots(ctx, args)
	if err != nil {
		t.Fatalf("read public trust bundle: %v", err)
	}
	legacy, legacyErr := cluster.legacyClient(ctx, pods)
	if expected.requireLegacy && legacyErr != nil {
		t.Fatalf("the %s phase requires the preserved legacy leaf for the handshake matrix: %v", expectedPhase, legacyErr)
	}

	// New/current leaf matrix: every source must complete a fresh handshake to
	// every destination on all three TLS ports.
	failures := cluster.runDualTrustMatrix(ctx, pods, args, sources, trust)
	if len(failures) > 0 {
		cluster.dumpLogs(ctx)
		t.Fatalf("current-leaf handshake matrix failed:\n%s", strings.Join(failures, "\n"))
	}
	t.Logf("current-leaf handshake matrix: %d ordered pairs x 3 ports PASSED", len(pods)*len(pods))

	if legacy != nil {
		cluster.verifyLegacyHandshake(ctx, pods, args, legacy, trust, expected.legacyAccepted, expectedPhase)
	} else {
		t.Logf("legacy-leaf matrix: NOT RUN (no preserved legacy leaf Secret)")
	}
}

// checkDualTrustStatuses validates convergence and the per-phase expectation.
func checkDualTrustStatuses(statuses []raftStatus, expected dualTrustExpectation) error {
	views := make([]nodeKeyringView, 0, len(statuses))
	for _, status := range statuses {
		views = append(views, nodeKeyringView{nodeID: status.NodeID, keyring: status.Keyring})
		if err := checkKeyringExpectation(status.NodeID, status.Keyring, expected); err != nil {
			return err
		}
	}
	if len(views) != 3 {
		return fmt.Errorf("expected 3 voter statuses, got %d", len(views))
	}
	return checkKeyringConvergence(views)
}

func (c *e2eCluster) dualTrustStatuses(ctx context.Context, pods []corev1.Pod) ([]raftStatus, error) {
	statuses := make([]raftStatus, 0, len(pods))
	for _, pod := range pods {
		status, err := c.statusOncePod(ctx, pod)
		if err != nil {
			return statuses, fmt.Errorf("read raft status for %s: %w", pod.Name, err)
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}

// readyServerPods returns the current Ready server set without waiting.
func (c *e2eCluster) readyServerPods(ctx context.Context) ([]corev1.Pod, error) {
	list, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"})
	if err != nil {
		return nil, err
	}
	var pods []corev1.Pod
	for _, pod := range list.Items {
		if podReady(pod) {
			pods = append(pods, pod)
		}
	}
	sort.Slice(pods, func(i, j int) bool { return pods[i].Name < pods[j].Name })
	return pods, nil
}

func (c *e2eCluster) logDualTrustStatuses(statuses []raftStatus, phase dualTrustPhase) {
	c.t.Helper()
	c.t.Logf("dual-trust verifier phase=%s", phase)
	for _, status := range statuses {
		kr := status.Keyring
		c.t.Logf("node=%s cluster_id=%s phase=%s term=%d applied=%d digest=%s keys=%d active=%s presentation=%s install_error=%q recovery_read_error=%q",
			status.NodeID, status.ClusterID, kr.Phase, kr.Term, kr.AppliedIndex, kr.Digest, kr.KeyCount, kr.ActiveKeyID, kr.PresentationKeyID, kr.InstallError, kr.RecoveryReadError)
	}
}

func (c *e2eCluster) dumpDualTrustStatuses(statuses []raftStatus) {
	c.t.Helper()
	raw, err := json.MarshalIndent(statuses, "", "  ")
	if err != nil {
		c.t.Logf("encode dual-trust diagnostics: %v", err)
		return
	}
	c.t.Logf("dual-trust status snapshot:\n%s", raw)
}

// serverArgs returns the live StatefulSet server container arguments. They are
// authoritative for the managed Secret name and TLS ports.
func (c *e2eCluster) serverArgs(ctx context.Context) ([]string, error) {
	sts, err := c.client.AppsV1().StatefulSets(c.namespace).Get(ctx, e2eRelease+"-server", metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	for _, container := range sts.Spec.Template.Spec.Containers {
		if container.Name == "server" {
			return container.Args, nil
		}
	}
	return nil, fmt.Errorf("server container not found in StatefulSet %s", sts.Name)
}

func e2eArgValue(args []string, name string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == name && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(args[i], name+"=") {
			return strings.TrimPrefix(args[i], name+"=")
		}
	}
	return ""
}

// dualTrustRoots loads the current public bundle. The managed Secret bundle
// includes every active anchor; if it is absent, the preserved manual node-set
// Secret provides the current CA.
func (c *e2eCluster) dualTrustRoots(ctx context.Context, args []string) (dualTrustTrust, error) {
	var candidates []struct{ secret, key string }
	if name := e2eArgValue(args, "--raft-tls-ca-secret"); name != "" {
		candidates = append(candidates, struct{ secret, key string }{name, "ca-bundle.crt"})
	}
	candidates = append(candidates, struct{ secret, key string }{dualTrustLegacySecretName(), "ca.crt"})

	var lastErr error
	for _, candidate := range candidates {
		raw, err := c.readSecretKey(ctx, candidate.secret, candidate.key)
		if err != nil {
			lastErr = err
			continue
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(raw) {
			lastErr = fmt.Errorf("Secret %s/%s contains no CA certificate", c.namespace, candidate.secret)
			continue
		}
		trust := dualTrustTrust{roots: pool}
		if e2eArgValue(args, "--raft-tls-pki-mode") == "self-signed" {
			trust.selfSigned, err = parsePEMCertificates(raw)
			if err != nil {
				lastErr = err
				continue
			}
		}
		return trust, nil
	}
	return dualTrustTrust{}, fmt.Errorf("no public trust bundle available: %w", lastErr)
}

// parsePEMCertificates returns every certificate in a PEM bundle.
func parsePEMCertificates(raw []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	for {
		var block *pem.Block
		block, raw = pem.Decode(raw)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse pinned certificate: %w", err)
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 {
		return nil, errors.New("bundle contains no certificates")
	}
	return certs, nil
}

func dualTrustLegacySecretName() string {
	if value := os.Getenv("RAFT_DUAL_TRUST_LEGACY_SECRET"); value != "" {
		return value
	}
	return dualTrustDefaultLegacyName
}

func (c *e2eCluster) readSecretKey(ctx context.Context, name, key string) ([]byte, error) {
	secret, err := c.client.CoreV1().Secrets(c.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	raw, ok := secret.Data[key]
	if !ok || len(raw) == 0 {
		return nil, fmt.Errorf("Secret %s/%s has no %q", c.namespace, name, key)
	}
	return raw, nil
}

// dualTrustSources reads each source pod's exact current presentation leaf.
func (c *e2eCluster) dualTrustSources(ctx context.Context, pods []corev1.Pod, statuses []raftStatus, args []string) ([]tlsProbeClient, error) {
	byName := map[string]raftStatus{}
	for _, status := range statuses {
		byName[status.NodeID] = status
	}
	tlsDir := strings.TrimRight(e2eArgValue(args, "--raft-tls-dir"), "/")
	if tlsDir == "" {
		tlsDir = "/data/raft/tls"
	}
	sources := make([]tlsProbeClient, 0, len(pods))
	for _, pod := range pods {
		status, known := byName[pod.Name]
		if !known {
			return nil, fmt.Errorf("no raft status for pod %s", pod.Name)
		}
		var certPEM, keyPEM []byte
		var err error
		if status.Keyring.Enabled {
			leaf, readErr := c.execRead(ctx, pod.Name, tlsDir+"/leaf.pem")
			if readErr != nil {
				return nil, fmt.Errorf("read managed leaf for %s: %w", pod.Name, readErr)
			}
			certPEM, keyPEM = leaf, leaf
		} else {
			certPEM, err = c.execRead(ctx, pod.Name, dualTrustManualCertPath)
			if err != nil {
				return nil, fmt.Errorf("read manual certificate for %s: %w", pod.Name, err)
			}
			keyPEM, err = c.execRead(ctx, pod.Name, dualTrustManualKeyPath)
			if err != nil {
				return nil, fmt.Errorf("read manual key for %s: %w", pod.Name, err)
			}
		}
		cert, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			return nil, fmt.Errorf("parse source leaf for %s: %w", pod.Name, err)
		}
		sources = append(sources, tlsProbeClient{name: pod.Name, cert: cert})
	}
	return sources, nil
}

// legacyClient loads one preserved manual leaf (the pre-migration identity).
func (c *e2eCluster) legacyClient(ctx context.Context, pods []corev1.Pod) (*tlsProbeClient, error) {
	secret, err := c.client.CoreV1().Secrets(c.namespace).Get(ctx, dualTrustLegacySecretName(), metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	order := make([]string, 0, len(pods)*2)
	for _, pod := range pods {
		order = append(order, pod.Name)
		if ordinal := podOrdinal(pod.Name); ordinal >= 0 {
			order = append(order, strconv.Itoa(ordinal))
		}
	}
	for _, prefix := range order {
		certPEM, certOK := secret.Data[prefix+".crt"]
		keyPEM, keyOK := secret.Data[prefix+".key"]
		if !certOK || !keyOK {
			continue
		}
		cert, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			return nil, fmt.Errorf("parse preserved legacy leaf %s: %w", prefix, err)
		}
		return &tlsProbeClient{name: "legacy/" + prefix, cert: cert}, nil
	}
	return nil, fmt.Errorf("Secret %s/%s has no <pod>.crt/.key pair", c.namespace, secret.Name)
}

// runDualTrustMatrix performs one fresh TLS handshake per ordered pair and
// listener. No connection, tls.Config, or session is reused. Every listener is
// included: the client certificate is irrelevant on :3333, but the server
// certificate still has to verify there.
func (c *e2eCluster) runDualTrustMatrix(ctx context.Context, pods []corev1.Pod, args []string, sources []tlsProbeClient, trust dualTrustTrust) []string {
	c.t.Helper()
	listeners := dualTrustListeners(args)
	var failures []string
	for _, source := range sources {
		for _, destination := range pods {
			serverName := dualTrustServerName(c.namespace, args, destination.Name)
			for _, listener := range listeners {
				addr := net.JoinHostPort(destination.Status.PodIP, strconv.Itoa(listener.port))
				verdict, err := probeFreshTLS(ctx, addr, serverName, source.cert, trust)
				switch {
				case err != nil:
					failures = append(failures, fmt.Sprintf("%s -> %s:%d (%s): probe inconclusive: %v", source.name, destination.Name, listener.port, serverName, err))
				case !verdict.Accepted:
					failures = append(failures, fmt.Sprintf("%s -> %s:%d (%s): client certificate %s", source.name, destination.Name, listener.port, serverName, verdict))
				}
			}
		}
	}
	return failures
}

// verifyLegacyHandshake proves the preserved old leaf is accepted while the
// anchor exists and rejected after prune. Only the mTLS listeners are probed:
// :3333 uses internalHTTPSConfig, which requests no client certificate at all,
// so it can neither accept nor reject a client identity.
func (c *e2eCluster) verifyLegacyHandshake(ctx context.Context, pods []corev1.Pod, args []string, legacy *tlsProbeClient, trust dualTrustTrust, wantAccepted bool, phase dualTrustPhase) {
	c.t.Helper()
	listeners := dualTrustClientCertListeners(args)
	var failures []string
	for _, destination := range pods {
		serverName := dualTrustServerName(c.namespace, args, destination.Name)
		for _, listener := range listeners {
			addr := net.JoinHostPort(destination.Status.PodIP, strconv.Itoa(listener.port))
			verdict, err := probeFreshTLS(ctx, addr, serverName, legacy.cert, trust)
			switch {
			case err != nil:
				failures = append(failures, fmt.Sprintf("legacy -> %s:%d (%s): probe inconclusive: %v", destination.Name, listener.port, serverName, err))
			case verdict.Accepted != wantAccepted:
				failures = append(failures, fmt.Sprintf("legacy -> %s:%d (%s): %s, want accepted=%v", destination.Name, listener.port, serverName, verdict, wantAccepted))
			}
		}
	}
	if len(failures) > 0 {
		c.dumpLogs(ctx)
		c.t.Fatalf("legacy-leaf handshake matrix failed for phase %s:\n%s", phase, strings.Join(failures, "\n"))
	}
	ports := make([]string, 0, len(listeners))
	for _, listener := range listeners {
		ports = append(ports, ":"+strconv.Itoa(listener.port))
	}
	if wantAccepted {
		c.t.Logf("legacy-leaf matrix on mTLS %s: accepted by every managed server (anchor present)", strings.Join(ports, ","))
	} else {
		c.t.Logf("legacy-leaf matrix on mTLS %s: rejected by every managed server (post-prune; :3333 excluded, no client cert requested)", strings.Join(ports, ","))
	}
}

func dualTrustServerName(namespace string, args []string, podName string) string {
	headless := e2eArgValue(args, "--raft-headless-service")
	domain := e2eArgValue(args, "--raft-cluster-domain")
	// The chart passes the literal $(POD_NAMESPACE) to the container args; the
	// verifier already knows the live namespace.
	if value := e2eArgValue(args, "--raft-namespace"); value != "" && value != "$(POD_NAMESPACE)" {
		namespace = value
	}
	if headless == "" || namespace == "" {
		return podName
	}
	name := fmt.Sprintf("%s.%s.%s.svc", podName, headless, namespace)
	if domain != "" {
		name += "." + domain
	}
	return name
}

// dualTrustListener is one TLS listener of a managed server. requiresClientCert
// distinguishes the mTLS Raft/NATS-cluster ports from the internal HTTPS port,
// which requests no client certificate.
type dualTrustListener struct {
	port               int
	requiresClientCert bool
}

func dualTrustListeners(args []string) []dualTrustListener {
	raftPort := dualTrustRaftPort
	if bind := e2eArgValue(args, "--raft-bind-addr"); bind != "" {
		if _, port, err := net.SplitHostPort(bind); err == nil {
			if parsed, convErr := strconv.Atoi(port); convErr == nil && parsed > 0 {
				raftPort = parsed
			}
		}
	}
	natsPort := dualTrustNATSPort
	if value := e2eArgValue(args, "--nats-cluster-port"); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil && parsed > 0 {
			natsPort = parsed
		}
	}
	httpPort := dualTrustInternalHTTPPort
	if value := e2eArgValue(args, "--port"); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil && parsed > 0 {
			httpPort = parsed
		}
	}
	return []dualTrustListener{
		{port: raftPort, requiresClientCert: true},
		{port: natsPort, requiresClientCert: true},
		{port: httpPort},
	}
}

// dualTrustClientCertListeners keeps only the listeners that actually take a
// client-certificate decision.
func dualTrustClientCertListeners(args []string) []dualTrustListener {
	listeners := dualTrustListeners(args)
	out := listeners[:0]
	for _, listener := range listeners {
		if listener.requiresClientCert {
			out = append(out, listener)
		}
	}
	return out
}

// execRead reads one file from a source pod with a read-only `cat` through
// kubectl (inheriting KUBECONFIG or the in-cluster ServiceAccount). The
// verifier never writes to a pod, Secret, StatefulSet, or membership.
func (c *e2eCluster) execRead(ctx context.Context, podName, path string) ([]byte, error) {
	execCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(execCtx, "kubectl", "--namespace", c.namespace, "exec", podName, "-c", "server", "--", "cat", path)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("kubectl exec cat %s on %s: %w (%s)", path, podName, err, strings.TrimSpace(stderr.String()))
	}
	if stdout.Len() == 0 {
		return nil, fmt.Errorf("kubectl exec cat %s on %s returned no data", path, podName)
	}
	return stdout.Bytes(), nil
}
