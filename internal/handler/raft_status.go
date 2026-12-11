package handler

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/webcenter-fr/gohookbridge/internal/domain"
	"github.com/webcenter-fr/gohookbridge/internal/service"
)

// RaftStatusProvider supplies the authenticated operational Raft snapshot. The
// handler package deliberately depends on this narrow interface instead of
// importing internal/repository (clean-architecture boundary).
type RaftStatusProvider interface {
	RaftStatus(context.Context) (domain.RaftStatus, error)
}

// RaftStatusResponse mirrors the allowlisted domain snapshot with explicit
// lower-snake JSON tags. Every field is non-sensitive by construction.
type RaftStatusResponse struct {
	NodeID            string             `json:"node_id"`
	ClusterID         string             `json:"cluster_id"`
	Generation        uint64             `json:"generation"`
	Ready             bool               `json:"ready"`
	Members           []RaftMemberStatus `json:"members"`
	LastIndex         uint64             `json:"last_index"`
	LatestConfig      RaftConfigStatus   `json:"latest_config"`
	CommittedConfig   RaftConfigStatus   `json:"committed_config"`
	DesiredReplicas   int                `json:"desired_replicas"`
	DesiredGeneration int64              `json:"desired_generation"`
	LastDesiredReadAt string             `json:"last_desired_read_at,omitempty"`
	DesiredReadError  string             `json:"desired_read_error,omitempty"`
	LeaderID          string             `json:"leader_id,omitempty"`
	LeaderAddress     string             `json:"leader_address,omitempty"`
	Term              uint64             `json:"term"`
	AppliedIndex      uint64             `json:"applied_index"`
	CommittedIndex    uint64             `json:"committed_index"`
	Keyring           RaftKeyringStatus  `json:"keyring"`
	Drain             RaftDrainStatus    `json:"drain"`
}

// RaftConfigStatus distinguishes hashicorp/raft's possibly-uncommitted latest
// configuration from the committed configuration reconstructed from the local
// log store. SelfPresent is the field that decides whether an exiting node
// observed its own removal in a committed view.
type RaftConfigStatus struct {
	Available   bool               `json:"available"`
	Source      string             `json:"source,omitempty"`
	Index       uint64             `json:"index"`
	SelfPresent bool               `json:"self_present"`
	Members     []RaftMemberStatus `json:"members"`
	Error       string             `json:"error,omitempty"`
}

// RaftMemberStatus is one committed Raft member.
type RaftMemberStatus struct {
	ID       string `json:"id"`
	Address  string `json:"address"`
	Suffrage string `json:"suffrage"`
}

// RaftKeyringStatus exposes keyring metadata without key material.
type RaftKeyringStatus struct {
	Enabled           bool   `json:"enabled"`
	Term              uint64 `json:"term"`
	AppliedIndex      uint64 `json:"applied_index"`
	Digest            string `json:"digest,omitempty"`
	ActiveKeyID       string `json:"active_key_id,omitempty"`
	PresentationKeyID string `json:"presentation_key_id,omitempty"`
	Phase             string `json:"phase,omitempty"`
	KeyCount          int    `json:"key_count"`
	InstallError      string `json:"install_error,omitempty"`
	RecoveryReadError string `json:"recovery_read_error,omitempty"`
}

// RaftDrainStatus is observation-only drain state.
type RaftDrainStatus struct {
	Draining         bool   `json:"draining"`
	Mode             string `json:"mode,omitempty"`
	LastError        string `json:"last_error,omitempty"`
	Removed          bool   `json:"removed"`
	TombstonePresent bool   `json:"tombstone_present"`
}

// RegisterRaftStatusHandlers mounts the authenticated Raft status endpoint. It
// must only be registered on the internal router.
func RegisterRaftStatusHandlers(r chi.Router, svc *service.Service, provider RaftStatusProvider) {
	if r == nil || provider == nil {
		return
	}
	r.With(RequirePermission(svc, domain.PermGlobalRead)).Get("/raft/status", func(w http.ResponseWriter, req *http.Request) {
		ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
		defer cancel()
		status, err := provider.RaftStatus(ctx)
		if err != nil {
			// Operational error only: never format Secret or key material.
			writeError(w, http.StatusServiceUnavailable, "raft status unavailable")
			return
		}
		writeJSON(w, http.StatusOK, toRaftStatusResponse(status))
	})
}

func toRaftStatusResponse(status domain.RaftStatus) RaftStatusResponse {
	resp := RaftStatusResponse{
		NodeID:            status.NodeID,
		ClusterID:         status.ClusterID,
		Generation:        status.Generation,
		Ready:             status.Ready,
		Members:           make([]RaftMemberStatus, 0, len(status.Members)),
		LastIndex:         status.LastIndex,
		LatestConfig:      toRaftConfigStatus(status.Latest),
		CommittedConfig:   toRaftConfigStatus(status.Committed),
		DesiredReplicas:   status.DesiredReplicas,
		DesiredGeneration: status.DesiredGeneration,
		DesiredReadError:  status.DesiredReadError,
		LeaderID:          status.LeaderID,
		LeaderAddress:     status.LeaderAddress,
		Term:              status.Term,
		AppliedIndex:      status.AppliedIndex,
		CommittedIndex:    status.CommittedIndex,
		Keyring: RaftKeyringStatus{
			Enabled:           status.Keyring.Enabled,
			Term:              status.Keyring.Term,
			AppliedIndex:      status.Keyring.AppliedIndex,
			Digest:            status.Keyring.Digest,
			ActiveKeyID:       status.Keyring.ActiveKeyID,
			PresentationKeyID: status.Keyring.PresentationKeyID,
			Phase:             status.Keyring.Phase,
			KeyCount:          status.Keyring.KeyCount,
			InstallError:      status.Keyring.InstallError,
			RecoveryReadError: status.Keyring.RecoveryReadError,
		},
		Drain: RaftDrainStatus{
			Draining:         status.Drain.Draining,
			Mode:             status.Drain.Mode,
			LastError:        status.Drain.LastError,
			Removed:          status.Drain.Removed,
			TombstonePresent: status.Drain.TombstonePresent,
		},
	}
	if !status.LastDesiredReadAt.IsZero() {
		resp.LastDesiredReadAt = status.LastDesiredReadAt.UTC().Format(time.RFC3339)
	}
	for _, member := range status.Members {
		resp.Members = append(resp.Members, RaftMemberStatus{
			ID:       member.ID,
			Address:  member.Address,
			Suffrage: member.Suffrage,
		})
	}
	return resp
}

func toRaftConfigStatus(view domain.RaftConfigView) RaftConfigStatus {
	members := make([]RaftMemberStatus, 0, len(view.Members))
	for _, member := range view.Members {
		members = append(members, RaftMemberStatus{
			ID:       member.ID,
			Address:  member.Address,
			Suffrage: member.Suffrage,
		})
	}
	return RaftConfigStatus{
		Available:   view.Available,
		Source:      view.Source,
		Index:       view.Index,
		SelfPresent: view.SelfPresent,
		Members:     members,
		Error:       view.Error,
	}
}
