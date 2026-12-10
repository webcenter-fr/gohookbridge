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
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	e2eNamespace     = "gohookbridge"
	e2eRelease       = "gohookbridge"
	e2eAdminUser     = "admin"
	e2eAdminPassword = "DaggerRaftLifecycle!2026"

	e2eMemberTimeout  = 3 * time.Minute
	e2eShrinkTimeout  = 8 * time.Minute
	e2eScaleUpTimeout = 10 * time.Minute
)

// e2eAdminPasswordValue allows a live (for example `home`) run to override the
// Dagger-only default. The value is never logged.
func e2eAdminPasswordValue() string {
	if value := os.Getenv("RAFT_E2E_ADMIN_PASSWORD"); value != "" {
		return value
	}
	return e2eAdminPassword
}

type e2eCluster struct {
	t          *testing.T
	client     kubernetes.Interface
	restConfig *rest.Config
	namespace  string

	baselineUIDs     map[string]types.UID
	baselineRestarts map[string]int32
	expectedRestarts map[string]bool
	logErrors        []string
}

type raftConfigStatus struct {
	Available   bool   `json:"available"`
	Source      string `json:"source"`
	Index       uint64 `json:"index"`
	SelfPresent bool   `json:"self_present"`
	Error       string `json:"error"`
	Members     []struct {
		ID       string `json:"id"`
		Address  string `json:"address"`
		Suffrage string `json:"suffrage"`
	} `json:"members"`
}

type raftStatus struct {
	NodeID            string            `json:"node_id"`
	ClusterID         string            `json:"cluster_id"`
	Ready             bool              `json:"ready"`
	DesiredReplicas   int               `json:"desired_replicas"`
	DesiredGeneration int64             `json:"desired_generation"`
	LeaderID          string            `json:"leader_id"`
	Term              uint64            `json:"term"`
	AppliedIndex      uint64            `json:"applied_index"`
	CommittedIndex    uint64            `json:"committed_index"`
	LastIndex         uint64            `json:"last_index"`
	LatestConfig      raftConfigStatus  `json:"latest_config"`
	CommittedConfig   raftConfigStatus  `json:"committed_config"`
	Keyring           raftKeyringStatus `json:"keyring"`
	Members           []struct {
		ID       string `json:"id"`
		Address  string `json:"address"`
		Suffrage string `json:"suffrage"`
	} `json:"members"`
	Drain struct {
		Draining         bool   `json:"draining"`
		Mode             string `json:"mode"`
		LastError        string `json:"last_error"`
		Removed          bool   `json:"removed"`
		TombstonePresent bool   `json:"tombstone_present"`
	} `json:"drain"`
}

// TestRaftStatefulSetLifecycleE2E exercises a healthy lifecycle on the real
// chart deployment. Direct 3->1 (with a removed leader) is the primary
// scale-down assertion; stepwise 3->2->1 remains an additional case. Both
// require drain-marker evidence from every removed Pod.
func TestRaftStatefulSetLifecycleE2E(t *testing.T) {
	cluster, ctx, cancel := newE2ECluster(t)
	defer cancel()
	defer cluster.restoreCluster()

	pods := cluster.stablePods(ctx)
	baseline := cluster.status(ctx, pods[0].Name)
	assertSingleClusterID(ctx, t, cluster, pods)
	requireMemberIDs(t, baseline, serverIDs(3))
	cluster.assertStatefulSetInvariants(t, cluster.waitStatefulSet(ctx, fmt.Sprintf("%s-server", e2eRelease), 3))
	cluster.setBaseline(pods)
	cluster.recordTimeline(ctx, "baseline")

	// A replicated write must survive both shrink paths.
	channelID := fmt.Sprintf("lifecycle-%d", time.Now().Unix())
	cluster.createChannel(ctx, pods[0].Name, channelID)
	for _, pod := range pods {
		cluster.requireChannel(ctx, pod.Name, channelID)
	}

	// Primary case: direct 3->1 with a removed leader. Every removed Pod must
	// log the drain enter/exit markers, the survivor must keep its UID and the
	// cluster identity, and the retained write must still be served.
	cluster.ensureRemovedLeader(ctx)
	cluster.setBaseline(cluster.waitPodsReady(ctx, 3))
	cluster.recordTimeline(ctx, "direct-shrink-leader-selected")
	cluster.scaleWithDrainEvidence(ctx, 1)
	one := cluster.waitPodsReady(ctx, 1)[0]
	cluster.checkSurvivors(ctx, []string{"gohookbridge-server-0"})
	status := cluster.waitForMemberIDs(ctx, "gohookbridge-server-0", []string{"gohookbridge-server-0"})
	assert.Equal(t, status.ClusterID, baseline.ClusterID, "direct scale-down must preserve the cluster identity")
	t.Logf("direct 3->1 evidence: cluster_id=%s baseline_members=%v final_members=%v survivor_uid=%s survivor_restarts=%d",
		status.ClusterID, memberIDs(baseline), memberIDs(status), one.UID, containerRestarts(one))
	cluster.assertNoRecovery(ctx, "healthy direct scale-down to 1")
	cluster.requireChannel(ctx, one.Name, channelID)
	cluster.setBaseline([]corev1.Pod{one})
	cluster.recordTimeline(ctx, "direct-scaled-to-1")

	// Restore three voters before measuring the stepwise path.
	cluster.scale(ctx, 3)
	cluster.waitStatefulSet(ctx, fmt.Sprintf("%s-server", e2eRelease), 3)
	pods = cluster.waitPodsReady(ctx, 3)
	cluster.checkSurvivorsExceptNew(pods)
	status = cluster.waitForMemberIDs(ctx, pods[0].Name, serverIDs(3))
	assert.Equal(t, status.ClusterID, baseline.ClusterID, "scale-up must preserve the cluster identity")
	assertSingleClusterID(ctx, t, cluster, pods)
	for _, pod := range pods {
		cluster.waitForChannel(ctx, pod.Name, channelID)
	}
	cluster.setBaseline(pods)
	cluster.recordTimeline(ctx, "restored-to-3-after-direct")

	// Additional case: stepwise 3->2->1 keeps quorum at every step.
	cluster.ensureSurvivorLeader(ctx)
	cluster.setBaseline(cluster.waitPodsReady(ctx, 3))
	cluster.recordTimeline(ctx, "stepwise-shrink-leader-selected")
	cluster.scaleWithDrainEvidence(ctx, 2)
	cluster.waitStatefulSet(ctx, fmt.Sprintf("%s-server", e2eRelease), 2)
	cluster.waitPodsReady(ctx, 2)
	cluster.checkSurvivors(ctx, []string{"gohookbridge-server-0", "gohookbridge-server-1"})
	status = cluster.waitForMemberIDs(ctx, "gohookbridge-server-0", []string{"gohookbridge-server-0", "gohookbridge-server-1"})
	assert.Equal(t, status.ClusterID, baseline.ClusterID, "scale-down must preserve the cluster identity")
	cluster.setBaseline(cluster.waitPodsReady(ctx, 2))
	cluster.recordTimeline(ctx, "scaled-to-2")

	cluster.scaleWithDrainEvidence(ctx, 1)
	cluster.waitStatefulSet(ctx, fmt.Sprintf("%s-server", e2eRelease), 1)
	one = cluster.waitPodsReady(ctx, 1)[0]
	cluster.checkSurvivors(ctx, []string{"gohookbridge-server-0"})
	status = cluster.waitForMemberIDs(ctx, "gohookbridge-server-0", []string{"gohookbridge-server-0"})
	assert.Equal(t, status.ClusterID, baseline.ClusterID, "scale-down must preserve the cluster identity")
	cluster.assertNoRecovery(ctx, "healthy stepwise scale-down to 1")
	cluster.requireChannel(ctx, one.Name, channelID)
	cluster.setBaseline([]corev1.Pod{one})
	cluster.recordTimeline(ctx, "scaled-to-1")

	// Scale back up stepwise with exact IDs after every step.
	for _, want := range []int{2, 3} {
		cluster.scale(ctx, int32(want))
		cluster.waitStatefulSet(ctx, fmt.Sprintf("%s-server", e2eRelease), int32(want))
		pods = cluster.waitPodsReady(ctx, want)
		cluster.checkSurvivorsExceptNew(pods)
		status = cluster.waitForMemberIDs(ctx, pods[0].Name, serverIDs(want))
		assert.Equal(t, status.ClusterID, baseline.ClusterID, "scale-up must preserve the cluster identity")
		assertSingleClusterID(ctx, t, cluster, pods)
		cluster.setBaseline(pods)
		cluster.recordTimeline(ctx, fmt.Sprintf("scaled-to-%d", want))
	}

	// Restart the leader and a follower: exact membership and identity stay
	// stable, and only the targeted Pod gets a new UID.
	leaderID := cluster.status(ctx, pods[0].Name).LeaderID
	cluster.restartExpected(ctx, leaderID)
	pods = cluster.waitPodsReady(ctx, 3)
	cluster.requireExactMembership(ctx, serverIDs(3))
	assertSingleClusterID(ctx, t, cluster, pods)
	cluster.setBaseline(pods)

	follower := ""
	currentLeader := cluster.status(ctx, pods[0].Name).LeaderID
	for _, pod := range pods {
		if pod.Name != currentLeader {
			follower = pod.Name
			break
		}
	}
	if follower != "" {
		cluster.restartExpected(ctx, follower)
		pods = cluster.waitPodsReady(ctx, 3)
		cluster.requireExactMembership(ctx, serverIDs(3))
		assertSingleClusterID(ctx, t, cluster, pods)
		cluster.setBaseline(pods)
	}
	cluster.recordTimeline(ctx, "after-restarts")

	// The UI is served and each pod remains Ready after the restarts.
	pods = cluster.waitPodsReady(ctx, 3)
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

// TestRaftParallelColdStartE2E deletes all three Pod objects in one API call
// (the equivalent of `kubectl delete pod <0> <1> <2>`), retains the PVCs, and
// proves Parallel reform quorum with the exact original member IDs and cluster
// identity.
func TestRaftParallelColdStartE2E(t *testing.T) {
	cluster, ctx, cancel := newE2ECluster(t)
	defer cancel()
	defer cluster.restoreCluster()

	pods := cluster.stablePods(ctx)
	baseline := cluster.status(ctx, pods[0].Name)
	requireMemberIDs(t, baseline, serverIDs(3))
	assertSingleClusterID(ctx, t, cluster, pods)
	cluster.setBaseline(pods)
	oldUIDs := podUIDs(pods)
	pvcs, err := cluster.client.CoreV1().PersistentVolumeClaims(e2eNamespace).List(ctx, metav1.ListOptions{})
	assert.NilError(t, err)
	assert.Equal(t, len(pvcs.Items), 3, "the baseline must retain three Raft PVCs")

	assert.NilError(t, cluster.client.CoreV1().Pods(e2eNamespace).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/component=server",
	}))
	cluster.recordTimeline(ctx, "deleted-all-pods")

	pods = cluster.waitPodsReadyWithNewUIDs(ctx, oldUIDs)
	cluster.setBaseline(pods)
	status := cluster.waitForMemberIDs(ctx, pods[0].Name, serverIDs(3))
	assert.Equal(t, status.ClusterID, baseline.ClusterID, "cold start must reuse the existing cluster identity")
	assertSingleClusterID(ctx, t, cluster, pods)
	pvcs, err = cluster.client.CoreV1().PersistentVolumeClaims(e2eNamespace).List(ctx, metav1.ListOptions{})
	assert.NilError(t, err)
	assert.Equal(t, len(pvcs.Items), 3, "the PVCs must be retained across simultaneous Pod deletion")

	// A replicated write survives the cold start and is visible on every node.
	channelID := fmt.Sprintf("cold-start-%d", time.Now().Unix())
	cluster.createChannel(ctx, pods[0].Name, channelID)
	for _, pod := range pods {
		cluster.requireChannel(ctx, pod.Name, channelID)
	}
	cluster.recordTimeline(ctx, "cold-start-converged")
}

// TestRaftExistingPodContainerRestartE2E restarts only the container inside an
// existing Pod object (no Pod deletion) and proves membership and identity are
// unchanged. This is deliberately not described as "any node reboot".
func TestRaftExistingPodContainerRestartE2E(t *testing.T) {
	cluster, ctx, cancel := newE2ECluster(t)
	defer cancel()
	defer cluster.restoreCluster()

	pods := cluster.stablePods(ctx)
	baseline := cluster.status(ctx, pods[0].Name)
	requireMemberIDs(t, baseline, serverIDs(3))
	assertSingleClusterID(ctx, t, cluster, pods)
	cluster.setBaseline(pods)

	leaderID := cluster.status(ctx, pods[0].Name).LeaderID
	target := ""
	for _, pod := range pods {
		if pod.Name != leaderID {
			target = pod.Name
			break
		}
	}
	if target == "" {
		t.Fatal("no follower available for a container restart")
	}
	oldUID := cluster.baselineUIDs[target]
	oldRestarts := cluster.baselineRestarts[target]

	// Terminating PID 1 makes kubelet restart the container in place. Mark it
	// as expected so checkPodDrift does not treat the intended restart as
	// churn; setBaseline clears the expectation after verification.
	cluster.expectedRestarts[target] = true
	cluster.execInContainer(ctx, target, "sh", "-c", "kill -TERM 1")
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		pod, err := cluster.client.CoreV1().Pods(e2eNamespace).Get(ctx, target, metav1.GetOptions{})
		if err == nil && pod.UID == oldUID && containerRestarts(*pod) > oldRestarts && podReady(*pod) {
			break
		}
		time.Sleep(2 * time.Second)
	}
	pod, err := cluster.client.CoreV1().Pods(e2eNamespace).Get(ctx, target, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, pod.UID, oldUID, "a container restart must not replace the Pod object")
	assert.Assert(t, containerRestarts(*pod) > oldRestarts, "the container must have restarted")

	pods = cluster.waitPodsReady(ctx, 3)
	status := cluster.waitForMemberIDs(ctx, "gohookbridge-server-0", serverIDs(3))
	assert.Equal(t, status.ClusterID, baseline.ClusterID, "a container restart must preserve the cluster identity")
	for _, other := range pods {
		if other.Name == target {
			continue
		}
		assert.Equal(t, other.UID, cluster.baselineUIDs[other.Name], "%s must not be replaced", other.Name)
	}
	assertSingleClusterID(ctx, t, cluster, pods)
	cluster.setBaseline(pods)
	cluster.recordTimeline(ctx, "container-restart-converged")
}

// TestRaftScaleDownExperimentE2E is the D8 discriminating harness. Run it
// against an install at each grace value with RAFT_K8S_EXPERIMENT=1,
// RAFT_K8S_E2E=1 and RAFT_EXPERIMENT_GRACE=60 or 120. It performs three
// measured direct 3->1 shrink repetitions per invocation, records the
// timestamped evidence, and prints an H1-H5 classification. It never selects a
// remedy branch itself.
func TestRaftScaleDownExperimentE2E(t *testing.T) {
	requireExperimentEnv(t)
	grace := experimentGrace(t)

	cluster, ctx, cancel := newE2ECluster(t)
	defer cancel()
	sts := cluster.waitStatefulSet(ctx, fmt.Sprintf("%s-server", e2eRelease), 3)
	assert.Equal(t, int(*sts.Spec.Template.Spec.TerminationGracePeriodSeconds), grace,
		"the deployed termination grace period must match RAFT_EXPERIMENT_GRACE")

	for rep := 1; rep <= 3; rep++ {
		pods := cluster.waitPodsReady(ctx, 3)
		baselineStatus := cluster.status(ctx, pods[0].Name)
		requireMemberIDs(t, baselineStatus, serverIDs(3))
		assertSingleClusterID(ctx, t, cluster, pods)
		cluster.ensureRemovedLeader(ctx)
		cluster.setBaseline(pods)
		before := cluster.experimentSnapshot(ctx, pods)

		probes := cluster.beginProbes(ctx, pods)
		start := time.Now()
		cluster.scale(ctx, 1)
		cluster.releaseProbes(probes)
		observation := cluster.observeShrink(ctx, start, before)
		evidence := cluster.finishProbes(probes)
		observation.Evidence = &evidence
		elapsed := time.Since(start)
		outcome := classifyExperiment(observation, elapsed, time.Duration(grace)*time.Second)
		logged := observation
		logged.Evidence = nil
		t.Logf("D8 EXPERIMENT grace=%ds rep=%d elapsed=%s outcome=%s observation=%+v", grace, rep, elapsed, outcome, logged)
		cluster.logProbeEvidence(t, fmt.Sprintf("direct-3to1-grace-%d-rep-%d", grace, rep), evidence)

		// Restore the baseline for the next repetition without hiding
		// evidence from this one. Reset the drift baseline so an observed
		// recovery restart is recorded, not re-raised during restore.
		cluster.setBaseline(cluster.waitPodsReady(ctx, 1))
		cluster.scale(ctx, 3)
		cluster.waitStatefulSet(ctx, fmt.Sprintf("%s-server", e2eRelease), 3)
		restored := cluster.waitPodsReady(ctx, 3)
		cluster.waitForMemberIDs(ctx, restored[0].Name, serverIDs(3))
		cluster.setBaseline(restored)
		cluster.recordTimeline(ctx, fmt.Sprintf("experiment-grace-%d-rep-%d-restored", grace, rep))
	}
}

func newE2ECluster(t *testing.T) (*e2eCluster, context.Context, context.CancelFunc) {
	t.Helper()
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
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	return &e2eCluster{
		t:                t,
		client:           client,
		restConfig:       cfg,
		namespace:        e2eNamespace,
		baselineUIDs:     map[string]types.UID{},
		baselineRestarts: map[string]int32{},
		expectedRestarts: map[string]bool{},
	}, ctx, cancel
}

func (c *e2eCluster) assertStatefulSetInvariants(t *testing.T, sts *appsv1.StatefulSet) {
	t.Helper()
	assert.Equal(t, sts.Spec.PodManagementPolicy, appsv1.ParallelPodManagement)
	assert.Equal(t, sts.Spec.UpdateStrategy.Type, appsv1.RollingUpdateStatefulSetStrategyType)
	assert.Assert(t, sts.Spec.UpdateStrategy.RollingUpdate != nil && *sts.Spec.UpdateStrategy.RollingUpdate.Partition == 0)
	assert.Assert(t, sts.Spec.Template.Spec.TerminationGracePeriodSeconds != nil)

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

// stablePods waits for exactly three Ready voters whose UIDs and restart
// counts stop changing for a short window. It isolates each test from a
// preceding failure's recovery churn.
func (c *e2eCluster) stablePods(ctx context.Context) []corev1.Pod {
	c.t.Helper()
	for attempt := 0; attempt < 20; attempt++ {
		pods := c.waitPodsReady(ctx, 3)
		status, err := c.statusOnce(ctx, pods[0].Name)
		if err != nil || !equalStringSets(memberIDs(status), serverIDs(3)) {
			time.Sleep(2 * time.Second)
			continue
		}
		c.setBaseline(pods)
		time.Sleep(3 * time.Second)
		after, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"})
		if err != nil || len(after.Items) != 3 {
			continue
		}
		stable := true
		for _, pod := range after.Items {
			uid, known := c.baselineUIDs[pod.Name]
			if !known || uid != pod.UID || containerRestarts(pod) != c.baselineRestarts[pod.Name] {
				stable = false
			}
		}
		if stable {
			return c.waitPodsReady(ctx, 3)
		}
	}
	c.t.Fatal("cluster did not stabilize at three voters")
	return nil
}

// restoreCluster leaves the shared fixture at three replicas even when a test
// fails, so one failure cannot cascade into every later test.
func (c *e2eCluster) restoreCluster() {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), e2eScaleUpTimeout)
	defer cancel()
	name := fmt.Sprintf("%s-server", e2eRelease)
	sts, err := c.client.AppsV1().StatefulSets(c.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		c.t.Logf("cleanup: read StatefulSet: %v", err)
		return
	}
	replicas := int32(3)
	if sts.Spec.Replicas != nil && *sts.Spec.Replicas == replicas {
		return
	}
	sts.Spec.Replicas = &replicas
	if _, err := c.client.AppsV1().StatefulSets(c.namespace).Update(ctx, sts, metav1.UpdateOptions{}); err != nil {
		c.t.Logf("cleanup: restore replicas: %v", err)
		return
	}
	deadline := time.Now().Add(e2eScaleUpTimeout)
	for time.Now().Before(deadline) {
		pods, listErr := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"})
		if listErr == nil && len(pods.Items) == 3 {
			allReady := true
			for _, pod := range pods.Items {
				if !podReady(pod) {
					allReady = false
				}
			}
			if allReady {
				return
			}
		}
		time.Sleep(2 * time.Second)
	}
	c.t.Logf("cleanup: cluster did not return to three Ready replicas")
}

func (c *e2eCluster) waitStatefulSet(ctx context.Context, name string, replicas int32) *appsv1.StatefulSet {
	c.t.Helper()
	deadline := time.Now().Add(e2eScaleUpTimeout)
	for time.Now().Before(deadline) {
		sts, err := c.client.AppsV1().StatefulSets(c.namespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil && sts.Status.ReadyReplicas == replicas && sts.Status.ObservedGeneration >= sts.Generation {
			return sts
		}
		time.Sleep(2 * time.Second)
	}
	sts, _ := c.client.AppsV1().StatefulSets(c.namespace).Get(ctx, name, metav1.GetOptions{})
	c.dumpLogs(ctx)
	c.t.Fatalf("StatefulSet %s did not reach %d ready replicas: %+v", name, replicas, sts)
	return nil
}

func (c *e2eCluster) waitPodsReady(ctx context.Context, want int) []corev1.Pod {
	c.t.Helper()
	deadline := time.Now().Add(e2eScaleUpTimeout)
	for time.Now().Before(deadline) {
		pods, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"})
		if err == nil && len(pods.Items) == want {
			sort.Slice(pods.Items, func(i, j int) bool { return pods.Items[i].Name < pods.Items[j].Name })
			allReady := true
			for _, pod := range pods.Items {
				if !podReady(pod) {
					allReady = false
					break
				}
			}
			if allReady {
				return pods.Items
			}
		}
		time.Sleep(2 * time.Second)
	}
	c.dumpLogs(ctx)
	c.t.Fatalf("expected %d Ready server pods", want)
	return nil
}

// waitPodsReadyWithNewUIDs waits for a full Ready set whose Pod UIDs all
// differ from the pre-deletion set. Terminating pods can still report Ready,
// so readiness alone is not evidence of recreation.
func (c *e2eCluster) waitPodsReadyWithNewUIDs(ctx context.Context, old map[string]types.UID) []corev1.Pod {
	c.t.Helper()
	deadline := time.Now().Add(e2eScaleUpTimeout)
	for time.Now().Before(deadline) {
		pods, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"})
		if err == nil && len(pods.Items) == 3 {
			recreated := true
			allReady := true
			for _, pod := range pods.Items {
				if old[pod.Name] == pod.UID {
					recreated = false
				}
				if !podReady(pod) {
					allReady = false
				}
			}
			if recreated && allReady {
				sort.Slice(pods.Items, func(i, j int) bool { return pods.Items[i].Name < pods.Items[j].Name })
				return pods.Items
			}
		}
		time.Sleep(2 * time.Second)
	}
	c.dumpLogs(ctx)
	c.t.Fatal("the three Pod objects were not recreated with new UIDs")
	return nil
}

func podReady(pod corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodRunning || len(pod.Status.PodIP) == 0 {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func containerRestarts(pod corev1.Pod) int32 {
	var total int32
	for _, status := range pod.Status.ContainerStatuses {
		total += status.RestartCount
	}
	return total
}

func podUIDs(pods []corev1.Pod) map[string]types.UID {
	out := make(map[string]types.UID, len(pods))
	for _, pod := range pods {
		out[pod.Name] = pod.UID
	}
	return out
}

func serverIDs(want int) []string {
	ids := make([]string, 0, want)
	for i := 0; i < want; i++ {
		ids = append(ids, fmt.Sprintf("gohookbridge-server-%d", i))
	}
	return ids
}

func memberIDs(status raftStatus) []string {
	ids := make([]string, 0, len(status.Members))
	for _, member := range status.Members {
		ids = append(ids, member.ID)
	}
	sort.Strings(ids)
	return ids
}

func requireMemberIDs(t *testing.T, status raftStatus, exactIDs []string) {
	t.Helper()
	want := append([]string(nil), exactIDs...)
	sort.Strings(want)
	got := memberIDs(status)
	if !equalStringSets(got, want) {
		t.Fatalf("committed membership must contain exactly the expected ordinal IDs: got %v want %v", got, want)
	}
}

func (c *e2eCluster) setBaseline(pods []corev1.Pod) {
	c.baselineUIDs = make(map[string]types.UID, len(pods))
	c.baselineRestarts = make(map[string]int32, len(pods))
	for _, pod := range pods {
		c.baselineUIDs[pod.Name] = pod.UID
		c.baselineRestarts[pod.Name] = containerRestarts(pod)
	}
	c.expectedRestarts = map[string]bool{}
}

// checkSurvivors proves the named surviving Pods kept their UID and restart
// count. Any unexpected restart or recovery log is a hard failure.
func (c *e2eCluster) checkSurvivors(ctx context.Context, names []string) {
	c.t.Helper()
	pods, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"})
	assert.NilError(c.t, err)
	byName := make(map[string]corev1.Pod, len(pods.Items))
	for _, pod := range pods.Items {
		byName[pod.Name] = pod
	}
	for _, name := range names {
		pod, ok := byName[name]
		if !ok {
			c.t.Fatalf("expected surviving Pod %s is absent", name)
		}
		if uid, known := c.baselineUIDs[name]; known {
			assert.Equal(c.t, pod.UID, uid, "%s must not be replaced during a healthy shrink", name)
		}
		if restarts, known := c.baselineRestarts[name]; known {
			assert.Assert(c.t, containerRestarts(pod) <= restarts, "%s must not restart during a healthy shrink", name)
		}
	}
	c.assertNoRecovery(ctx, "healthy shrink survivors")
}

// checkSurvivorsExceptNew asserts every previously known Pod kept its UID
// while allowing the expected new ordinal Pods of a scale-up.
func (c *e2eCluster) checkSurvivorsExceptNew(pods []corev1.Pod) {
	c.t.Helper()
	for _, pod := range pods {
		if uid, known := c.baselineUIDs[pod.Name]; known {
			assert.Equal(c.t, pod.UID, uid, "%s must not be replaced during scale-up", pod.Name)
		}
	}
}

func (c *e2eCluster) restartExpected(ctx context.Context, name string) {
	c.t.Helper()
	before, err := c.client.CoreV1().Pods(c.namespace).Get(ctx, name, metav1.GetOptions{})
	assert.NilError(c.t, err)
	c.expectedRestarts[name] = true
	assert.NilError(c.t, c.client.CoreV1().Pods(c.namespace).Delete(ctx, name, metav1.DeleteOptions{}))
	// StatefulSet recreates a same-named Pod, so there may be no NotFound
	// window. Wait for the UID to change instead.
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		pod, getErr := c.client.CoreV1().Pods(c.namespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(getErr) || (getErr == nil && pod.UID != before.UID) {
			return
		}
		time.Sleep(time.Second)
	}
	c.t.Fatalf("Pod %s was not replaced", name)
}

func (c *e2eCluster) assertNoRecovery(ctx context.Context, scenario string) {
	c.t.Helper()
	pods, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"})
	if err != nil {
		c.recordLogError("list pods before recovery scan", err)
		return
	}
	for _, pod := range pods.Items {
		for _, previous := range []bool{false, true} {
			logs := c.podLogs(ctx, pod.Name, previous)
			if strings.Contains(logs, "recovered single-node cluster") || strings.Contains(logs, "cleared stale raft state") || strings.Contains(logs, "restarting to force single-node recovery") {
				c.t.Fatalf("%s: %s shows an unexpected recovery marker (previous=%v)", scenario, pod.Name, previous)
			}
		}
	}
}

func (c *e2eCluster) waitForMemberIDs(ctx context.Context, name string, exactIDs []string) raftStatus {
	c.t.Helper()
	deadline := time.Now().Add(e2eMemberTimeout)
	var last raftStatus
	var lastErr error
	for time.Now().Before(deadline) {
		c.checkPodDrift(ctx)
		status, err := c.statusOnce(ctx, name)
		if err == nil {
			last = status
			lastErr = nil
			if equalStringSets(memberIDs(status), exactIDs) {
				return status
			}
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			c.dumpLogs(ctx)
			c.t.Fatalf("context cancelled waiting for exact membership %v: %v (last: %v)", exactIDs, ctx.Err(), lastErr)
		case <-time.After(2 * time.Second):
		}
	}
	c.dumpLogs(ctx)
	c.recordTimeline(ctx, "membership-timeout")
	c.t.Fatalf("membership did not converge to %v (last reported %v, last error %v)", exactIDs, memberIDs(last), lastErr)
	return last
}

// checkPodDrift fails immediately on an unexpected Pod UID or container
// restart during a phase that does not expect one. Expected restarts are
// cleared by setBaseline after the phase's assertions.
func (c *e2eCluster) checkPodDrift(ctx context.Context) {
	c.t.Helper()
	pods, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"})
	if err != nil {
		c.recordLogError("pod drift list", err)
		return
	}
	for _, pod := range pods.Items {
		if c.expectedRestarts[pod.Name] {
			continue
		}
		if uid, known := c.baselineUIDs[pod.Name]; known && pod.UID != uid {
			c.dumpLogs(ctx)
			c.t.Fatalf("unexpected Pod replacement for %s during a no-churn phase", pod.Name)
		}
		if restarts, known := c.baselineRestarts[pod.Name]; known && containerRestarts(pod) > restarts {
			c.dumpLogs(ctx)
			c.t.Fatalf("unexpected container restart for %s during a no-churn phase", pod.Name)
		}
	}
}

func (c *e2eCluster) requireExactMembership(ctx context.Context, exactIDs []string) {
	c.t.Helper()
	status := c.waitForMemberIDs(ctx, "gohookbridge-server-0", exactIDs)
	requireMemberIDs(c.t, status, exactIDs)
}

func equalStringSets(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	left := append([]string(nil), a...)
	right := append([]string(nil), b...)
	sort.Strings(left)
	sort.Strings(right)
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func assertSingleClusterID(ctx context.Context, t *testing.T, c *e2eCluster, pods []corev1.Pod) {
	t.Helper()
	ids := make(map[string]struct{}, len(pods))
	for _, pod := range pods {
		status, err := c.statusOnce(ctx, pod.Name)
		assert.NilError(t, err)
		ids[status.ClusterID] = struct{}{}
	}
	assert.Equal(t, len(ids), 1, "all pods must share exactly one cluster identity")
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

// scaleWithDrainEvidence follows every current Pod's logs across a scale, then
// requires each removed ordinal to have logged the Raft drain entry and exit
// markers before the container ended. This turns a termination race into a
// direct assertion instead of a downstream recovery restart.
func (c *e2eCluster) scaleWithDrainEvidence(ctx context.Context, replicas int32) {
	c.t.Helper()
	pods, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"})
	assert.NilError(c.t, err)
	streams := make(map[string]*podLogStream, len(pods.Items))
	removed := make(map[string]bool, len(pods.Items))
	for _, pod := range pods.Items {
		streams[pod.Name] = c.startPodLogStream(ctx, pod.Name)
		if podOrdinal(pod.Name) >= int(replicas) {
			removed[pod.Name] = true
		}
	}

	c.scale(ctx, replicas)
	scaleStart := time.Now().UTC()
	c.waitStatefulSet(ctx, fmt.Sprintf("%s-server", e2eRelease), replicas)
	c.waitPodsReady(ctx, int(replicas))

	// The followed stream may still be flushing the last container lines when
	// the StatefulSet reports convergence.
	deadline := time.Now().Add(30 * time.Second)
	for name := range removed {
		for time.Now().Before(deadline) {
			text := logLinesAfter(streams[name].text(), scaleStart)
			if strings.Contains(text, "RAFT_DRAIN_STATE phase=enter") && strings.Contains(text, "RAFT_DRAIN_STATE phase=exit") {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	for _, stream := range streams {
		stream.stopStream()
	}

	var failures []string
	for name := range removed {
		text := logLinesAfter(streams[name].text(), scaleStart)
		for _, line := range strings.Split(text, "\n") {
			if strings.Contains(line, "RAFT_DRAIN_STATE") || strings.Contains(line, "raft drain completed") {
				c.t.Logf("drain evidence %s: %s", name, line)
			}
		}
		for _, marker := range []string{
			"RAFT_DRAIN_STATE phase=enter",
			"RAFT_DRAIN_STATE phase=exit",
			"raft drain completed",
		} {
			if !strings.Contains(text, marker) {
				failures = append(failures, fmt.Sprintf("removed Pod %s must log %q before termination", name, marker))
			}
		}
	}
	if len(failures) > 0 {
		names := make([]string, 0, len(streams))
		for name := range streams {
			names = append(names, name)
		}
		sort.Strings(names)
		var streamsText strings.Builder
		for _, name := range names {
			fmt.Fprintf(&streamsText, "\n===== %s (stream errors: %s) =====\n%s",
				name, strings.Join(streams[name].errors(), "; "), logTail(streams[name].text(), 400))
		}
		c.t.Fatalf("%s\n\nall captured streams:%s", strings.Join(failures, "\n"), streamsText.String())
	}
}

// logLinesAfter keeps only timestamped lines at or after start, so a stream's
// historical tail (e.g. a previous lifecycle run in the same container) cannot
// satisfy this scale's drain assertion.
func logLinesAfter(text string, start time.Time) string {
	var out strings.Builder
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			continue
		}
		stamp := line
		if i := strings.IndexByte(line, ' '); i >= 0 {
			stamp = line[:i]
		}
		ts, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || ts.Before(start) {
			continue
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return out.String()
}

func podOrdinal(name string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(name, e2eRelease+"-server-"))
	if err != nil {
		return -1
	}
	return n
}

func (c *e2eCluster) baseURL(pod corev1.Pod) string {
	c.t.Helper()
	return "https://" + net.JoinHostPort(pod.Status.PodIP, "3333")
}

func (c *e2eCluster) baseURLFor(ctx context.Context, name string) string {
	c.t.Helper()
	pod, err := c.client.CoreV1().Pods(c.namespace).Get(ctx, name, metav1.GetOptions{})
	assert.NilError(c.t, err)
	return c.baseURL(*pod)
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
// transport failures only.
func (c *e2eCluster) login(ctx context.Context, base string) (*http.Client, error) {
	client := c.insecureClient()
	body, err := json.Marshal(map[string]string{"username": e2eAdminUser, "password": e2eAdminPasswordValue()})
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

// statusOnce fetches one pod's Raft status exactly once. No churn is tolerated:
// callers retry transport errors deliberately, and an unexpected Pod restart is
// caught by checkSurvivors.
func (c *e2eCluster) statusOnce(ctx context.Context, name string) (raftStatus, error) {
	pod, err := c.client.CoreV1().Pods(c.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return raftStatus{}, err
	}
	return c.statusOncePod(ctx, *pod)
}

func (c *e2eCluster) statusOncePod(ctx context.Context, pod corev1.Pod) (raftStatus, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	base := c.baseURL(pod)
	client, err := c.login(reqCtx, base)
	if err != nil {
		return raftStatus{}, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/api/raft/status", nil)
	if err != nil {
		return raftStatus{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return raftStatus{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return raftStatus{}, fmt.Errorf("raft status: unexpected status %d", resp.StatusCode)
	}
	var status raftStatus
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return raftStatus{}, err
	}
	return status, nil
}

func (c *e2eCluster) status(ctx context.Context, name string) raftStatus {
	c.t.Helper()
	deadline := time.Now().Add(e2eMemberTimeout)
	var lastErr error
	for time.Now().Before(deadline) {
		status, err := c.statusOnce(ctx, name)
		if err == nil {
			return status
		}
		lastErr = err
		select {
		case <-ctx.Done():
			c.dumpLogs(ctx)
			c.t.Fatalf("context cancelled fetching %s status: %v (last: %v)", name, ctx.Err(), lastErr)
		case <-time.After(2 * time.Second):
		}
	}
	c.dumpLogs(ctx)
	c.t.Fatalf("status of %s after transport retries: %v", name, lastErr)
	return raftStatus{}
}

func (c *e2eCluster) podLogs(ctx context.Context, name string, previous bool) string {
	c.t.Helper()
	raw, err := c.client.CoreV1().Pods(c.namespace).GetLogs(name, &corev1.PodLogOptions{
		Container:  "server",
		Previous:   previous,
		Timestamps: true,
		TailLines:  int64Ptr(2000),
	}).DoRaw(ctx)
	if err != nil {
		c.recordLogError(fmt.Sprintf("logs %s (previous=%v)", name, previous), err)
		return ""
	}
	return string(raw)
}

func (c *e2eCluster) recordLogError(what string, err error) {
	c.logErrors = append(c.logErrors, fmt.Sprintf("%s: %v", what, err))
	c.t.Logf("log capture error: %s: %v", what, err)
}

// dumpLogs captures current and previous container logs with timestamps and
// records every list/GetLogs error in the failure output.
func (c *e2eCluster) dumpLogs(ctx context.Context) {
	c.t.Helper()
	pods, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"})
	if err != nil {
		c.recordLogError("dumpLogs list pods", err)
		return
	}
	for _, pod := range pods.Items {
		for _, previous := range []bool{false, true} {
			logs := c.podLogs(ctx, pod.Name, previous)
			if logs != "" {
				c.t.Logf("logs %s previous=%v:\n%s", pod.Name, previous, logs)
			}
		}
	}
	if len(c.logErrors) > 0 {
		c.t.Logf("log capture errors (%d):\n%s", len(c.logErrors), strings.Join(c.logErrors, "\n"))
	}
}

// recordTimeline logs one timestamped member/leader/index/desired/drain/
// termination observation per pod.
func (c *e2eCluster) recordTimeline(ctx context.Context, label string) {
	c.t.Helper()
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	pods, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"})
	if err != nil {
		c.recordLogError("timeline list pods", err)
		return
	}
	for _, pod := range pods.Items {
		termination := ""
		for _, status := range pod.Status.ContainerStatuses {
			if status.LastTerminationState.Terminated != nil {
				termination = status.LastTerminationState.Terminated.FinishedAt.UTC().Format(time.RFC3339Nano)
			}
			if status.State.Terminated != nil {
				termination = status.State.Terminated.FinishedAt.UTC().Format(time.RFC3339Nano)
			}
		}
		deleting := ""
		if pod.DeletionTimestamp != nil {
			deleting = pod.DeletionTimestamp.UTC().Format(time.RFC3339Nano)
		}
		line := fmt.Sprintf("timeline %s ts=%s pod=%s uid=%s ready=%v restarts=%d deleting=%s terminated=%s",
			label, ts, pod.Name, pod.UID, podReady(pod), containerRestarts(pod), deleting, termination)
		if podReady(pod) {
			if status, err := c.statusOncePod(ctx, pod); err == nil {
				line += fmt.Sprintf(" members=%v leader=%s term=%d applied=%d committed=%d desired=%d/%d drain=%s/%v",
					memberIDs(status), status.LeaderID, status.Term, status.AppliedIndex, status.CommittedIndex,
					status.DesiredReplicas, status.DesiredGeneration, status.Drain.Mode, status.Drain.Draining)
			} else {
				line += fmt.Sprintf(" status_error=%v", err)
			}
		}
		c.t.Log(line)
	}
}

// execInContainer uses the kubectl binary that ships in the in-cluster
// lifecycle runner. This avoids adding a client-go websocket dependency.
func (c *e2eCluster) execInContainer(ctx context.Context, podName string, command ...string) {
	c.t.Helper()
	args := append([]string{"exec", "-n", c.namespace, podName, "-c", "server", "--"}, command...)
	out, err := exec.CommandContext(ctx, "kubectl", args...).CombinedOutput()
	if err != nil {
		// kill 1 terminates the exec stream as a side effect; the restart
		// evidence is asserted separately.
		c.t.Logf("kubectl exec %v in %s ended: %v (output: %s)", command, podName, err, string(out))
	}
}

func (c *e2eCluster) createChannel(ctx context.Context, podName, channelID string) {
	c.t.Helper()
	base := c.baseURLFor(ctx, podName)
	client, err := c.login(ctx, base)
	assert.NilError(c.t, err)
	body, err := json.Marshal(map[string]string{"id": channelID})
	assert.NilError(c.t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/channels", bytes.NewReader(body))
	assert.NilError(c.t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	assert.NilError(c.t, err)
	defer resp.Body.Close()
	assert.Equal(c.t, resp.StatusCode, http.StatusCreated, "creating a probe channel must succeed")
}

func (c *e2eCluster) requireChannel(ctx context.Context, podName, channelID string) {
	c.t.Helper()
	base := c.baseURLFor(ctx, podName)
	client, err := c.login(ctx, base)
	assert.NilError(c.t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/channels/"+channelID, nil)
	assert.NilError(c.t, err)
	resp, err := client.Do(req)
	assert.NilError(c.t, err)
	defer resp.Body.Close()
	assert.Equal(c.t, resp.StatusCode, http.StatusOK, "%s must serve the replicated channel", podName)
}

// waitForChannel polls until a Pod serves a replicated channel. It is used for
// newly recreated ordinals after a scale-up, where Raft application can trail
// readiness.
func (c *e2eCluster) waitForChannel(ctx context.Context, podName, channelID string) {
	c.t.Helper()
	deadline := time.Now().Add(e2eMemberTimeout)
	var lastErr error
	for time.Now().Before(deadline) {
		lastErr = c.channelServed(ctx, c.baseURLFor(ctx, podName), channelID)
		if lastErr == nil {
			return
		}
		select {
		case <-ctx.Done():
			c.t.Fatalf("context cancelled waiting for %s to serve channel %s: %v (last error: %v)", podName, channelID, ctx.Err(), lastErr)
		case <-time.After(2 * time.Second):
		}
	}
	c.dumpLogs(ctx)
	c.t.Fatalf("%s never served replicated channel %s: %v", podName, channelID, lastErr)
}

func (c *e2eCluster) channelServed(ctx context.Context, base, channelID string) error {
	client, err := c.login(ctx, base)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/channels/"+channelID, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return nil
}

func int64Ptr(v int64) *int64 { return &v }
