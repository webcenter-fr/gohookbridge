package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	goraft "github.com/disaster37/go-raft"
	"github.com/disaster37/go-raft/discovery"
	"github.com/webcenter-fr/gohookbridge/internal/domain"
	"gotest.tools/v3/assert"
)

func TestManagedSecretBootstrapIdentityAndRestart(t *testing.T) {
	store, clientset, _, restart := managedSecretHarness(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	assert.NilError(t, store.WaitForLeader(ctx))

	secrets := listSecrets(t, clientset, "gohookbridge")
	assert.Equal(t, len(secrets), 1, "exactly one managed bootstrap Secret must exist")
	secret := secrets[0]
	assert.Equal(t, secret.Name, "raft-bootstrap")
	for _, key := range []string{"ca.crt", "ca.key", "cluster-id", "bootstrap-token", "bootstrap-state", "generation"} {
		_, ok := secret.Data[key]
		assert.Assert(t, ok, "managed Secret is missing %q", key)
	}

	clusterID, nodeID, err := store.Identity(ctx)
	assert.NilError(t, err)
	assert.Equal(t, nodeID, "sts-0")
	assert.Assert(t, clusterID != "", "the cluster identity must be initialized")

	assert.NilError(t, store.CreateChannel(ctx, &domain.Channel{ID: "before-restart"}))

	restarted := restart()
	restartCtx, restartCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer restartCancel()
	assert.NilError(t, restarted.WaitForLeader(restartCtx))

	clusterIDAfter, _, err := restarted.Identity(restartCtx)
	assert.NilError(t, err)
	assert.Equal(t, clusterIDAfter, clusterID, "restart on the same PVC must keep the cluster identity")
	_, err = restarted.GetChannel(restartCtx, "before-restart")
	assert.NilError(t, err, "application data must survive the restart")

	secrets = listSecrets(t, clientset, "gohookbridge")
	assert.Equal(t, len(secrets), 1, "restart must not create a second managed Secret")
}

func TestLiveDesiredScaleUpAndDownWithCleanRejoin(t *testing.T) {
	h := newStatefulHarness(t, 3)
	h.nodes[0].desired.set([]discovery.Peer{{ID: "node-0", Address: h.nodes[0].addr}}, 1)
	h.startNode(0)
	leader := h.waitLeader()
	h.waitMembership(leader, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	assert.NilError(t, leader.CreateChannel(ctx, &domain.Channel{ID: "scaled"}))

	// 1 -> 3: live desired state drives additions without a pod template change.
	allPeers := h.peers()
	for _, node := range h.nodes {
		node.desired.set(allPeers, 2)
	}
	h.startNode(1)
	h.startNode(2)
	h.waitMembership(leader, 3)

	for i := 0; i < 3; i++ {
		waitForChannel(t, h.nodes[i].store, "scaled")
	}

	// 3 -> 1: descending committed removals, then drained tombstones.
	reduced := []discovery.Peer{allPeers[0]}
	for _, node := range h.nodes {
		node.desired.set(reduced, 3)
	}
	h.waitMembership(leader, 1)
	// The desired survivor retains the replicated write across the committed
	// 3->1 shrink, before any node rejoins.
	waitForChannel(t, h.nodes[0].store, "scaled")

	for i := 1; i < 3; i++ {
		drainCtx, drainCancel := context.WithTimeout(context.Background(), 15*time.Second)
		mode, err := h.nodes[i].store.DrainForShutdown(drainCtx)
		drainCancel()
		assert.NilError(t, err)
		assert.Equal(t, mode, goraft.ShutdownScaleDown)
		assert.Assert(t, h.nodes[i].store.TombstonePresent(), "a scale-down drain must persist a tombstone")
		h.shutdownNode(i)
	}

	// Scale back to 3 with retained PVCs: removed nodes rejoin cleanly and get
	// application data from the leader.
	restored := h.peers()
	for _, node := range h.nodes {
		node.desired.set(restored, 4)
	}
	h.startNode(1)
	h.startNode(2)
	h.waitMembership(leader, 3)
	for i := 0; i < 3; i++ {
		waitForChannel(t, h.nodes[i].store, "scaled")
	}
}

// TestRemovedLeaderTransfersAndCommitsDirectScaleDown forces a non-survivor
// leader before a direct 3->1 shrink. go-raft v1.1.0 must transfer leadership
// to the desired survivor, which commits both removals; the removed leader and
// follower then drain with committed-absence scale-down modes. No node removes
// itself and no recovery restart is involved.
func TestRemovedLeaderTransfersAndCommitsDirectScaleDown(t *testing.T) {
	h := newStatefulHarness(t, 3)
	h.startAll()
	h.waitMembership(h.waitLeader(), 3)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	leaderIndex := func() int {
		for i, node := range h.nodes {
			if node.store != nil && node.store.IsLeader() {
				return i
			}
		}
		return -1
	}

	// Ordinal 0 must survive, so force the leader to be an ordinal that the
	// shrink will remove: stop ordinal 0, let the remaining quorum elect, then
	// restart ordinal 0 as a follower.
	h.shutdownNode(0)
	deadline := time.Now().Add(20 * time.Second)
	for leaderIndex() <= 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	removedLeader := leaderIndex()
	assert.Assert(t, removedLeader > 0, "the scale-down must start with a removed leader")
	h.startNode(0)
	h.waitMembership(h.nodes[removedLeader].store, 3)
	// A restart can occasionally trigger a new election; keep stepping the
	// survivor down until a removed ordinal leads again.
	deadline = time.Now().Add(20 * time.Second)
	for h.nodes[0].store.IsLeader() && time.Now().Before(deadline) {
		assert.NilError(t, h.nodes[0].store.StepDown(ctx))
		time.Sleep(100 * time.Millisecond)
	}
	removedLeader = leaderIndex()
	assert.Assert(t, removedLeader > 0, "the scale-down must start with a removed leader")

	assert.NilError(t, h.nodes[removedLeader].store.CreateChannel(ctx, &domain.Channel{ID: "direct-shrink"}))

	reduced := []discovery.Peer{{ID: h.nodes[0].id, Address: h.nodes[0].addr}}
	for _, node := range h.nodes {
		node.desired.set(reduced, 2)
	}
	h.waitMembership(h.nodes[0].store, 1)
	waitForChannel(t, h.nodes[0].store, "direct-shrink")

	for i := 2; i >= 1; i-- {
		drainCtx, drainCancel := context.WithTimeout(context.Background(), 15*time.Second)
		mode, err := h.nodes[i].store.DrainForShutdown(drainCtx)
		drainCancel()
		assert.NilError(t, err)
		assert.Equal(t, mode, goraft.ShutdownScaleDown)
		assert.Assert(t, h.nodes[i].store.TombstonePresent())
		h.shutdownNode(i)
	}

	cfg, err := h.nodes[0].store.GetConfiguration()
	assert.NilError(t, err)
	assert.Equal(t, len(cfg.Servers), 1)
	assert.Equal(t, string(cfg.Servers[0].ID), h.nodes[0].id)
}

func TestDesiredAPIFailureNeverShrinksMembership(t *testing.T) {
	h := newStatefulHarness(t, 2)
	h.startAll()
	leader := h.waitLeader()
	h.waitMembership(leader, 2)

	before, err := leader.GetConfiguration()
	assert.NilError(t, err)

	// Every node's desired read fails: no membership mutation, no wipe.
	for _, node := range h.nodes {
		node.desired.setError(errors.New("kubernetes API unavailable"))
	}
	time.Sleep(2 * time.Second)

	after, err := leader.GetConfiguration()
	assert.NilError(t, err)
	assert.Assert(t, sameConfiguration(before, after), "a desired-read failure must never change membership")

	// A later successful read still converges.
	for _, node := range h.nodes {
		node.desired.set(h.peers(), 2)
	}
	h.waitMembership(leader, 2)
}
