package domain

import "time"

// RaftStatus is the authenticated, non-sensitive operational snapshot of the
// Raft node. It must never contain private keys, PEM/certificate bodies, sealed
// key material, bootstrap tokens, or Secret contents.
type RaftStatus struct {
	NodeID            string
	ClusterID         string
	Generation        uint64
	Ready             bool
	Members           []RaftMemberStatus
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

// RaftMemberStatus is one committed Raft configuration member.
type RaftMemberStatus struct {
	ID       string
	Address  string
	Suffrage string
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
