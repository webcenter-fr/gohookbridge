//go:build !windows

package server

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	goraft "github.com/disaster37/go-raft"
	"github.com/webcenter-fr/gohookbridge/pkg/nats"
	"gotest.tools/v3/assert"
)

const signalHelperEnv = "GOHOOKBRIDGE_SIGNAL_HELPER"

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestServerRunOwnsSIGTERMWithEmbeddedNATS proves the process survives SIGTERM
// long enough for Server.Run's drain to finish while the embedded NATS server
// is running. A regression here means NATS installed its own handler again and
// os.Exit(0) races the drain.
func TestServerRunOwnsSIGTERMWithEmbeddedNATS(t *testing.T) {
	if mode := os.Getenv(signalHelperEnv); mode != "" {
		runSignalHelper(t, mode)
		return
	}

	for _, mode := range []string{"external-sigterm", "terminate-self"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestServerRunOwnsSIGTERMWithEmbeddedNATS$")
			cmd.Env = append(os.Environ(), signalHelperEnv+"="+mode)
			var out lockedBuffer
			cmd.Stdout = &out
			cmd.Stderr = &out
			assert.NilError(t, cmd.Start())
			t.Cleanup(func() { _ = cmd.Process.Kill() })

			waitForOutput(t, cmd, &out, "HELPER_READY", 20*time.Second)
			if mode == "external-sigterm" {
				assert.NilError(t, cmd.Process.Signal(syscall.SIGTERM))
			}

			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				assert.NilError(t, err, "helper output:\n%s", out.String())
			case <-time.After(20 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("helper did not exit after SIGTERM; output:\n%s", out.String())
			}

			text := out.String()
			for _, marker := range []string{
				"shutdown observed; draining raft before HTTP shutdown",
				"RAFT_DRAIN_STATE phase=enter",
				"RAFT_DRAIN_STATE phase=exit",
				"raft drain completed (mode=scale-down)",
			} {
				assert.Assert(t, strings.Contains(text, marker), "missing %q in helper output:\n%s", marker, text)
			}
			assert.Assert(t, !strings.Contains(text, `Trapped "terminated" signal`),
				"the embedded NATS server must not handle SIGTERM; output:\n%s", text)
		})
	}
}

func waitForOutput(t *testing.T, cmd *exec.Cmd, out *lockedBuffer, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(out.String(), want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	t.Fatalf("helper never printed %q; output:\n%s", want, out.String())
}

// runSignalHelper starts the real embedded NATS server and Server.Run, then
// either waits for an external SIGTERM or sends one to itself through the same
// terminateSelf() path the single-node recovery watcher uses.
func runSignalHelper(t *testing.T, mode string) {
	t.Helper()

	httpAddr := freeTCPAddr(t)
	natsAddr := freeTCPAddr(t)
	_, natsPortText, err := net.SplitHostPort(natsAddr)
	assert.NilError(t, err)
	natsPort, err := strconv.Atoi(natsPortText)
	assert.NilError(t, err)

	broker, err := nats.New(nats.Config{
		NodeID:         "signal-helper",
		Port:           natsPort,
		BufferSize:     100,
		DisableCluster: true,
	})
	assert.NilError(t, err)

	srv := &Server{
		broker:                 broker,
		httpServer:             newHTTPServer(httpAddr, http.NotFoundHandler()),
		terminationGracePeriod: 60 * time.Second,
		drainRaft: func(context.Context) (goraft.ShutdownMode, error) {
			fmt.Fprintln(os.Stderr, "RAFT_DRAIN_STATE phase=enter")
			time.Sleep(300 * time.Millisecond)
			fmt.Fprintln(os.Stderr, "RAFT_DRAIN_STATE phase=exit")
			return goraft.ShutdownScaleDown, nil
		},
	}

	done := make(chan error, 1)
	go func() { done <- srv.Run(context.Background()) }()
	waitForTCP(t, httpAddr, 10*time.Second)
	fmt.Fprintln(os.Stdout, "HELPER_READY")

	if mode == "terminate-self" {
		terminateSelf()
	}

	assert.NilError(t, <-done)
}

func freeTCPAddr(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	assert.NilError(t, err)
	addr := listener.Addr().String()
	assert.NilError(t, listener.Close())
	return addr
}

func waitForTCP(t *testing.T, addr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := (&net.Dialer{Timeout: 100 * time.Millisecond}).DialContext(context.Background(), "tcp", addr)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("listener %s never became ready", addr)
}
