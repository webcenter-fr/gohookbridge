package repository

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/disaster37/go-raft/discovery"
	"gotest.tools/v3/assert"
)

type fakeDesiredSource struct {
	peers      []discovery.Peer
	generation int64
	err        error
	calls      int
}

func (f *fakeDesiredSource) ResolveDesiredPeers(context.Context) ([]discovery.Peer, int64, error) {
	f.calls++
	if f.err != nil {
		return nil, 0, f.err
	}
	return f.peers, f.generation, nil
}

func TestObservedDesiredPeersRecordsSuccessfulRead(t *testing.T) {
	source := &fakeDesiredSource{
		peers:      []discovery.Peer{{ID: "sts-0", Address: "sts-0.svc:6001"}},
		generation: 12,
	}
	observed := NewObservedDesiredPeers(source)
	peers, generation, err := observed.ResolveDesiredPeers(context.Background())
	assert.NilError(t, err)
	assert.Equal(t, generation, int64(12))
	assert.Equal(t, len(peers), 1)

	// Mutating the returned slice must not corrupt the snapshot.
	peers[0].ID = "mutated"

	snapshot, snapshotGeneration, successAt, lastErr := observed.Snapshot()
	assert.Equal(t, snapshotGeneration, int64(12))
	assert.Equal(t, snapshot[0].ID, "sts-0")
	assert.Assert(t, !successAt.IsZero())
	assert.Equal(t, lastErr, "")
}

func TestObservedDesiredPeersErrorNeverBecomesCachedSuccess(t *testing.T) {
	source := &fakeDesiredSource{
		peers:      []discovery.Peer{{ID: "sts-0", Address: "sts-0.svc:6001"}},
		generation: 3,
	}
	observed := NewObservedDesiredPeers(source)
	_, _, err := observed.ResolveDesiredPeers(context.Background())
	assert.NilError(t, err)

	source.err = errors.New("kubernetes API unavailable")
	peers, generation, err := observed.ResolveDesiredPeers(context.Background())
	assert.Assert(t, err != nil)
	assert.Assert(t, peers == nil, "a failed read must never return the cached peer set")
	assert.Equal(t, generation, int64(0))

	snapshot, snapshotGeneration, _, lastErr := observed.Snapshot()
	assert.Equal(t, len(snapshot), 1, "diagnostics retain the last successful read")
	assert.Equal(t, snapshotGeneration, int64(3))
	assert.Assert(t, strings.Contains(lastErr, "kubernetes API unavailable"))
}

func TestObservedDesiredPeersNilSourceFails(t *testing.T) {
	observed := NewObservedDesiredPeers(nil)
	peers, _, err := observed.ResolveDesiredPeers(context.Background())
	assert.Assert(t, err != nil)
	assert.Assert(t, peers == nil)
}
