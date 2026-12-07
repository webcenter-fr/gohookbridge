//go:build e2e

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

// drainProbeInterval is the sampling cadence for a draining pod. The status
// route is served regardless of readiness, so the probe keeps dialing the pod
// IP itself instead of resolving the Pod object again.
const drainProbeInterval = 100 * time.Millisecond

// drainSample is one authenticated /api/raft/status read of the pod being
// removed. The decisive pair is IsRemoved (latest configuration) together with
// SelfPresent in the committed configuration and the index relationship.
type drainSample struct {
	At                   time.Time
	Pod                  string
	UID                  types.UID
	IsRemoved            bool
	LatestSelfPresent    bool
	LatestConfigError    string
	CommittedAvailable   bool
	CommittedSelfPresent bool
	CommittedConfigIndex uint64
	CommittedConfigError string
	CommitIndex          uint64
	LastIndex            uint64
	AppliedIndex         uint64
	DrainMode            string
	DrainError           string
	Draining             bool
	TombstonePresent     bool
}

// podRecord is the pod-object evidence captured by a watch before the object
// disappears: UID, deletion timestamp and container termination time.
type podRecord struct {
	Pod                string
	UID                types.UID
	Phase              string
	DeletingAt         time.Time
	TerminatedFinished time.Time
	Running            bool
	Exited             bool
}

// podWatch keeps a watch open across the whole shrink so Pod UIDs, deletion
// timestamps, termination times and object deletion are recorded before the
// controller removes the objects.
type podWatch struct {
	mu   sync.Mutex
	pods map[string]podRecord
	errs []string
	stop chan struct{}
	done chan struct{}
	once sync.Once
}

func (c *e2eCluster) startPodWatch(ctx context.Context) *podWatch {
	watchCtx, cancel := context.WithCancel(ctx)
	pw := &podWatch{
		pods: map[string]podRecord{},
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	go func() {
		defer close(pw.done)
		defer cancel()
		for {
			select {
			case <-pw.stop:
				return
			case <-watchCtx.Done():
				return
			default:
			}
			w, err := c.client.CoreV1().Pods(c.namespace).Watch(watchCtx, metav1.ListOptions{
				LabelSelector: "app.kubernetes.io/component=server",
			})
			if err != nil {
				pw.recordError(fmt.Sprintf("watch pods: %v", err))
				select {
				case <-pw.stop:
					return
				case <-time.After(time.Second):
					continue
				}
			}
			pw.consume(watchCtx, w)
			w.Stop()
			select {
			case <-pw.stop:
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
	}()
	return pw
}

func (pw *podWatch) consume(ctx context.Context, w watch.Interface) {
	for {
		select {
		case <-pw.stop:
			return
		case <-ctx.Done():
			return
		case event, ok := <-w.ResultChan():
			if !ok {
				return
			}
			pod, ok := event.Object.(*corev1.Pod)
			if !ok {
				continue
			}
			pw.record(pod, event.Type == watch.Deleted)
		}
	}
}

func (pw *podWatch) record(pod *corev1.Pod, deleted bool) {
	rec := podRecord{Pod: pod.Name, UID: pod.UID, Phase: string(pod.Status.Phase), Running: podReady(*pod)}
	if pod.DeletionTimestamp != nil {
		rec.DeletingAt = pod.DeletionTimestamp.UTC()
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.LastTerminationState.Terminated != nil {
			rec.TerminatedFinished = status.LastTerminationState.Terminated.FinishedAt.UTC()
		}
		if status.State.Terminated != nil {
			rec.TerminatedFinished = status.State.Terminated.FinishedAt.UTC()
		}
	}
	if deleted {
		rec.Exited = true
	}
	pw.mu.Lock()
	defer pw.mu.Unlock()
	// A Deleted event arrives after the last Modified event; keep the richer
	// record and only add the deletion fact.
	if current, ok := pw.pods[pod.Name]; ok && current.UID == rec.UID {
		if !rec.DeletingAt.IsZero() {
			current.DeletingAt = rec.DeletingAt
		}
		if !rec.TerminatedFinished.IsZero() {
			current.TerminatedFinished = rec.TerminatedFinished
		}
		if rec.Phase != "" {
			current.Phase = rec.Phase
		}
		current.Running = rec.Running
		current.Exited = current.Exited || rec.Exited
		pw.pods[pod.Name] = current
		return
	}
	pw.pods[pod.Name] = rec
}

func (pw *podWatch) recordError(message string) {
	pw.mu.Lock()
	defer pw.mu.Unlock()
	pw.errs = append(pw.errs, message)
}

func (pw *podWatch) snapshot() (map[string]podRecord, []string) {
	pw.mu.Lock()
	defer pw.mu.Unlock()
	pods := make(map[string]podRecord, len(pw.pods))
	for name, rec := range pw.pods {
		pods[name] = rec
	}
	errs := append([]string(nil), pw.errs...)
	return pods, errs
}

func (pw *podWatch) stopWatch() {
	pw.once.Do(func() { close(pw.stop) })
	<-pw.done
}

// podLogStream keeps a followed log stream open per pod so termination output
// is captured even though the Pod object disappears.
type podLogStream struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	errs   []string
	cancel context.CancelFunc
	done   chan struct{}
}

func (c *e2eCluster) startPodLogStream(ctx context.Context, podName string) *podLogStream {
	streamCtx, cancel := context.WithCancel(ctx)
	stream := &podLogStream{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(stream.done)
		req := c.client.CoreV1().Pods(c.namespace).GetLogs(podName, &corev1.PodLogOptions{
			Container:  "server",
			Follow:     true,
			Timestamps: true,
			TailLines:  int64Ptr(2000),
		})
		rc, err := req.Stream(streamCtx)
		if err != nil {
			stream.recordError(fmt.Sprintf("follow logs %s: %v", podName, err))
			return
		}
		defer rc.Close()
		_, err = io.Copy(&lockedWriter{stream: stream}, rc)
		if err != nil && streamCtx.Err() == nil {
			stream.recordError(fmt.Sprintf("read followed logs %s: %v", podName, err))
		}
	}()
	return stream
}

type lockedWriter struct{ stream *podLogStream }

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.stream.mu.Lock()
	defer w.stream.mu.Unlock()
	return w.stream.buf.Write(p)
}

func (s *podLogStream) recordError(message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errs = append(s.errs, message)
}

func (s *podLogStream) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func (s *podLogStream) errors() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.errs...)
}

func (s *podLogStream) stopStream() {
	s.cancel()
	<-s.done
}

// drainProbe polls one pod's authenticated Raft status every 100ms. login is
// performed synchronously while the pod is still Ready; start is closed right
// after the scale so sampling begins within ~100ms of the removal request.
type drainProbe struct {
	mu      sync.Mutex
	samples []drainSample
	errs    []string
	start   chan struct{}
	stop    chan struct{}
	done    chan struct{}
	once    sync.Once
}

func (c *e2eCluster) startDrainProbe(ctx context.Context, pod corev1.Pod) *drainProbe {
	c.t.Helper()
	probeCtx, cancel := context.WithCancel(ctx)
	client, err := c.loginWithRetry(probeCtx, c.baseURL(pod), 30*time.Second)
	if err != nil {
		c.recordLogError(fmt.Sprintf("probe login %s", pod.Name), err)
		cancel()
		return nil
	}
	probe := &drainProbe{
		start: make(chan struct{}),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	base := c.baseURL(pod)
	go func() {
		defer close(probe.done)
		defer cancel()
		select {
		case <-probe.start:
		case <-probe.stop:
			return
		case <-probeCtx.Done():
			return
		}
		deadline := time.Now().Add(e2eProbeTimeout)
		failures := 0
		for time.Now().Before(deadline) {
			if probe.doneEarly() {
				return
			}
			sample := drainSample{At: time.Now().UTC(), Pod: pod.Name, UID: pod.UID}
			status, err := c.probeStatus(probeCtx, client, base)
			if err != nil {
				failures++
				probe.recordError(fmt.Sprintf("%s: %v", sample.At.Format(time.RFC3339Nano), err))
				if failures >= 3 {
					return
				}
				if !probe.sleepOrStop(drainProbeInterval) {
					return
				}
				continue
			}
			failures = 0
			sample.IsRemoved = status.Drain.Removed
			sample.LatestSelfPresent = status.LatestConfig.SelfPresent
			sample.LatestConfigError = status.LatestConfig.Error
			sample.CommittedAvailable = status.CommittedConfig.Available
			sample.CommittedSelfPresent = status.CommittedConfig.SelfPresent
			sample.CommittedConfigIndex = status.CommittedConfig.Index
			sample.CommittedConfigError = status.CommittedConfig.Error
			sample.CommitIndex = status.CommittedIndex
			sample.LastIndex = status.LastIndex
			sample.AppliedIndex = status.AppliedIndex
			sample.DrainMode = status.Drain.Mode
			sample.DrainError = status.Drain.LastError
			sample.Draining = status.Drain.Draining
			sample.TombstonePresent = status.Drain.TombstonePresent
			probe.add(sample)
			if !probe.sleepOrStop(drainProbeInterval) {
				return
			}
		}
	}()
	return probe
}

// e2eProbeTimeout bounds a probe well beyond the largest supported grace so a
// stuck watch cannot extend the run indefinitely.
const e2eProbeTimeout = 6 * time.Minute

func (p *drainProbe) doneEarly() bool {
	select {
	case <-p.stop:
		return true
	default:
		return false
	}
}

func (p *drainProbe) sleepOrStop(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-p.stop:
		return false
	}
}

func (p *drainProbe) add(sample drainSample) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.samples) >= 5000 {
		return
	}
	p.samples = append(p.samples, sample)
}

func (p *drainProbe) recordError(message string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.errs) >= 500 {
		return
	}
	p.errs = append(p.errs, message)
}

func (p *drainProbe) startProbe() { close(p.start) }

func (p *drainProbe) stopProbe() {
	p.once.Do(func() { close(p.stop) })
	<-p.done
}

func (p *drainProbe) evidence() ([]drainSample, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]drainSample(nil), p.samples...), append([]string(nil), p.errs...)
}

// probeStatus fetches one status snapshot from an already-authenticated client
// and a fixed pod URL (the Pod object may vanish while the process still runs).
func (c *e2eCluster) probeStatus(ctx context.Context, client *http.Client, base string) (raftStatus, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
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

// loginWithRetry retries transport-level login failures only; an unexpected
// HTTP status is returned immediately.
func (c *e2eCluster) loginWithRetry(ctx context.Context, base string, timeout time.Duration) (*http.Client, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		client, err := c.login(ctx, base)
		if err == nil {
			return client, nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil, fmt.Errorf("login after retries: %w", lastErr)
}

// probeSet bundles the per-pod instrumentation for one measured shrink step.
type probeSet struct {
	streams map[string]*podLogStream
	probes  map[string]*drainProbe
	watch   *podWatch
}

func (c *e2eCluster) beginProbes(ctx context.Context, pods []corev1.Pod) *probeSet {
	c.t.Helper()
	set := &probeSet{
		streams: map[string]*podLogStream{},
		probes:  map[string]*drainProbe{},
		watch:   c.startPodWatch(ctx),
	}
	for _, pod := range pods {
		set.streams[pod.Name] = c.startPodLogStream(ctx, pod.Name)
		if probe := c.startDrainProbe(ctx, pod); probe != nil {
			set.probes[pod.Name] = probe
		}
	}
	return set
}

// releaseProbes starts sampling 100ms after the scale request.
func (c *e2eCluster) releaseProbes(set *probeSet) {
	time.Sleep(drainProbeInterval)
	for _, probe := range set.probes {
		probe.startProbe()
	}
}

// probeEvidence is the attributed instrumentation record for one shrink step.
type probeEvidence struct {
	Samples    map[string][]drainSample
	ProbeErrs  []string
	Pods       map[string]podRecord
	WatchErrs  []string
	Streams    map[string]string
	StreamErrs []string
}

func (c *e2eCluster) finishProbes(set *probeSet) probeEvidence {
	c.t.Helper()
	evidence := probeEvidence{
		Samples: map[string][]drainSample{},
		Pods:    map[string]podRecord{},
		Streams: map[string]string{},
	}
	for name, probe := range set.probes {
		samples, errs := probe.evidence()
		probe.stopProbe()
		evidence.Samples[name] = samples
		for _, err := range errs {
			evidence.ProbeErrs = append(evidence.ProbeErrs, fmt.Sprintf("%s: %s", name, err))
		}
	}
	for name, stream := range set.streams {
		stream.stopStream()
		evidence.Streams[name] = stream.text()
		evidence.StreamErrs = append(evidence.StreamErrs, stream.errors()...)
	}
	evidence.Pods, evidence.WatchErrs = set.watch.snapshot()
	set.watch.stopWatch()
	return evidence
}

// drainTimeline renders only the samples where an observed field changed, plus
// the final sample. This keeps the decisive IsRemoved/committed-index
// relationship readable in the test log without dumping 10Hz noise.
func drainTimeline(samples []drainSample) []string {
	if len(samples) == 0 {
		return []string{"no samples"}
	}
	var lines []string
	var prev drainSample
	for i, sample := range samples {
		changed := i == 0 ||
			sample.IsRemoved != prev.IsRemoved ||
			sample.LatestSelfPresent != prev.LatestSelfPresent ||
			sample.CommittedAvailable != prev.CommittedAvailable ||
			sample.CommittedSelfPresent != prev.CommittedSelfPresent ||
			sample.CommittedConfigIndex != prev.CommittedConfigIndex ||
			sample.CommitIndex != prev.CommitIndex ||
			sample.LastIndex != prev.LastIndex ||
			sample.DrainMode != prev.DrainMode ||
			sample.DrainError != prev.DrainError ||
			sample.Draining != prev.Draining ||
			sample.TombstonePresent != prev.TombstonePresent ||
			sample.CommittedConfigError != prev.CommittedConfigError
		if changed {
			lines = append(lines, fmt.Sprintf(
				"ts=%s pod=%s uid=%s is_removed=%v latest_self=%v committed_available=%v committed_self=%v committed_cfg_index=%d commit_index=%d last_index=%d applied_index=%d drain_mode=%q drain_error=%q draining=%v tombstone=%v committed_error=%q",
				sample.At.Format(time.RFC3339Nano), sample.Pod, sample.UID, sample.IsRemoved, sample.LatestSelfPresent,
				sample.CommittedAvailable, sample.CommittedSelfPresent, sample.CommittedConfigIndex,
				sample.CommitIndex, sample.LastIndex, sample.AppliedIndex, sample.DrainMode, sample.DrainError,
				sample.Draining, sample.TombstonePresent, sample.CommittedConfigError,
			))
		}
		prev = sample
	}
	last := samples[len(samples)-1]
	lines = append(lines, fmt.Sprintf(
		"FINAL ts=%s pod=%s uid=%s is_removed=%v latest_self=%v committed_available=%v committed_self=%v committed_cfg_index=%d commit_index=%d last_index=%d applied_index=%d drain_mode=%q drain_error=%q draining=%v tombstone=%v",
		last.At.Format(time.RFC3339Nano), last.Pod, last.UID, last.IsRemoved, last.LatestSelfPresent,
		last.CommittedAvailable, last.CommittedSelfPresent, last.CommittedConfigIndex,
		last.CommitIndex, last.LastIndex, last.AppliedIndex, last.DrainMode, last.DrainError,
		last.Draining, last.TombstonePresent,
	))
	return lines
}

func podRecordLine(name string, rec podRecord) string {
	return fmt.Sprintf("pod=%s uid=%s phase=%s running=%v deleting_at=%s terminated_finished=%s exited=%v",
		name, rec.UID, rec.Phase, rec.Running, formatTime(rec.DeletingAt), formatTime(rec.TerminatedFinished), rec.Exited)
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Format(time.RFC3339Nano)
}

// logProbeEvidence prints the attributed instrumentation for one shrink step:
// per-pod 100ms timelines, pod-object records before they vanish, every probe
// stream/watch error verbatim, and the tail of each pre-opened log stream.
func (c *e2eCluster) logProbeEvidence(t *testing.T, label string, evidence probeEvidence) {
	t.Helper()
	names := make([]string, 0, len(evidence.Samples))
	for name := range evidence.Samples {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, line := range drainTimeline(evidence.Samples[name]) {
			t.Logf("DRAIN PROBE %s %s", label, line)
		}
	}
	podNames := make([]string, 0, len(evidence.Pods))
	for name := range evidence.Pods {
		podNames = append(podNames, name)
	}
	sort.Strings(podNames)
	for _, name := range podNames {
		t.Logf("DRAIN POD RECORD %s %s", label, podRecordLine(name, evidence.Pods[name]))
	}
	for _, err := range evidence.WatchErrs {
		t.Logf("DRAIN WATCH ERROR %s %s", label, err)
	}
	for _, err := range evidence.ProbeErrs {
		t.Logf("DRAIN PROBE ERROR %s %s", label, err)
	}
	for _, err := range evidence.StreamErrs {
		t.Logf("DRAIN LOG STREAM ERROR %s %s", label, err)
	}
	streamNames := make([]string, 0, len(evidence.Streams))
	for name := range evidence.Streams {
		streamNames = append(streamNames, name)
	}
	sort.Strings(streamNames)
	for _, name := range streamNames {
		t.Logf("DRAIN LOG STREAM %s %s:\n%s", label, name, logTail(evidence.Streams[name], 200))
	}
}

// logTail returns the last n lines of a captured stream.
func logTail(text string, n int) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
