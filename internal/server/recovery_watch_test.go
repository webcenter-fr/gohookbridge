package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

type fakeLeaderView struct {
	leader        bool
	leaderAddress string
}

func (f fakeLeaderView) IsLeader() bool        { return f.leader }
func (f fakeLeaderView) LeaderAddress() string { return f.leaderAddress }

type fakeReplicaReader struct {
	replicas int32
	err      error
}

func (f fakeReplicaReader) DesiredReplicas(context.Context) (int32, error) {
	return f.replicas, f.err
}

// testRecoveryWatcher drives the watcher with a deterministic clock so the
// no-restart guarantee for a healthy direct shrink is exercised without
// waiting for the real 5s poll interval or the 60s leadership budget.
func testRecoveryWatcher(t *testing.T, raft *fakeLeaderView, reader fakeReplicaReader) (*singleNodeRecoveryWatcher, *int) {
	t.Helper()
	now := time.Unix(0, 0)
	terminations := 0
	return &singleNodeRecoveryWatcher{
		reader:            reader,
		raft:              raft,
		leaderWaitTimeout: 60 * time.Second,
		terminate: func() {
			terminations++
		},
		now: func() time.Time { return now },
	}, &terminations
}

func TestSingleNodeRecoveryIgnoresHealthyDirectShrink(t *testing.T) {
	raft := &fakeLeaderView{}
	watcher, terminations := testRecoveryWatcher(t, raft, fakeReplicaReader{replicas: 1})
	ctx := context.Background()

	// The scale-down has already been observed, but leadership is still being
	// handed to the desired survivor.
	raft.leader = false
	watcher.poll(ctx)
	watcher.now = func() time.Time { return time.Unix(0, 0).Add(5 * time.Second) }
	watcher.poll(ctx)

	// The survivor takes leadership well before the budget; the watcher must
	// reset and must never restart a healthy shrink.
	raft.leader = true
	watcher.now = func() time.Time { return time.Unix(0, 0).Add(10 * time.Second) }
	assert.Assert(t, !watcher.poll(ctx))
	assert.Equal(t, *terminations, 0)

	raft.leader = false
	raft.leaderAddress = ""
	watcher.now = func() time.Time { return time.Unix(0, 0).Add(20 * time.Second) }
	watcher.poll(ctx)
	watcher.now = func() time.Time { return time.Unix(0, 0).Add(70 * time.Second) }
	assert.Assert(t, !watcher.poll(ctx), "a fresh 50s leaderless window is below the 60s budget")
	assert.Equal(t, *terminations, 0)

	// A reachable leader (follower with a known leader) also resets the clock.
	raft.leaderAddress = "survivor:6001"
	watcher.now = func() time.Time { return time.Unix(0, 0).Add(80 * time.Second) }
	watcher.poll(ctx)
	assert.Equal(t, *terminations, 0)
}

func TestSingleNodeRecoveryRequiresTimeoutAndOneReplica(t *testing.T) {
	tests := []struct {
		name      string
		replicas  int32
		readErr   error
		wantAfter bool
	}{
		{name: "one replica after the timeout", replicas: 1, wantAfter: true},
		{name: "two replicas never restarts", replicas: 2},
		{name: "failed read never restarts", replicas: 1, readErr: errors.New("kubernetes unavailable")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raft := &fakeLeaderView{}
			watcher, terminations := testRecoveryWatcher(t, raft, fakeReplicaReader{replicas: tc.replicas, err: tc.readErr})
			ctx := context.Background()

			watcher.poll(ctx)
			watcher.now = func() time.Time { return time.Unix(0, 0).Add(59 * time.Second) }
			assert.Assert(t, !watcher.poll(ctx), "below the budget must never restart")
			assert.Equal(t, *terminations, 0)

			watcher.now = func() time.Time { return time.Unix(0, 0).Add(60 * time.Second) }
			terminated := watcher.poll(ctx)
			assert.Equal(t, terminated, tc.wantAfter)
			if tc.wantAfter {
				assert.Equal(t, *terminations, 1)
			} else {
				assert.Equal(t, *terminations, 0)
			}
		})
	}
}
