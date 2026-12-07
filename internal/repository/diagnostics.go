package repository

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	hraft "github.com/hashicorp/raft"
	"github.com/webcenter-fr/gohookbridge/internal/domain"
)

// clusterIDFile and generationFile mirror go-raft's local identity formats.
const (
	clusterIDFile  = "cluster-id"
	generationFile = "generation"
)

// committedConfigScanLimit bounds the backward log scan used to reconstruct
// the committed configuration. Configuration entries are rare, so a normal read
// stops after a handful of entries; the limit only protects diagnostics from
// unbounded work on a long command tail.
const committedConfigScanLimit = 4096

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

	// hashicorp/raft documents GetConfiguration as "the latest configuration.
	// This may not yet be committed." Expose it as the latest view only.
	cfg, err := rs.node.GetConfiguration()
	if err != nil {
		return status, fmt.Errorf("read latest raft configuration: %w", err)
	}
	status.Latest = newRaftConfigView("get_configuration", 0, cfg, status.NodeID)
	status.Members = status.Latest.Members

	status.LeaderAddress, status.LeaderID = rs.node.LeaderWithID()
	term, err := parseRaftTerm(rs.node.Stats()["term"])
	if err != nil {
		return status, err
	}
	status.Term = term
	status.AppliedIndex = rs.node.AppliedIndex()
	status.CommittedIndex = rs.node.CommittedIndex()
	status.LastIndex = rs.lastIndex()

	status.Committed = rs.committedConfigurationView(status.CommittedIndex, status.NodeID)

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

// newRaftConfigView converts a hashicorp/raft configuration into the
// allowlisted member view. index is only set for the committed (log-derived)
// view because GetConfiguration exposes no index.
func newRaftConfigView(source string, index uint64, cfg hraft.Configuration, selfID string) domain.RaftConfigView {
	view := domain.RaftConfigView{
		Available: true,
		Source:    source,
		Index:     index,
		Members:   make([]domain.RaftMemberStatus, 0, len(cfg.Servers)),
	}
	for _, srv := range cfg.Servers {
		view.Members = append(view.Members, domain.RaftMemberStatus{
			ID:       string(srv.ID),
			Address:  string(srv.Address),
			Suffrage: srv.Suffrage.String(),
		})
		if string(srv.ID) == selfID {
			view.SelfPresent = true
		}
	}
	return view
}

// lastIndex returns the last log index. It prefers the node stat and falls back
// to the log store so the field is meaningful even when stats are unavailable.
func (rs *RaftStore) lastIndex() uint64 {
	if raw := rs.node.Stats()["last_log_index"]; raw != "" {
		if idx, err := strconv.ParseUint(raw, 10, 64); err == nil {
			return idx
		}
	}
	backend := rs.node.Storage()
	if backend == nil || backend.LogStore() == nil {
		return 0
	}
	last, err := backend.LogStore().LastIndex()
	if err != nil {
		return 0
	}
	return last
}

// committedConfigurationView reconstructs the configuration that is committed
// on this node: the newest LogConfiguration entry with index <= commitIndex in
// the local log store. This is a genuine committed view, not GetConfiguration,
// which hashicorp/raft documents as possibly uncommitted. When the entry has
// been compacted into a snapshot the view reports Available=false with the
// reason instead of substituting the latest configuration.
//
// The result is cached per commit index: status is polled frequently while a
// pod drains and commit_index does not move during that window, so the backward
// scan runs once per commit advance rather than on every request.
func (rs *RaftStore) committedConfigurationView(commitIndex uint64, selfID string) domain.RaftConfigView {
	if commitIndex == 0 {
		return domain.RaftConfigView{Source: "log_store", Error: "commit index is zero"}
	}

	rs.committedCfgMu.Lock()
	if rs.committedCfgFor == commitIndex {
		index, cfg, ok, errText := rs.committedCfgIndex, rs.committedCfg, rs.committedCfgOK, rs.committedCfgErr
		rs.committedCfgMu.Unlock()
		return committedViewFromCache(index, cfg, ok, errText, selfID)
	}
	rs.committedCfgMu.Unlock()

	index, cfg, err := rs.scanCommittedConfiguration(commitIndex)
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	rs.committedCfgMu.Lock()
	rs.committedCfgFor = commitIndex
	rs.committedCfgIndex = index
	rs.committedCfg = cfg
	rs.committedCfgOK = err == nil
	rs.committedCfgErr = errText
	rs.committedCfgMu.Unlock()

	return committedViewFromCache(index, cfg, err == nil, errText, selfID)
}

func committedViewFromCache(index uint64, cfg hraft.Configuration, ok bool, errText, selfID string) domain.RaftConfigView {
	if !ok {
		return domain.RaftConfigView{Source: "log_store", Error: errText}
	}
	return newRaftConfigView("log_store", index, cfg, selfID)
}

// scanCommittedConfiguration walks backwards from commitIndex looking for the
// most recent configuration entry. The scan is bounded and never mutates raft
// state.
func (rs *RaftStore) scanCommittedConfiguration(commitIndex uint64) (uint64, hraft.Configuration, error) {
	backend := rs.node.Storage()
	if backend == nil || backend.LogStore() == nil {
		return 0, hraft.Configuration{}, fmt.Errorf("log store is unavailable")
	}
	return scanCommittedConfiguration(backend.LogStore(), commitIndex)
}

func scanCommittedConfiguration(logs hraft.LogStore, commitIndex uint64) (uint64, hraft.Configuration, error) {
	first, err := logs.FirstIndex()
	if err != nil {
		return 0, hraft.Configuration{}, fmt.Errorf("read first log index: %w", err)
	}
	if first == 0 || first > commitIndex {
		return 0, hraft.Configuration{}, fmt.Errorf("no retained log entry at or below commit index %d", commitIndex)
	}

	var entry hraft.Log
	for idx, scanned := commitIndex, 0; idx >= first; idx-- {
		if scanned >= committedConfigScanLimit {
			return 0, hraft.Configuration{}, fmt.Errorf("no configuration entry within %d entries below commit index %d (compacted or truncated)", committedConfigScanLimit, commitIndex)
		}
		scanned++
		if err := logs.GetLog(idx, &entry); err != nil {
			return 0, hraft.Configuration{}, fmt.Errorf("read log %d: %w", idx, err)
		}
		if entry.Type == hraft.LogConfiguration {
			return idx, hraft.DecodeConfiguration(entry.Data), nil
		}
		if idx == 0 {
			break
		}
	}
	return 0, hraft.Configuration{}, fmt.Errorf("no configuration entry in retained logs up to commit index %d", commitIndex)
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
