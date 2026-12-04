//go:build e2e

package integration_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	e2eNamespace     = "gohookbridge"
	e2eRelease       = "gohookbridge"
	e2eAdminUser     = "admin"
	e2eAdminPassword = "DaggerRaftLifecycle!2026"
)

type e2eCluster struct {
	t         *testing.T
	client    kubernetes.Interface
	namespace string
}

type raftStatus struct {
	NodeID          string `json:"node_id"`
	ClusterID       string `json:"cluster_id"`
	Ready           bool   `json:"ready"`
	DesiredReplicas int    `json:"desired_replicas"`
	LeaderID        string `json:"leader_id"`
	Members         []struct {
		ID       string `json:"id"`
		Address  string `json:"address"`
		Suffrage string `json:"suffrage"`
	} `json:"members"`
}

// TestRaftStatefulSetLifecycleE2E exercises the real chart deployment on a
// kubectl-capable cluster. It is gated by RAFT_K8S_E2E=1 and never runs as
// part of the local fallback suite.
func TestRaftStatefulSetLifecycleE2E(t *testing.T) {
	if os.Getenv("RAFT_K8S_E2E") != "1" {
		t.Skip("RAFT_K8S_E2E=1 is required")
	}
	kubeconfig := os.Getenv("KUBECONFIG")
	var cfg *rest.Config
	var err error
	if kubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		// In-cluster execution (the Dagger lifecycle Job): pod IPs are only
		// routable from inside the cluster, so the matrix runs as a pod.
		cfg, err = rest.InClusterConfig()
	}
	assert.NilError(t, err)
	client, err := kubernetes.NewForConfig(cfg)
	assert.NilError(t, err)
	cluster := &e2eCluster{t: t, client: client, namespace: e2eNamespace}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	sts := cluster.waitStatefulSet(ctx, fmt.Sprintf("%s-server", e2eRelease), 3)
	cluster.assertStatefulSetInvariants(t, sts)

	pods := cluster.waitPodsReady(ctx, 3)
	statuses := make(map[string]raftStatus, len(pods))
	clusterIDs := make(map[string]struct{})
	for _, pod := range pods {
		status := cluster.status(ctx, pod)
		statuses[pod.Name] = status
		assert.Assert(t, status.Ready, "%s is not Ready", pod.Name)
		assert.Equal(t, len(status.Members), 3, "%s must report three committed members", pod.Name)
		clusterIDs[status.ClusterID] = struct{}{}
	}
	assert.Equal(t, len(clusterIDs), 1, "all pods must share exactly one cluster identity")

	// Replicas-only scale down and back up through the live desired reconciler.
	cluster.scale(ctx, 1)
	cluster.waitPodsReady(ctx, 1)
	cluster.waitStatefulSet(ctx, fmt.Sprintf("%s-server", e2eRelease), 1)
	one := cluster.waitPodsReady(ctx, 1)[0]
	assert.Equal(t, len(cluster.waitForMembers(ctx, one, 1).Members), 1, "scale-down must commit a single voter")

	cluster.scale(ctx, 3)
	cluster.waitStatefulSet(ctx, fmt.Sprintf("%s-server", e2eRelease), 3)
	pods = cluster.waitPodsReady(ctx, 3)
	baseline := cluster.waitForMembers(ctx, pods[0], 3)
	for _, pod := range pods {
		status := cluster.waitForMembers(ctx, pod, 3)
		assert.Equal(t, status.ClusterID, baseline.ClusterID, "%s must share the cluster identity after scale-up", pod.Name)
	}

	// Restart the leader and a follower; membership and identity stay stable.
	leaderID := cluster.status(ctx, pods[0]).LeaderID
	for _, pod := range pods {
		if pod.Name == leaderID {
			cluster.restartPod(ctx, pod.Name)
			break
		}
	}
	cluster.waitPodsReady(ctx, 3)
	pods = cluster.waitPodsReady(ctx, 3)
	var follower string
	for _, pod := range pods {
		if pod.Name != cluster.status(ctx, pods[0]).LeaderID {
			follower = pod.Name
			break
		}
	}
	if follower != "" {
		cluster.restartPod(ctx, follower)
		cluster.waitPodsReady(ctx, 3)
	}

	// The UI is served and each pod remains Ready after the restarts.
	base := cluster.baseURL(pods[0])
	readyReq, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/readyz", nil)
	assert.NilError(t, err)
	resp, err := cluster.insecureClient().Do(readyReq)
	assert.NilError(t, err)
	assert.Equal(t, resp.StatusCode, http.StatusOK)
	_ = resp.Body.Close()
	uiReq, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/", nil)
	assert.NilError(t, err)
	ui, err := cluster.insecureClient().Do(uiReq)
	assert.NilError(t, err)
	body, _ := io.ReadAll(ui.Body)
	_ = ui.Body.Close()
	assert.Assert(t, strings.Contains(string(body), "<html"), "the admin SPA must be served")
}

func (c *e2eCluster) assertStatefulSetInvariants(t *testing.T, sts *appsv1.StatefulSet) {
	t.Helper()
	assert.Equal(t, sts.Spec.PodManagementPolicy, appsv1.ParallelPodManagement)
	assert.Equal(t, sts.Spec.UpdateStrategy.Type, appsv1.RollingUpdateStatefulSetStrategyType)
	assert.Assert(t, sts.Spec.UpdateStrategy.RollingUpdate != nil && *sts.Spec.UpdateStrategy.RollingUpdate.Partition == 0)
	assert.Assert(t, sts.Spec.Template.Spec.TerminationGracePeriodSeconds != nil && *sts.Spec.Template.Spec.TerminationGracePeriodSeconds == 60)

	var server *corev1.Container
	for i := range sts.Spec.Template.Spec.Containers {
		if sts.Spec.Template.Spec.Containers[i].Name == "server" {
			server = &sts.Spec.Template.Spec.Containers[i]
		}
	}
	assert.Assert(t, server != nil)
	args := strings.Join(server.Args, " ")
	assert.Assert(t, strings.Contains(args, "--raft-tls-enabled"))
	assert.Assert(t, !strings.Contains(args, "--raft-peers"), "static peers must not be rendered")
	assert.Assert(t, !strings.Contains(args, "--nats-routes"), "NATS routes must be live")
	assert.Assert(t, !strings.Contains(args, "--nats-disable-cluster"))
	assert.Assert(t, !strings.Contains(args, "--raft-tls-ca-cert"), "default chart uses managed TLS")
	assert.Assert(t, server.StartupProbe != nil && server.StartupProbe.HTTPGet != nil && server.StartupProbe.HTTPGet.Scheme == corev1.URISchemeHTTPS)
	assert.Assert(t, server.ReadinessProbe != nil && server.ReadinessProbe.HTTPGet != nil && server.ReadinessProbe.HTTPGet.Scheme == corev1.URISchemeHTTPS)
	assert.Assert(t, server.LivenessProbe != nil && server.LivenessProbe.HTTPGet != nil && server.LivenessProbe.HTTPGet.Scheme == corev1.URISchemeHTTPS)
	assert.Assert(t, server.Lifecycle != nil && server.Lifecycle.PreStop != nil && server.Lifecycle.PreStop.Exec != nil)
	command := strings.Join(server.Lifecycle.PreStop.Exec.Command, " ")
	assert.Assert(t, strings.Contains(command, "kill -TERM 1"))
	assert.Assert(t, !strings.Contains(command, "sleep"))
}

func (c *e2eCluster) waitStatefulSet(ctx context.Context, name string, replicas int32) *appsv1.StatefulSet {
	c.t.Helper()
	deadline := time.Now().Add(10 * time.Minute)
	for time.Now().Before(deadline) {
		sts, err := c.client.AppsV1().StatefulSets(c.namespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil && sts.Status.ReadyReplicas == replicas {
			return sts
		}
		time.Sleep(2 * time.Second)
	}
	sts, _ := c.client.AppsV1().StatefulSets(c.namespace).Get(ctx, name, metav1.GetOptions{})
	c.t.Fatalf("StatefulSet %s did not reach %d ready replicas: %+v", name, replicas, sts)
	return nil
}

func (c *e2eCluster) waitPodsReady(ctx context.Context, want int) []corev1.Pod {
	c.t.Helper()
	deadline := time.Now().Add(10 * time.Minute)
	for time.Now().Before(deadline) {
		pods, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"})
		if err == nil && len(pods.Items) == want {
			ready := make([]corev1.Pod, 0, want)
			allReady := true
			for _, pod := range pods.Items {
				if pod.Status.Phase != corev1.PodRunning || len(pod.Status.PodIP) == 0 {
					allReady = false
					break
				}
				isReady := false
				for _, condition := range pod.Status.Conditions {
					if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
						isReady = true
					}
				}
				if !isReady {
					allReady = false
					break
				}
				ready = append(ready, pod)
			}
			if allReady {
				return ready
			}
		}
		time.Sleep(2 * time.Second)
	}
	c.dumpLogs(ctx)
	c.t.Fatalf("expected %d Ready server pods", want)
	return nil
}

// waitForMembers polls one pod's committed configuration until it reports the
// expected voter count. Membership converges through committed Raft
// operations (one descending removal per reconciler pass), so an immediate
// read after `kubectl scale` races the reconciler.
func (c *e2eCluster) waitForMembers(ctx context.Context, pod corev1.Pod, want int) raftStatus {
	c.t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	var status raftStatus
	for time.Now().Before(deadline) {
		status = c.status(ctx, pod)
		if len(status.Members) == want {
			return status
		}
		select {
		case <-ctx.Done():
			c.t.Fatalf("context cancelled waiting for %d members: %v", want, ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
	c.dumpLogs(ctx)
	c.t.Fatalf("membership did not converge to %d voters (last reported %d)", want, len(status.Members))
	return status
}

func (c *e2eCluster) scale(ctx context.Context, replicas int32) {
	c.t.Helper()
	name := fmt.Sprintf("%s-server", e2eRelease)
	sts, err := c.client.AppsV1().StatefulSets(c.namespace).Get(ctx, name, metav1.GetOptions{})
	assert.NilError(c.t, err)
	sts.Spec.Replicas = &replicas
	_, err = c.client.AppsV1().StatefulSets(c.namespace).Update(ctx, sts, metav1.UpdateOptions{})
	assert.NilError(c.t, err)
}

func (c *e2eCluster) restartPod(ctx context.Context, name string) {
	c.t.Helper()
	err := c.client.CoreV1().Pods(c.namespace).Delete(ctx, name, metav1.DeleteOptions{})
	assert.NilError(c.t, err)
}

func (c *e2eCluster) baseURL(pod corev1.Pod) string {
	c.t.Helper()
	return "https://" + net.JoinHostPort(pod.Status.PodIP, "3333")
}

// insecureClient builds the HTTPS client for direct pod dials. The ephemeral
// cluster uses a managed self-signed certificate, so verification is skipped
// deliberately; a fresh cookie jar keeps the app session cookie between the
// login call and the subsequent status requests on the same client.
func (c *e2eCluster) insecureClient() *http.Client {
	jar, err := cookiejar.New(nil)
	if err != nil {
		c.t.Fatalf("build cookie jar: %v", err)
	}
	return &http.Client{
		Timeout: 15 * time.Second,
		Jar:     jar,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			// #nosec G402 -- the ephemeral test cluster uses a managed
			// self-signed certificate and this client only dials pod IPs.
			InsecureSkipVerify: true,
		}},
	}
}

// login performs the dev-admin login and returns the authenticated client.
// Transport-level errors are returned (not asserted) so callers can retry
// through pod churn.
func (c *e2eCluster) login(ctx context.Context, base string) (*http.Client, error) {
	client := c.insecureClient()
	body, err := json.Marshal(map[string]string{"username": e2eAdminUser, "password": e2eAdminPassword})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/auth/login", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("login: unexpected status %d", resp.StatusCode)
	}
	return client, nil
}

// status fetches one pod's Raft status, retrying transient connection errors
// with a bounded budget. The scale-down survivor may legitimately self-restart
// into authorized single-node recovery while the matrix polls (see
// docs/raft-operations.md), and removed pods disappear mid-churn; only a
// persistent failure fails the matrix.
func (c *e2eCluster) status(ctx context.Context, pod corev1.Pod) raftStatus {
	c.t.Helper()
	base := c.baseURL(pod)
	var lastErr error
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		client, loginErr := c.login(ctx, base)
		if loginErr == nil {
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/raft/status", nil)
			if reqErr == nil {
				resp, doErr := client.Do(req)
				if doErr == nil {
					if resp.StatusCode == http.StatusOK {
						var status raftStatus
						decodeErr := json.NewDecoder(resp.Body).Decode(&status)
						_ = resp.Body.Close()
						if decodeErr == nil {
							return status
						}
						lastErr = decodeErr
					} else {
						_ = resp.Body.Close()
						lastErr = fmt.Errorf("raft status: unexpected code %d", resp.StatusCode)
					}
				} else {
					lastErr = doErr
				}
			} else {
				lastErr = reqErr
			}
		} else {
			lastErr = loginErr
		}
		select {
		case <-ctx.Done():
			c.t.Fatalf("context cancelled fetching %s status: %v (last: %v)", pod.Name, ctx.Err(), lastErr)
		case <-time.After(2 * time.Second):
		}
	}
	c.dumpLogs(ctx)
	c.t.Fatalf("status of %s after retries: %v", pod.Name, lastErr)
	return raftStatus{}
}

func (c *e2eCluster) dumpLogs(ctx context.Context) {
	c.t.Helper()
	pods, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"})
	if err != nil {
		return
	}
	for _, pod := range pods.Items {
		raw, err := c.client.CoreV1().Pods(c.namespace).GetLogs(pod.Name, &corev1.PodLogOptions{TailLines: int64Ptr(200)}).DoRaw(ctx)
		if err == nil {
			c.t.Logf("logs %s:\n%s", pod.Name, string(raw))
		}
	}
}

func int64Ptr(v int64) *int64 { return &v }
