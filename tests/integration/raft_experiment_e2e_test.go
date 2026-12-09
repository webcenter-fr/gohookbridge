//go:build e2e

package integration_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// experimentSnapshot is the pre/post measurement state required by D8.
type experimentSnapshot struct {
	At         time.Time
	Members    []string
	LeaderID   string
	Term       uint64
	Committed  uint64
	Applied    uint64
	Desired    int
	DesiredGen int64
	Pods       map[string]podEvidence
}

// podEvidence captures the non-sensitive pod termination/restart timeline.
type podEvidence struct {
	UID                types.UID
	Restarts           int32
	Ready              bool
	DeletingAt         time.Time
	TerminatedFinished time.Time
	DrainMode          string
	DrainError         string
	Draining           bool
	Removed            bool
	TombstonePresent   bool
}

type membershipTransition struct {
	At        time.Time
	Members   []string
	LeaderID  string
	Term      uint64
	Committed uint64
}

// shrinkObservation is everything the classifier may use. It deliberately
// records raw timestamps instead of a conclusion so the H1-H5 mapping stays
// auditable.
type shrinkObservation struct {
	Started  time.Time
	Baseline experimentSnapshot
	Final    experimentSnapshot

	Success      bool
	SurvivorName string

	Transitions []membershipTransition

	// RemovalObserved is when the committed configuration first omitted the
	// pod (polling granularity is ~1s).
	RemovalObserved map[string]time.Time
	// RemovalCommittedIndex is the committed index of the transition that
	// removed the pod.
	RemovalCommittedIndex map[string]uint64
	// TerminatedFinished comes from the container's last/terminated state.
	TerminatedFinished map[string]time.Time

	SurvivorRestarted bool
	RecoverySeen      bool
	TimeoutModes      []string
	Logs              map[string]string
	LogErrors         []string

	// Evidence is the attributed 100ms drain-probe record: per-pod status
	// samples, pod-object records and pre-opened log streams.
	Evidence *probeEvidence
}

func (o shrinkObservation) H1Evidence() bool {
	for _, mode := range o.TimeoutModes {
		if strings.Contains(mode, "timeout") || strings.Contains(mode, "error") {
			return true
		}
	}
	for pod, finished := range o.TerminatedFinished {
		removedAt, ok := o.RemovalObserved[pod]
		if !ok {
			continue
		}
		// Ignore a historical LastTerminationState from before this shrink.
		if !finished.After(o.Started) {
			continue
		}
		// Exit precedes the observed removal commit beyond polling tolerance.
		if finished.Add(2 * time.Second).Before(removedAt) {
			return true
		}
	}
	// The survivor exiting/restarting before the one-voter configuration is
	// observed means it could not learn the removal commit while it was up.
	if o.SurvivorRestarted && o.SurvivorName != "" {
		finished := o.TerminatedFinished[o.SurvivorName]
		if !finished.IsZero() && finished.After(o.Started) {
			for _, removedAt := range o.RemovalObserved {
				if finished.Add(2 * time.Second).Before(removedAt) {
					return true
				}
			}
		}
	}
	return false
}

func (o shrinkObservation) H2Evidence() bool {
	// A removed leader that never commits its own removal, or that remains in
	// the final configuration although its Pod is gone.
	if o.Baseline.LeaderID == "" {
		return false
	}
	// The removed leader repeatedly self-removes without transferring
	// leadership and exits; the survivor cannot learn the removal, becomes
	// leaderless, and is only rescued by single-node recovery. This is the
	// observed 60s==120s behaviour.
	if o.Baseline.LeaderID != "gohookbridge-server-0" && o.RecoverySeen && o.SurvivorRestarted {
		return true
	}
	leaderGone := true
	for _, member := range o.Final.Members {
		if member == o.Baseline.LeaderID {
			leaderGone = false
		}
	}
	if leaderGone {
		return false
	}
	if finished, terminated := o.TerminatedFinished[o.Baseline.LeaderID]; terminated && finished.After(o.Started) {
		return true
	}
	return strings.Contains(strings.Join(o.LogErrors, "\n"), "remove self while leader failed") ||
		strings.Contains(o.Logs[o.Baseline.LeaderID], "remove self while leader failed")
}

// classifyExperiment maps the recorded evidence to the plan's H1-H5 decision
// table. It never selects a product branch; it only reports.
func classifyExperiment(observation shrinkObservation, elapsed, grace time.Duration) string {
	switch {
	case observation.H2Evidence():
		return "H2-leader-self-removal"
	case observation.H1Evidence():
		return "H1-exit-before-commit-or-drain-timeout"
	case observation.Success && !observation.SurvivorRestarted && !observation.RecoverySeen:
		return "no-failure"
	case observation.Success:
		return "inconclusive-converged-with-unexpected-restart"
	case elapsed > grace:
		return "H4-one-at-a-time-exceeds-budget"
	default:
		return "H5-genuine-parallel-limitation"
	}
}

func (c *e2eCluster) experimentSnapshot(ctx context.Context, pods []corev1.Pod) experimentSnapshot {
	c.t.Helper()
	snapshot := experimentSnapshot{At: time.Now().UTC(), Pods: make(map[string]podEvidence, len(pods))}
	for _, pod := range pods {
		evidence := podEvidence{UID: pod.UID, Restarts: containerRestarts(pod), Ready: podReady(pod)}
		if pod.DeletionTimestamp != nil {
			evidence.DeletingAt = pod.DeletionTimestamp.UTC()
		}
		for _, status := range pod.Status.ContainerStatuses {
			if status.LastTerminationState.Terminated != nil {
				evidence.TerminatedFinished = status.LastTerminationState.Terminated.FinishedAt.UTC()
			}
			if status.State.Terminated != nil {
				evidence.TerminatedFinished = status.State.Terminated.FinishedAt.UTC()
			}
		}
		if podReady(pod) {
			if status, err := c.statusOncePod(ctx, pod); err == nil {
				evidence.DrainMode = status.Drain.Mode
				evidence.DrainError = status.Drain.LastError
				evidence.Draining = status.Drain.Draining
				evidence.Removed = status.Drain.Removed
				evidence.TombstonePresent = status.Drain.TombstonePresent
				if snapshot.Members == nil {
					snapshot.Members = memberIDs(status)
					snapshot.LeaderID = status.LeaderID
					snapshot.Term = status.Term
					snapshot.Committed = status.CommittedIndex
					snapshot.Applied = status.AppliedIndex
					snapshot.Desired = status.DesiredReplicas
					snapshot.DesiredGen = status.DesiredGeneration
				}
			}
		}
		snapshot.Pods[pod.Name] = evidence
	}
	return snapshot
}

// observeShrink polls the direct 3->1 shrink until the survivor is the only
// committed voter at the desired replica count, or the bounded deadline
// expires. It records current/previous logs and every capture error.
func (c *e2eCluster) observeShrink(ctx context.Context, started time.Time, baseline experimentSnapshot) shrinkObservation {
	c.t.Helper()
	observation := shrinkObservation{
		Started:               started,
		Baseline:              baseline,
		RemovalObserved:       map[string]time.Time{},
		RemovalCommittedIndex: map[string]uint64{},
		TerminatedFinished:    map[string]time.Time{},
		Logs:                  map[string]string{},
	}
	deadline := time.Now().Add(e2eShrinkTimeout)
	seenMembers := map[string]bool{}
	for _, member := range baseline.Members {
		seenMembers[member] = true
	}
	lastLeader := baseline.LeaderID
	lastTerm := baseline.Term

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			observation.LogErrors = append(observation.LogErrors, fmt.Sprintf("context: %v", ctx.Err()))
			break
		}
		pods, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"})
		if err != nil {
			observation.LogErrors = append(observation.LogErrors, fmt.Sprintf("list pods: %v", err))
			time.Sleep(time.Second)
			continue
		}
		var currentStatus *raftStatus
		for i := range pods.Items {
			pod := pods.Items[i]
			if pod.DeletionTimestamp != nil {
				// Capture current and previous logs before the controller
				// removes the object.
				observation.Logs[pod.Name] = c.podLogs(ctx, pod.Name, false) + c.podLogs(ctx, pod.Name, true)
			}
			for _, status := range pod.Status.ContainerStatuses {
				if status.LastTerminationState.Terminated != nil {
					observation.TerminatedFinished[pod.Name] = status.LastTerminationState.Terminated.FinishedAt.UTC()
				}
				if status.State.Terminated != nil {
					observation.TerminatedFinished[pod.Name] = status.State.Terminated.FinishedAt.UTC()
				}
			}
			if !podReady(pod) {
				continue
			}
			status, statusErr := c.statusOncePod(ctx, pod)
			if statusErr != nil {
				observation.LogErrors = append(observation.LogErrors, fmt.Sprintf("status %s: %v", pod.Name, statusErr))
				continue
			}
			if status.Drain.Mode != "" && (strings.Contains(status.Drain.Mode, "timeout") || status.Drain.LastError != "") {
				observation.TimeoutModes = append(observation.TimeoutModes, status.Drain.Mode+":"+status.Drain.LastError)
			}
			if pod.Name == "gohookbridge-server-0" {
				if evidence, ok := baseline.Pods[pod.Name]; ok && (pod.UID != evidence.UID || containerRestarts(pod) > evidence.Restarts) {
					observation.SurvivorRestarted = true
				}
				currentStatus = &status
				observation.SurvivorName = pod.Name
			}
			if status.LeaderID != "" && status.LeaderID != lastLeader {
				lastLeader = status.LeaderID
				observation.Transitions = append(observation.Transitions, membershipTransition{
					At: time.Now().UTC(), Members: memberIDs(status), LeaderID: status.LeaderID, Term: status.Term, Committed: status.CommittedIndex,
				})
			}
			if status.Term != lastTerm {
				lastTerm = status.Term
				observation.Transitions = append(observation.Transitions, membershipTransition{
					At: time.Now().UTC(), Members: memberIDs(status), LeaderID: status.LeaderID, Term: status.Term, Committed: status.CommittedIndex,
				})
			}
			members := memberIDs(status)
			changed := false
			for member := range seenMembers {
				if member != "" && !containsID(members, member) {
					changed = true
				}
			}
			for _, member := range members {
				if !seenMembers[member] {
					changed = true
				}
			}
			if changed {
				now := time.Now().UTC()
				for _, member := range members {
					seenMembers[member] = true
				}
				for member := range observation.Baseline.Pods {
					if !containsID(members, member) {
						if _, recorded := observation.RemovalObserved[member]; !recorded {
							observation.RemovalObserved[member] = now
							observation.RemovalCommittedIndex[member] = status.CommittedIndex
						}
					}
				}
				observation.Transitions = append(observation.Transitions, membershipTransition{
					At: now, Members: members, LeaderID: status.LeaderID, Term: status.Term, Committed: status.CommittedIndex,
				})
			}
		}

		for _, pod := range pods.Items {
			if _, captured := observation.Logs[pod.Name]; captured {
				continue
			}
			logs := c.podLogs(ctx, pod.Name, false)
			if logs == "" {
				continue
			}
			observation.Logs[pod.Name] = logs
			if strings.Contains(logs, "recovered single-node cluster") || strings.Contains(logs, "restarting to force single-node recovery") {
				observation.RecoverySeen = true
			}
		}

		if currentStatus != nil && currentStatus.DesiredReplicas == 1 && equalStringSets(memberIDs(*currentStatus), []string{"gohookbridge-server-0"}) {
			observation.Success = len(pods.Items) == 1
			break
		}
		time.Sleep(time.Second)
	}
	if observation.Final.At.IsZero() {
		pods, _ := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"})
		observation.Final = c.experimentSnapshot(ctx, pods.Items)
	}
	// Re-capture logs after convergence: the restart/recovery marker is
	// usually emitted after the first poll.
	if pods, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=server"}); err == nil {
		for _, pod := range pods.Items {
			finalLogs := c.podLogs(ctx, pod.Name, false) + c.podLogs(ctx, pod.Name, true)
			if finalLogs != "" {
				observation.Logs[pod.Name] = finalLogs
			}
			if strings.Contains(finalLogs, "recovered single-node cluster") || strings.Contains(finalLogs, "restarting to force single-node recovery") || strings.Contains(finalLogs, "cleared stale raft state") {
				observation.RecoverySeen = true
			}
		}
	}
	observation.LogErrors = append(observation.LogErrors, c.logErrors...)
	return observation
}

// ensureRemovedLeader forces a leader that the 3->1 shrink will remove. The
// black-box harness has no in-process handle for a targeted transfer, so it
// records the exact leader and retries until any non-survivor (ordinal > 0)
// leads. Restarting the current leader is setup only; the measured shrink
// itself uses only kubectl scale.
func (c *e2eCluster) ensureRemovedLeader(ctx context.Context) {
	c.t.Helper()
	for attempt := 0; attempt < 10; attempt++ {
		pods := c.waitPodsReady(ctx, 3)
		status, err := c.statusOnce(ctx, pods[0].Name)
		if err == nil && status.LeaderID != "" && status.LeaderID != "gohookbridge-server-0" {
			c.t.Logf("D8 setup: leader=%s (highest ordinal=%v)", status.LeaderID, status.LeaderID == "gohookbridge-server-2")
			c.recordTimeline(ctx, "removed-leader-selected")
			return
		}
		leader := ""
		if err == nil {
			leader = status.LeaderID
		}
		if leader == "" || leader == "gohookbridge-server-0" {
			if leader == "" {
				time.Sleep(5 * time.Second)
				continue
			}
			c.t.Logf("setup: restarting survivor leader %s to force a removed leader", leader)
			c.restartExpected(ctx, leader)
			restored := c.waitPodsReady(ctx, 3)
			c.requireExactMembership(ctx, serverIDs(3))
			c.setBaseline(restored)
			continue
		}
		break
	}
	c.t.Fatalf("could not force a removed non-survivor leader")
}

// ensureSurvivorLeader forces ordinal 0 (the only surviving Pod of a 3->1
// shrink) to lead before the stepwise scale-down. This keeps the additional
// case deterministic and independent of leader handoff; a removed leader no
// longer self-removes (go-raft v1.1.0), but the direct 3->1 case already
// exercises the handoff explicitly.
func (c *e2eCluster) ensureSurvivorLeader(ctx context.Context) {
	c.t.Helper()
	for attempt := 0; attempt < 12; attempt++ {
		pods := c.waitPodsReady(ctx, 3)
		status, err := c.statusOnce(ctx, pods[0].Name)
		if err == nil && status.LeaderID == "gohookbridge-server-0" {
			c.t.Logf("setup: ordinal 0 leads before stepwise shrink")
			c.recordTimeline(ctx, "survivor-leader-selected")
			return
		}
		leader := ""
		if err == nil {
			leader = status.LeaderID
		}
		if leader == "" {
			time.Sleep(5 * time.Second)
			continue
		}
		c.t.Logf("setup: restarting leader %s to make ordinal 0 lead", leader)
		c.restartExpected(ctx, leader)
		restored := c.waitPodsReady(ctx, 3)
		c.requireExactMembership(ctx, serverIDs(3))
		c.setBaseline(restored)
	}
	c.t.Fatalf("could not make ordinal 0 lead before the stepwise shrink")
}

func containsID(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// TestClassifyExperimentIgnoresHistoricalTermination proves a
// LastTerminationState from a previous restart cannot be read as the current
// shrink's exit, which would falsely report H1/H2 for a clean step.
func TestClassifyExperimentIgnoresHistoricalTermination(t *testing.T) {
	started := time.Date(2026, 12, 7, 14, 0, 0, 0, time.UTC)
	observation := shrinkObservation{
		Started:      started,
		Success:      true,
		SurvivorName: "gohookbridge-server-0",
		Baseline:     experimentSnapshot{LeaderID: "gohookbridge-server-0"},
		Final:        experimentSnapshot{Members: []string{"gohookbridge-server-0"}},
		TerminatedFinished: map[string]time.Time{
			"gohookbridge-server-0": started.Add(-time.Hour),
		},
		SurvivorRestarted: true,
		RecoverySeen:      true,
		RemovalObserved:   map[string]time.Time{},
	}
	if observation.H1Evidence() {
		t.Fatal("a termination before the shrink must not count as H1 evidence")
	}
	if observation.H2Evidence() {
		t.Fatal("a termination before the shrink must not count as H2 evidence")
	}
}
