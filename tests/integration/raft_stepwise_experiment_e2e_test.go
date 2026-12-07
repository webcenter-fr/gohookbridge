//go:build e2e

package integration_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// experimentGrace reads and validates RAFT_EXPERIMENT_GRACE for the D8 harness.
func experimentGrace(t *testing.T) int {
	t.Helper()
	grace := 60
	if raw := os.Getenv("RAFT_EXPERIMENT_GRACE"); raw != "" {
		if _, err := fmt.Sscanf(raw, "%d", &grace); err != nil || (grace != 60 && grace != 120) {
			t.Fatalf("RAFT_EXPERIMENT_GRACE must be 60 or 120, got %q", raw)
		}
	}
	return grace
}

// requireExperimentEnv skips unless the D8 harness is explicitly enabled.
func requireExperimentEnv(t *testing.T) {
	t.Helper()
	if os.Getenv("RAFT_K8S_E2E") != "1" {
		t.Skip("RAFT_K8S_E2E=1 is required")
	}
	if os.Getenv("RAFT_K8S_EXPERIMENT") != "1" {
		t.Skip("RAFT_K8S_EXPERIMENT=1 is required to run the D8 experiment")
	}
}

// TestRaftStepwiseScaleDownExperimentE2E is the D8 stepwise variant: ordinal 0
// keeps leadership and the cluster shrinks 3->2->1. It records the same 100ms
// drain probes as the direct harness for both steps; the 2->1 step is the
// decisive one because no leader is removed. It never selects a remedy branch.
func TestRaftStepwiseScaleDownExperimentE2E(t *testing.T) {
	requireExperimentEnv(t)
	grace := experimentGrace(t)

	cluster, ctx, cancel := newE2ECluster(t)
	defer cancel()
	name := fmt.Sprintf("%s-server", e2eRelease)
	sts := cluster.waitStatefulSet(ctx, name, 3)
	assert.Equal(t, int(*sts.Spec.Template.Spec.TerminationGracePeriodSeconds), grace,
		"the deployed termination grace period must match RAFT_EXPERIMENT_GRACE")

	for rep := 1; rep <= 3; rep++ {
		pods := cluster.waitPodsReady(ctx, 3)
		baselineStatus := cluster.status(ctx, pods[0].Name)
		requireMemberIDs(t, baselineStatus, serverIDs(3))
		assertSingleClusterID(ctx, t, cluster, pods)
		cluster.ensureSurvivorLeader(ctx)
		cluster.setBaseline(pods)

		// Step 1: 3 -> 2. Ordinal 2 is removed while ordinal 0 leads.
		probes1 := cluster.beginProbes(ctx, pods)
		start1 := time.Now()
		cluster.scale(ctx, 2)
		cluster.releaseProbes(probes1)
		step1Converged := cluster.waitForMembersBestEffort(ctx, "gohookbridge-server-0",
			[]string{"gohookbridge-server-0", "gohookbridge-server-1"}, 3*time.Minute)
		evidence1 := cluster.finishProbes(probes1)
		t.Logf("D8 STEPWISE grace=%ds rep=%d step=3to2 elapsed=%s converged=%v",
			grace, rep, time.Since(start1), step1Converged)
		cluster.logProbeEvidence(t, fmt.Sprintf("stepwise-3to2-grace-%d-rep-%d", grace, rep), evidence1)

		// Step 2: 2 -> 1. Ordinal 1 is removed and ordinal 0 still leads.
		pods2 := cluster.waitPodsReady(ctx, 2)
		cluster.setBaseline(pods2)
		before2 := cluster.experimentSnapshot(ctx, pods2)
		probes2 := cluster.beginProbes(ctx, pods2)
		start2 := time.Now()
		cluster.scale(ctx, 1)
		cluster.releaseProbes(probes2)
		observation := cluster.observeShrink(ctx, start2, before2)
		evidence2 := cluster.finishProbes(probes2)
		observation.Evidence = &evidence2
		elapsed := time.Since(start2)
		outcome := classifyExperiment(observation, elapsed, time.Duration(grace)*time.Second)
		logged := observation
		logged.Evidence = nil
		t.Logf("D8 STEPWISE grace=%ds rep=%d step=2to1 elapsed=%s outcome=%s observation=%+v",
			grace, rep, elapsed, outcome, logged)
		cluster.logProbeEvidence(t, fmt.Sprintf("stepwise-2to1-grace-%d-rep-%d", grace, rep), evidence2)

		cluster.setBaseline(cluster.waitPodsReady(ctx, 1))
		cluster.scale(ctx, 3)
		cluster.waitStatefulSet(ctx, name, 3)
		restored := cluster.waitPodsReady(ctx, 3)
		cluster.waitForMemberIDs(ctx, restored[0].Name, serverIDs(3))
		cluster.setBaseline(restored)
		cluster.recordTimeline(ctx, fmt.Sprintf("stepwise-grace-%d-rep-%d-restored", grace, rep))
	}
}

// waitForMembersBestEffort polls a pod's latest configuration until it matches
// want or the deadline expires. Unlike waitForMemberIDs it records a failure to
// converge instead of aborting the run, so later repetitions still produce
// evidence.
func (c *e2eCluster) waitForMembersBestEffort(ctx context.Context, podName string, want []string, timeout time.Duration) bool {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		status, err := c.statusOnce(ctx, podName)
		if err == nil {
			if equalStringSets(memberIDs(status), want) {
				return true
			}
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(2 * time.Second):
		}
	}
	probe := []corev1.Pod{}
	if pods, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"}); err == nil {
		probe = pods.Items
	}
	c.t.Logf("stepwise step did not converge in %s (last status error: %v, pods: %v)", timeout, lastErr, podNames(probe))
	return false
}

func podNames(pods []corev1.Pod) []string {
	names := make([]string, 0, len(pods))
	for _, pod := range pods {
		names = append(names, pod.Name)
	}
	return names
}
