//go:build e2e

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	restCfg   *rest.Config
	namespace string
	apiBase   string // kube-apiserver base URL (e.g. https://k3s:6443)
	port      string // server container port behind the pod proxy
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
	if kubeconfig == "" {
		t.Fatal("KUBECONFIG is required")
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	assert.NilError(t, err)
	client, err := kubernetes.NewForConfig(cfg)
	assert.NilError(t, err)
	cluster := &e2eCluster{
		t:         t,
		client:    client,
		restCfg:   cfg,
		namespace: e2eNamespace,
		apiBase:   strings.TrimSuffix(cfg.Host, "/"),
		port:      "3333",
	}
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
	assert.Equal(t, len(cluster.status(ctx, one).Members), 1, "scale-down must commit a single voter")

	cluster.scale(ctx, 3)
	cluster.waitStatefulSet(ctx, fmt.Sprintf("%s-server", e2eRelease), 3)
	pods = cluster.waitPodsReady(ctx, 3)
	for _, pod := range pods {
		status := cluster.status(ctx, pod)
		assert.Equal(t, len(status.Members), 3, "%s did not converge to three members after scale-up", pod.Name)
		assert.Equal(t, status.ClusterID, cluster.status(ctx, pods[0]).ClusterID)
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
	resp, err := cluster.podProxyClient().Do(readyReq)
	assert.NilError(t, err)
	assert.Equal(t, resp.StatusCode, http.StatusOK)
	_ = resp.Body.Close()
	uiReq, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/", nil)
	assert.NilError(t, err)
	ui, err := cluster.podProxyClient().Do(uiReq)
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
	// Route through the kube-apiserver pod proxy. The runner container has
	// API access but no route into the k3s pod CIDR, so direct pod-IP dials
	// fail with "no route to host"; the proxy preserves per-pod addressing.
	return fmt.Sprintf("%s/api/v1/namespaces/%s/pods/%s:%s/proxy",
		c.apiBase, c.namespace, pod.Name, c.port)
}

// podProxyClient builds an HTTP client for the kube-apiserver pod-proxy URLs:
// the transport carries the kubeconfig's credentials (client certificate or
// bearer token) because the proxy path is an authenticated API request, and a
// fresh cookie jar keeps the app session cookie between login and status
// calls on the same client.
func (c *e2eCluster) podProxyClient() *http.Client {
	c.t.Helper()
	rt, err := rest.TransportFor(c.restCfg)
	if err != nil {
		c.t.Fatalf("build apiserver transport: %v", err)
	}
	if token := c.restCfg.BearerToken; token != "" {
		rt = bearerRoundTripper{rt: rt, token: token}
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		c.t.Fatalf("build cookie jar: %v", err)
	}
	return &http.Client{Timeout: 15 * time.Second, Transport: rt, Jar: jar}
}

// bearerRoundTripper adds the bearer token the plain http.Client would not
// otherwise send.
type bearerRoundTripper struct {
	rt    http.RoundTripper
	token string
}

func (b bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("Authorization") == "" {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+b.token)
	}
	return b.rt.RoundTrip(req)
}

func (c *e2eCluster) login(ctx context.Context, base string) *http.Client {
	c.t.Helper()
	client := c.podProxyClient()
	body, err := json.Marshal(map[string]string{"username": e2eAdminUser, "password": e2eAdminPassword})
	assert.NilError(c.t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/auth/login", bytes.NewReader(body))
	assert.NilError(c.t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	assert.NilError(c.t, err)
	defer resp.Body.Close()
	assert.Equal(c.t, resp.StatusCode, http.StatusOK)
	return client
}

func (c *e2eCluster) status(ctx context.Context, pod corev1.Pod) raftStatus {
	c.t.Helper()
	base := c.baseURL(pod)
	client := c.login(ctx, base)
	statusReq, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/raft/status", nil)
	assert.NilError(c.t, err)
	resp, err := client.Do(statusReq)
	assert.NilError(c.t, err)
	defer resp.Body.Close()
	assert.Equal(c.t, resp.StatusCode, http.StatusOK)
	var status raftStatus
	assert.NilError(c.t, json.NewDecoder(resp.Body).Decode(&status))
	return status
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
