package server

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// preStopNoWait keeps the historical signal-only preStop.
	preStopNoWait = time.Duration(0)
	// preStopH4Wait is the single supported bounded ordinal-serializing wait.
	preStopH4Wait = 100 * time.Second
	// preStopH4Grace is the only total grace accepted with preStopH4Wait:
	// 180s = 100s wait + 70s drain + 10s cleanup.
	preStopH4Grace = 180 * time.Second
	// preStopMargin is the required headroom between the higher ordinal's
	// drain budget and the wait.
	preStopMargin = 10 * time.Second
	// preStopMinDrain is the smallest application drain budget.
	preStopMinDrain = 5 * time.Second
	// preStopPollInterval is the bounded polling cadence while higher Pods
	// still exist.
	preStopPollInterval = time.Second
	// preStopRequestTimeout bounds every single Kubernetes API request.
	preStopRequestTimeout = 2 * time.Second
	// preStopExpiryMarker is written when the wait fails or expires. The
	// server consumes it before draining, logs a warning, and increments the
	// expiry metric.
	preStopExpiryMarker = "/tmp/gohookbridge-raft-prestop-expired"
)

// runRaftPreStop is the bounded ordinal-serializing preStop helper. It waits
// for every higher-ordinal Pod object of the same release to disappear before
// returning success. The highest ordinal performs one list and returns without
// polling or spending the wait window. Any API failure, timeout, or cancellation
// writes the expiry marker and returns an error so the shell can signal SIGTERM
// and continue with partial serialization (never a guarantee).
func runRaftPreStop(ctx context.Context, client kubernetes.Interface, namespace, podName, release string, timeout time.Duration) error {
	if client == nil {
		return markPreStopExpired(fmt.Errorf("preStop wait requires a Kubernetes clientset"))
	}
	ordinal, err := podOrdinal(podName)
	if err != nil {
		return markPreStopExpired(err)
	}
	if timeout <= 0 {
		return markPreStopExpired(fmt.Errorf("preStop wait timeout must be positive, got %s", timeout))
	}

	higher, err := hasHigherOrdinalPod(ctx, client, namespace, release, ordinal)
	if err != nil {
		return markPreStopExpired(err)
	}
	if !higher {
		return nil
	}

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(preStopPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return markPreStopExpired(fmt.Errorf("preStop wait cancelled: %w", ctx.Err()))
		case <-deadline.C:
			return markPreStopExpired(fmt.Errorf("preStop wait for higher ordinals exceeded %s", timeout))
		case <-ticker.C:
			higher, err := hasHigherOrdinalPod(ctx, client, namespace, release, ordinal)
			if err != nil {
				return markPreStopExpired(err)
			}
			if !higher {
				return nil
			}
		}
	}
}

// hasHigherOrdinalPod lists the same-release server Pods and reports whether
// any ordinal above current exists. Pod absence is sequencing only; it is not
// proof of Raft removal.
func hasHigherOrdinalPod(ctx context.Context, client kubernetes.Interface, namespace, release string, current int) (bool, error) {
	reqCtx, cancel := context.WithTimeout(ctx, preStopRequestTimeout)
	defer cancel()
	pods, err := client.CoreV1().Pods(namespace).List(reqCtx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("app.kubernetes.io/component=server,app.kubernetes.io/instance=%s", release),
	})
	if err != nil {
		return false, fmt.Errorf("list server pods in %s for release %s: %w", namespace, release, err)
	}
	for _, pod := range pods.Items {
		ordinal, err := podOrdinal(pod.Name)
		if err != nil {
			continue
		}
		if ordinal > current {
			return true, nil
		}
	}
	return false, nil
}

// podOrdinal extracts the numeric StatefulSet ordinal from a Pod name.
func podOrdinal(name string) (int, error) {
	idx := strings.LastIndex(name, "-")
	if idx < 0 || idx == len(name)-1 {
		return 0, fmt.Errorf("pod name %q has no ordinal suffix", name)
	}
	ordinal, err := strconv.Atoi(name[idx+1:])
	if err != nil || ordinal < 0 {
		return 0, fmt.Errorf("pod name %q has an invalid ordinal suffix", name)
	}
	return ordinal, nil
}

// markPreStopExpired records the non-sensitive expiry marker and returns the
// error unchanged. The marker is consumed by the server's drain path.
func markPreStopExpired(err error) error {
	// The fixed path is the documented contract with the server's drain path
	// (consumePreStopExpiryMarker): inside the container /tmp is the pod's
	// private tmpfs, the content is only a timestamp, and the permissions are
	// 0o600. A random CreateTemp name would break the inter-process handoff.
	if writeErr := os.WriteFile(preStopExpiryMarker, []byte(time.Now().UTC().Format(time.RFC3339Nano)), 0o600); writeErr != nil { //nolint:gosec // G303: fixed documented marker path, not a shared-host temp file.
		return fmt.Errorf("%w (also failed to write preStop expiry marker: %w)", err, writeErr)
	}
	return err
}

// consumePreStopExpiryMarker is called once before the application drain. It
// removes the marker left by the preStop shell, logs the documented warning,
// and increments gohookbridge_raft_prestop_wait_expired_total.
func (s *Server) consumePreStopExpiryMarker() {
	if _, err := os.Stat(preStopExpiryMarker); err != nil {
		return
	}
	_ = os.Remove(preStopExpiryMarker)
	fmt.Fprintf(os.Stderr, "preStop wait expired; proceeding with partial serialization\n")
	if s.preStopExpired != nil {
		s.preStopExpired.Inc()
	}
}
