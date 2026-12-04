package server

import (
	"context"
	"testing"
	"time"

	"github.com/disaster37/go-raft/discovery"
	"gotest.tools/v3/assert"
)

func TestNATSRoutesFromPeers(t *testing.T) {
	peers := []discovery.Peer{
		{ID: "sts-2", Address: "sts-2.headless.ns.svc.cluster.local:6001"},
		{ID: "sts-0", Address: "sts-0.headless.ns.svc.cluster.local:6001"},
		{ID: "sts-1", Address: "sts-1.headless.ns.svc.cluster.local:6001"},
	}

	routes, err := natsRoutesFromPeers("sts-1", peers, 6222)
	assert.NilError(t, err)
	assert.Equal(t, len(routes), 2)
	assert.Equal(t, routes[0], "nats://sts-0.headless.ns.svc.cluster.local:6222")
	assert.Equal(t, routes[1], "nats://sts-2.headless.ns.svc.cluster.local:6222")
}

func TestNATSRoutesFromPeersSingleReplica(t *testing.T) {
	routes, err := natsRoutesFromPeers("sts-0", []discovery.Peer{{ID: "sts-0", Address: "sts-0.headless.ns.svc:6001"}}, 6222)
	assert.NilError(t, err)
	assert.Equal(t, len(routes), 0, "a single replica legitimately has no routes")
}

func TestNATSRoutesFromPeersValidation(t *testing.T) {
	t.Run("invalid cluster port", func(t *testing.T) {
		_, err := natsRoutesFromPeers("sts-0", nil, 0)
		assert.Assert(t, err != nil)
	})

	t.Run("invalid peer address", func(t *testing.T) {
		_, err := natsRoutesFromPeers("sts-0", []discovery.Peer{{ID: "sts-1", Address: "no-port"}}, 6222)
		assert.Assert(t, err != nil)
	})
}

func TestWatchNATSRoutesCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		watchNATSRoutes(ctx, nil, "sts-0", 6222, nil)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("watchNATSRoutes did not return after cancellation")
	}
}
