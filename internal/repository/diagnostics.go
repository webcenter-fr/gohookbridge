package repository

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/webcenter-fr/gohookbridge/internal/domain"
)

// clusterIDFile and generationFile mirror go-raft's local identity formats.
const (
	clusterIDFile  = "cluster-id"
	generationFile = "generation"
)

// RaftStatus returns an authenticated, non-sensitive operational snapshot.
// A committed-configuration read failure is returned to the caller so the API
// can answer 503; individual desired/recovery read failures stay visible in the
// status fields and never become zero authority.
func (rs *RaftStore) RaftStatus(ctx context.Context) (domain.RaftStatus, error) {
	status := domain.RaftStatus{
		Members:         make([]domain.RaftMemberStatus, 0),
		DesiredReplicas: -1,
	}
	if rs == nil || rs.node == nil {
		return status, fmt.Errorf("raft store is not initialized")
	}

	status.NodeID = rs.node.NodeID()
	status.Ready = rs.node.IsCleanState()

	cfg, err := rs.node.GetConfiguration()
	if err != nil {
		return status, fmt.Errorf("read committed raft configuration: %w", err)
	}
	for _, srv := range cfg.Servers {
		status.Members = append(status.Members, domain.RaftMemberStatus{
			ID:       string(srv.ID),
			Address:  string(srv.Address),
			Suffrage: srv.Suffrage.String(),
		})
	}

	status.LeaderAddress, status.LeaderID = rs.node.LeaderWithID()
	term, err := parseRaftTerm(rs.node.Stats()["term"])
	if err != nil {
		return status, err
	}
	status.Term = term
	status.AppliedIndex = rs.node.AppliedIndex()
	status.CommittedIndex = rs.node.CommittedIndex()

	status.ClusterID, status.Keyring.RecoveryReadError = rs.readClusterIdentity(ctx)
	status.Generation = rs.readGeneration(ctx)

	if rs.desired != nil {
		_, generation, successAt, lastErr := rs.desired.Snapshot()
		status.DesiredGeneration = generation
		status.LastDesiredReadAt = successAt
		status.DesiredReadError = lastErr
	}
	if rs.replicaReader != nil {
		if replicas, ok := rs.replicaReader.Replicas(ctx); ok {
			status.DesiredReplicas = int(replicas)
		}
	}

	if manager := rs.node.KeyringManager(); manager != nil {
		status.Keyring.Enabled = true
		status.Keyring.Digest = manager.InstalledDigest()
		status.Keyring.InstallError = manager.InstallError()
		if kr := manager.CurrentKeyring(); kr != nil {
			status.Keyring.Term = kr.Term
			status.Keyring.AppliedIndex = kr.AppliedIndex
			status.Keyring.ActiveKeyID = kr.ActiveKeyID
			status.Keyring.KeyCount = len(kr.Keys)
			status.Keyring.Phase = string(kr.Phase())
			if presentation := kr.PresentationKey(); presentation != nil {
				status.Keyring.PresentationKeyID = presentation.ID
			}
			// Discard the keyring material immediately: only metadata above is
			// retained.
			kr = nil
		}
	}

	status.Drain.Draining, status.Drain.Mode, status.Drain.LastError = rs.DrainStatus()
	status.Drain.Removed = rs.node.IsRemoved()
	status.Drain.TombstonePresent = rs.TombstonePresent()

	return status, nil
}

// parseRaftTerm converts the node's raw term stat into a uint64. A missing or
// malformed stat returns an operational error rather than a silent zero, so the
// status API reports 503 instead of fabricating a term.
func parseRaftTerm(raw string) (uint64, error) {
	if raw == "" {
		return 0, fmt.Errorf("read raft term: missing from node stats")
	}
	term, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("read raft term %q: %w", raw, err)
	}
	return term, nil
}

// Identity returns the node and cluster identity without exposing key
// material. It is used by the identity metrics watcher.
func (rs *RaftStore) Identity(ctx context.Context) (clusterID, nodeID string, err error) {
	if rs == nil || rs.node == nil {
		return "", "", fmt.Errorf("raft store is not initialized")
	}
	readCtx, cancel := context.WithTimeout(ctx, identityReadTimeout)
	defer cancel()
	clusterID, _ = rs.readClusterIdentity(readCtx)
	return clusterID, rs.node.NodeID(), nil
}

// readClusterIdentity prefers the configured keyring store and falls back to
// the local cluster-id file. The returned keyring is discarded immediately.
func (rs *RaftStore) readClusterIdentity(ctx context.Context) (string, string) {
	if rs.keyringStore != nil {
		// The returned keyring is discarded immediately; only the identity is
		// retained.
		_, identity, err := rs.keyringStore.LoadKeyring(ctx)
		if err == nil {
			if identity.ClusterID != "" {
				return identity.ClusterID, ""
			}
		} else {
			if local, ok := rs.readLocalClusterID(); ok {
				return local, err.Error()
			}
			return "", err.Error()
		}
	}
	local, _ := rs.readLocalClusterID()
	return local, ""
}

func (rs *RaftStore) readLocalClusterID() (string, bool) {
	if rs.dir == "" {
		return "", false
	}
	raw, err := os.ReadFile(filepath.Join(rs.dir, clusterIDFile)) // #nosec G304 -- fixed identity file under the data dir
	if err != nil || len(raw) == 0 {
		return "", false
	}
	return string(raw), true
}

// readGeneration reads the fence through the error-aware interface when
// available, falling back to the local file strictly for display.
func (rs *RaftStore) readGeneration(ctx context.Context) uint64 {
	if rs.generation != nil {
		if reader, ok := rs.generation.(interface {
			ReadClusterGenerationE(context.Context) (uint64, error)
		}); ok {
			if gen, err := reader.ReadClusterGenerationE(ctx); err == nil {
				return gen
			}
		} else if gen, ok := rs.generation.ReadClusterGeneration(ctx); ok {
			return gen
		}
	}
	if rs.dir == "" {
		return 0
	}
	raw, err := os.ReadFile(filepath.Join(rs.dir, generationFile)) // #nosec G304 -- fixed generation file under the data dir
	if err != nil {
		return 0
	}
	gen, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil {
		return 0
	}
	return gen
}

// identityReadTimeout bounds diagnostics identity reads.
const identityReadTimeout = 2 * time.Second
