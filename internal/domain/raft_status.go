package domain

import "time"

// RaftStatus is the authenticated, non-sensitive operational snapshot of the
// Raft node. It must never contain private keys, PEM/certificate bodies, sealed
// key material, bootstrap tokens, or Secret contents.
type RaftStatus struct {
	NodeID     string
	ClusterID  string
	Generation uint64
	Ready      bool
	// Members mirrors Latest.Members for existing consumers.
	Members           []RaftMemberStatus
	LastIndex         uint64
	Latest            RaftConfigView
	Committed         RaftConfigView
	DesiredReplicas   int
	DesiredGeneration int64
	LastDesiredReadAt time.Time
	DesiredReadError  string
	LeaderID          string
	LeaderAddress     string
	Term              uint64
	AppliedIndex      uint64
	CommittedIndex    uint64
	Keyring           RaftKeyringStatus
	Drain             RaftDrainStatus
}

// RaftMemberStatus is one Raft server as reported by a configuration view.
type RaftMemberStatus struct {
	ID       string
	Address  string
	Suffrage string
}

// RaftConfigView distinguishes the two configuration views that decide whether
// a draining node may exit: "latest" is hashicorp/raft's GetConfiguration(),
// which is explicitly documented as possibly uncommitted, and "committed" is
// reconstructed from the local log store at or below commit_index. Available
// is false when no committed configuration can be reconstructed (for example
// when the entry was compacted into a snapshot); SelfPresent is only
// meaningful for the view that produced it.
type RaftConfigView struct {
	Available   bool
	Source      string
	Index       uint64
	SelfPresent bool
	Members     []RaftMemberStatus
	Error       string
}

// RaftKeyringStatus exposes only keyring metadata (IDs, phase, digest), never
// key or certificate material.
type RaftKeyringStatus struct {
	Enabled           bool
	Term              uint64
	AppliedIndex      uint64
	Digest            string
	ActiveKeyID       string
	PresentationKeyID string
	Phase             string
	KeyCount          int
	InstallError      string
	RecoveryReadError string
}

// RaftDrainStatus exposes durable observation-only drain state.
type RaftDrainStatus struct {
	Draining         bool
	Mode             string
	LastError        string
	Removed          bool
	TombstonePresent bool
}
