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
	t.Run("default grace reserves ten seconds", func(t *testing.T) {
		budget, err := drainBudget(60 * time.Second)
		assert.NilError(t, err)
		assert.Equal(t, budget, 50*time.Second)
	})

	t.Run("minimum grace leaves exactly five seconds", func(t *testing.T) {
		budget, err := drainBudget(15 * time.Second)
		assert.NilError(t, err)
		assert.Equal(t, budget, 5*time.Second)
	})

	t.Run("grace below the minimum is rejected", func(t *testing.T) {
		_, err := drainBudget(14 * time.Second)
		assert.Assert(t, err != nil)
	})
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
