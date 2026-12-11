package server

import (
	"context"
	"errors"
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func testPod(name, release string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "gohookbridge",
			Labels: map[string]string{
				"app.kubernetes.io/component": "server",
				"app.kubernetes.io/instance":  release,
			},
		},
	}
}

func cleanPreStopMarker(t *testing.T) {
	t.Helper()
	_ = os.Remove(preStopExpiryMarker)
	t.Cleanup(func() { _ = os.Remove(preStopExpiryMarker) })
}

func TestPodOrdinal(t *testing.T) {
	ordinal, err := podOrdinal("gohookbridge-server-12")
	assert.NilError(t, err)
	assert.Equal(t, ordinal, 12)

	_, err = podOrdinal("gohookbridge-server")
	assert.Assert(t, err != nil)

	_, err = podOrdinal("gohookbridge-server-x")
	assert.Assert(t, err != nil)
}

func TestRunRaftPreStopHighestOrdinalDoesNotPoll(t *testing.T) {
	cleanPreStopMarker(t)
	client := fake.NewSimpleClientset(
		testPod("gohookbridge-server-0", "gohookbridge"),
		testPod("gohookbridge-server-1", "gohookbridge"),
	)
	var lists atomic.Int32
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		lists.Add(1)
		return false, nil, nil
	})

	start := time.Now()
	err := runRaftPreStop(context.Background(), client, "gohookbridge", "gohookbridge-server-1", "gohookbridge", preStopH4Wait)
	assert.NilError(t, err)
	assert.Equal(t, lists.Load(), int32(1), "the highest ordinal must perform exactly one list")
	assert.Assert(t, time.Since(start) < time.Second, "the highest ordinal must not spend the wait window")
	_, statErr := os.Stat(preStopExpiryMarker)
	assert.Assert(t, errors.Is(statErr, os.ErrNotExist), "a successful highest-ordinal shortcut must not write the marker")
}

func TestRunRaftPreStopWaitsOnlyForHigherSameReleasePods(t *testing.T) {
	cleanPreStopMarker(t)
	client := fake.NewSimpleClientset(
		testPod("gohookbridge-server-0", "gohookbridge"),
		testPod("gohookbridge-server-1", "gohookbridge"),
		testPod("other-release-server-9", "other-release"),
		testPod("gohookbridge-server-2", "gohookbridge"),
	)

	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = client.CoreV1().Pods("gohookbridge").Delete(context.Background(), "gohookbridge-server-1", metav1.DeleteOptions{})
		_ = client.CoreV1().Pods("gohookbridge").Delete(context.Background(), "gohookbridge-server-2", metav1.DeleteOptions{})
	}()

	start := time.Now()
	err := runRaftPreStop(context.Background(), client, "gohookbridge", "gohookbridge-server-0", "gohookbridge", 5*time.Second)
	assert.NilError(t, err)
	assert.Assert(t, time.Since(start) >= 200*time.Millisecond)
	// Lower ordinal 0 and the other release's ordinal 9 remain: neither blocks.
	_, statErr := os.Stat(preStopExpiryMarker)
	assert.Assert(t, errors.Is(statErr, os.ErrNotExist))
}

func TestRunRaftPreStopAPIErrorWritesMarker(t *testing.T) {
	cleanPreStopMarker(t)
	client := fake.NewSimpleClientset(testPod("gohookbridge-server-0", "gohookbridge"))
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})

	err := runRaftPreStop(context.Background(), client, "gohookbridge", "gohookbridge-server-0", "gohookbridge", time.Second)
	assert.ErrorContains(t, err, "apiserver unavailable")
	_, statErr := os.Stat(preStopExpiryMarker)
	assert.NilError(t, statErr, "an API failure must write the expiry marker")
}

func TestRunRaftPreStopTimeoutWritesMarker(t *testing.T) {
	cleanPreStopMarker(t)
	client := fake.NewSimpleClientset(
		testPod("gohookbridge-server-0", "gohookbridge"),
		testPod("gohookbridge-server-1", "gohookbridge"),
	)

	start := time.Now()
	err := runRaftPreStop(context.Background(), client, "gohookbridge", "gohookbridge-server-0", "gohookbridge", 50*time.Millisecond)
	assert.ErrorContains(t, err, "exceeded")
	assert.Assert(t, time.Since(start) < 2*time.Second)
	_, statErr := os.Stat(preStopExpiryMarker)
	assert.NilError(t, statErr, "a timeout must write the expiry marker")
}

func TestConsumePreStopExpiryMarker(t *testing.T) {
	cleanPreStopMarker(t)
	assert.NilError(t, os.WriteFile(preStopExpiryMarker, []byte("x"), 0o600))
	counter := prometheus.NewCounter(prometheus.CounterOpts{Name: "prestop_test_expired_total", Help: "Test-only preStop expiry counter."})
	srv := &Server{preStopExpired: counter}

	srv.consumePreStopExpiryMarker()

	_, statErr := os.Stat(preStopExpiryMarker)
	assert.Assert(t, errors.Is(statErr, os.ErrNotExist), "the marker must be consumed")
	var metric dto.Metric
	assert.NilError(t, counter.Write(&metric))
	assert.Equal(t, metric.GetCounter().GetValue(), 1.0)
}

func TestRunRaftPreStopDoesNotLeakGoroutines(t *testing.T) {
	cleanPreStopMarker(t)
	client := fake.NewSimpleClientset(
		testPod("gohookbridge-server-0", "gohookbridge"),
		testPod("gohookbridge-server-1", "gohookbridge"),
	)

	before := runtime.NumGoroutine()
	_ = runRaftPreStop(context.Background(), client, "gohookbridge", "gohookbridge-server-0", "gohookbridge", 50*time.Millisecond)
	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	after := runtime.NumGoroutine()
	assert.Assert(t, after <= before+1, "preStop wait must not leak goroutines: before=%d after=%d", before, after)
}
