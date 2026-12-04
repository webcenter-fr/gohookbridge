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
