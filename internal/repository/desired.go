package repository

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/disaster37/go-raft/discovery"
)

// errDesiredPeersUnavailable is returned when no live desired source is wired.
var errDesiredPeersUnavailable = errors.New("desired peers source is not configured")

// ObservedDesiredPeers wraps a discovery.DesiredPeerSource with a diagnostic
// snapshot of the last successful read. It is observation only: resolution
// errors are returned to the caller (Raft) and a cached snapshot is never
// promoted to a successful resolution, so an API outage can never look like a
// zero-replica desired state.
type ObservedDesiredPeers struct {
	source discovery.DesiredPeerSource

	mu         sync.RWMutex
	peers      []discovery.Peer
	generation int64
	successAt  time.Time
	lastErr    string
}

// NewObservedDesiredPeers wraps source. A nil source yields a resolver that
// always fails, never a successful empty set.
func NewObservedDesiredPeers(source discovery.DesiredPeerSource) *ObservedDesiredPeers {
	return &ObservedDesiredPeers{source: source}
}

// ResolveDesiredPeers implements discovery.DesiredPeerSource.
func (o *ObservedDesiredPeers) ResolveDesiredPeers(ctx context.Context) ([]discovery.Peer, int64, error) {
	if o == nil || o.source == nil {
		err := errDesiredPeersUnavailable
		o.recordError(err)
		return nil, 0, err
	}
	peers, generation, err := o.source.ResolveDesiredPeers(ctx)
	if err != nil {
		o.recordError(err)
		return nil, 0, err
	}
	o.mu.Lock()
	o.peers = clonePeers(peers)
	o.generation = generation
	o.successAt = time.Now()
	o.lastErr = ""
	o.mu.Unlock()
	return peers, generation, nil
}

// Snapshot returns a deep copy of the last successful read plus the most
// recent error. It is diagnostics only and must never drive membership.
func (o *ObservedDesiredPeers) Snapshot() (peers []discovery.Peer, generation int64, successAt time.Time, lastErr string) {
	if o == nil {
		return nil, 0, time.Time{}, ""
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	return clonePeers(o.peers), o.generation, o.successAt, o.lastErr
}

func (o *ObservedDesiredPeers) recordError(err error) {
	if o == nil || err == nil {
		return
	}
	o.mu.Lock()
	o.lastErr = err.Error()
	o.mu.Unlock()
}

func clonePeers(peers []discovery.Peer) []discovery.Peer {
	if peers == nil {
		return nil
	}
	out := make([]discovery.Peer, len(peers))
	copy(out, peers)
	return out
}
