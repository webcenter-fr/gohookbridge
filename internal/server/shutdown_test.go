package server

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	goraft "github.com/disaster37/go-raft"
	"gotest.tools/v3/assert"
)

func TestDrainBudget(t *testing.T) {
	tests := []struct {
		name    string
		grace   time.Duration
		wait    time.Duration
		want    time.Duration
		wantErr bool
	}{
		{name: "minimum zero-wait configuration", grace: 15 * time.Second, wait: 0, want: 5 * time.Second},
		{name: "default zero-wait configuration", grace: 60 * time.Second, wait: 0, want: 50 * time.Second},
		{name: "H1 zero-wait configuration", grace: 120 * time.Second, wait: 0, want: 110 * time.Second},
		{name: "H4 serialized configuration", grace: 180 * time.Second, wait: 100 * time.Second, want: 70 * time.Second},
		{name: "grace below the minimum", grace: 14 * time.Second, wait: 0, wantErr: true},
		{name: "unsupported wait", grace: 180 * time.Second, wait: 50 * time.Second, wantErr: true},
		{name: "negative wait", grace: 180 * time.Second, wait: -time.Second, wantErr: true},
		{name: "H4 wait without H4 grace", grace: 120 * time.Second, wait: 100 * time.Second, wantErr: true},
		{name: "H4 wait requires the H4 grace split", grace: 15 * time.Second, wait: 100 * time.Second, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			budget, err := drainBudget(tc.grace, tc.wait)
			if tc.wantErr {
				assert.Assert(t, err != nil)
				return
			}
			assert.NilError(t, err)
			assert.Equal(t, budget, tc.want)
			// grace = wait + drain + 10s cleanup, and a non-zero wait covers
			// the higher ordinal's drain plus the 10s margin.
			assert.Equal(t, tc.grace, tc.wait+budget+shutdownCleanupReserve)
			if tc.wait != 0 {
				assert.Assert(t, tc.wait >= budget+preStopMargin)
			}
		})
	}
}

func TestRunDrainsOnceBeforeHTTPShutdown(t *testing.T) {
	var drainCalls atomic.Int32
	drained := make(chan goraft.ShutdownMode, 1)

	srv := &Server{
		httpServer:             newHTTPServer("127.0.0.1:0", http.NotFoundHandler()),
		terminationGracePeriod: 60 * time.Second,
		drainRaft: func(context.Context) (goraft.ShutdownMode, error) {
			drainCalls.Add(1)
			mode := goraft.ShutdownRestart
			drained <- mode
			return mode, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()

	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case mode := <-drained:
		assert.Equal(t, mode, goraft.ShutdownRestart)
	case <-time.After(5 * time.Second):
		t.Fatal("Run never drained Raft")
	}

	select {
	case err := <-done:
		assert.NilError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after shutdown")
	}
	assert.Equal(t, drainCalls.Load(), int32(1), "the shutdown path must perform exactly one drain")
}

func TestRunDrainsOnBindFailure(t *testing.T) {
	var drainCalls atomic.Int32
	srv := &Server{
		httpServer:             newHTTPServer("256.256.256.256:99999", http.NotFoundHandler()),
		terminationGracePeriod: 60 * time.Second,
		drainRaft: func(context.Context) (goraft.ShutdownMode, error) {
			drainCalls.Add(1)
			return goraft.ShutdownRestart, nil
		},
	}

	err := srv.Run(context.Background())
	assert.Assert(t, err != nil, "a bind failure must be returned")
	assert.Equal(t, drainCalls.Load(), int32(1))
}

func TestRunDrainTimeoutStillShutsHTTPDown(t *testing.T) {
	var drainCancelled atomic.Bool
	srv := &Server{
		httpServer:             newHTTPServer("127.0.0.1:0", http.NotFoundHandler()),
		terminationGracePeriod: 15 * time.Second,
		drainRaft: func(ctx context.Context) (goraft.ShutdownMode, error) {
			<-ctx.Done()
			drainCancelled.Store(true)
			return "", ctx.Err()
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		assert.NilError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not finish after a drain timeout")
	}
	assert.Assert(t, drainCancelled.Load())
}
