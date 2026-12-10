package integration_test

import (
	"fmt"
	"sort"
	"strings"
	"testing"
)

// raftKeyringStatus mirrors the authenticated keyring metadata returned by
// GET /api/raft/status. It intentionally contains no key or certificate
// material.
type raftKeyringStatus struct {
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

// dualTrustPhase is the read-only verifier's expected live phase. It never
// changes cluster state; it only selects the assertions.
type dualTrustPhase string

const (
	// dualTrustReport prints the observed state and runs the identity matrix
	// without asserting a phase.
	dualTrustReport dualTrustPhase = "report"
	// dualTrustStaged expects STAGED with two keys and legacy-leaf acceptance.
	dualTrustStaged dualTrustPhase = "staged"
	// dualTrustActiveDual expects ACTIVE_DUAL with two keys and legacy-leaf
	// acceptance.
	dualTrustActiveDual dualTrustPhase = "active-dual"
	// dualTrustPostPrune expects a settled single key and legacy-leaf rejection.
	dualTrustPostPrune dualTrustPhase = "post-prune"
)

func parseDualTrustPhase(raw string) (dualTrustPhase, error) {
	switch strings.TrimSpace(raw) {
	case "", string(dualTrustReport):
		return dualTrustReport, nil
	case string(dualTrustStaged):
		return dualTrustStaged, nil
	case string(dualTrustActiveDual):
		return dualTrustActiveDual, nil
	case string(dualTrustPostPrune):
		return dualTrustPostPrune, nil
	default:
		return "", fmt.Errorf("invalid RAFT_DUAL_TRUST_PHASE %q: expected report, staged, active-dual or post-prune", raw)
	}
}

// dualTrustExpectation is the assertion set for one phase.
type dualTrustExpectation struct {
	phase                string // keyring phase; empty means report-only
	keyCount             int
	presentationIsActive bool
	requireLegacy        bool
	legacyAccepted       bool
}

func expectationFor(phase dualTrustPhase) dualTrustExpectation {
	switch phase {
	case dualTrustStaged:
		return dualTrustExpectation{phase: "staged", keyCount: 2, requireLegacy: true, legacyAccepted: true}
	case dualTrustActiveDual:
		return dualTrustExpectation{phase: "active-dual", keyCount: 2, presentationIsActive: true, requireLegacy: true, legacyAccepted: true}
	case dualTrustPostPrune:
		return dualTrustExpectation{phase: "stable", keyCount: 1, presentationIsActive: true, requireLegacy: true, legacyAccepted: false}
	case dualTrustReport:
		return dualTrustExpectation{}
	default:
		return dualTrustExpectation{}
	}
}

// nodeKeyringView pairs one node's identity with its keyring metadata.
type nodeKeyringView struct {
	nodeID  string
	keyring raftKeyringStatus
}

// checkKeyringConvergence reports the first difference across nodes. Every
// configured voter must report the same committed tuple; a mixed tuple is a
// migration stop condition.
func checkKeyringConvergence(views []nodeKeyringView) error {
	if len(views) == 0 {
		return fmt.Errorf("no keyring views to compare")
	}
	ordered := append([]nodeKeyringView(nil), views...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].nodeID < ordered[j].nodeID })
	base := ordered[0]
	if base.keyring.Digest == "" {
		return fmt.Errorf("node %s reports an empty keyring digest", base.nodeID)
	}
	for _, view := range ordered[1:] {
		switch {
		case view.keyring.Term != base.keyring.Term:
			return fmt.Errorf("keyring term diverged: %s=%d %s=%d", base.nodeID, base.keyring.Term, view.nodeID, view.keyring.Term)
		case view.keyring.AppliedIndex != base.keyring.AppliedIndex:
			return fmt.Errorf("keyring applied index diverged: %s=%d %s=%d", base.nodeID, base.keyring.AppliedIndex, view.nodeID, view.keyring.AppliedIndex)
		case view.keyring.Digest != base.keyring.Digest:
			return fmt.Errorf("keyring digest diverged: %s=%s %s=%s", base.nodeID, base.keyring.Digest, view.nodeID, view.keyring.Digest)
		case view.keyring.Phase != base.keyring.Phase:
			return fmt.Errorf("keyring phase diverged: %s=%q %s=%q", base.nodeID, base.keyring.Phase, view.nodeID, view.keyring.Phase)
		case view.keyring.KeyCount != base.keyring.KeyCount:
			return fmt.Errorf("keyring key count diverged: %s=%d %s=%d", base.nodeID, base.keyring.KeyCount, view.nodeID, view.keyring.KeyCount)
		case view.keyring.ActiveKeyID != base.keyring.ActiveKeyID:
			return fmt.Errorf("active key id diverged: %s=%s %s=%s", base.nodeID, base.keyring.ActiveKeyID, view.nodeID, view.keyring.ActiveKeyID)
		case view.keyring.PresentationKeyID != base.keyring.PresentationKeyID:
			return fmt.Errorf("presentation key id diverged: %s=%s %s=%s", base.nodeID, base.keyring.PresentationKeyID, view.nodeID, view.keyring.PresentationKeyID)
		case view.keyring.InstallError != "" || view.keyring.RecoveryReadError != "":
			return fmt.Errorf("node %s reports keyring errors: install=%q recovery=%q", view.nodeID, view.keyring.InstallError, view.keyring.RecoveryReadError)
		}
	}
	if base.keyring.InstallError != "" || base.keyring.RecoveryReadError != "" {
		return fmt.Errorf("node %s reports keyring errors: install=%q recovery=%q", base.nodeID, base.keyring.InstallError, base.keyring.RecoveryReadError)
	}
	return nil
}

// checkKeyringExpectation validates one node against the selected phase.
func checkKeyringExpectation(nodeID string, keyring raftKeyringStatus, expected dualTrustExpectation) error {
	if !keyring.Enabled {
		return fmt.Errorf("node %s has no managed keyring; the phase verifier requires managed TLS", nodeID)
	}
	if expected.phase == "" {
		return nil
	}
	if keyring.Phase != expected.phase {
		return fmt.Errorf("node %s keyring phase=%q, expected %q", nodeID, keyring.Phase, expected.phase)
	}
	if keyring.KeyCount != expected.keyCount {
		return fmt.Errorf("node %s keyring key_count=%d, expected %d", nodeID, keyring.KeyCount, expected.keyCount)
	}
	if keyring.ActiveKeyID == "" || keyring.PresentationKeyID == "" {
		return fmt.Errorf("node %s must report both active and presentation key ids", nodeID)
	}
	if expected.presentationIsActive && keyring.PresentationKeyID != keyring.ActiveKeyID {
		return fmt.Errorf("node %s presentation key %q must equal active key %q", nodeID, keyring.PresentationKeyID, keyring.ActiveKeyID)
	}
	if expected.phase == "staged" && keyring.PresentationKeyID == keyring.ActiveKeyID {
		return fmt.Errorf("node %s STAGED must present the pending key, not the active key", nodeID)
	}
	if keyring.InstallError != "" || keyring.RecoveryReadError != "" {
		return fmt.Errorf("node %s keyring errors: install=%q recovery=%q", nodeID, keyring.InstallError, keyring.RecoveryReadError)
	}
	return nil
}

func TestParseDualTrustPhase(t *testing.T) {
	for raw, want := range map[string]dualTrustPhase{
		"":            dualTrustReport,
		"report":      dualTrustReport,
		"staged":      dualTrustStaged,
		"active-dual": dualTrustActiveDual,
		"post-prune":  dualTrustPostPrune,
	} {
		got, err := parseDualTrustPhase(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if got != want {
			t.Fatalf("parse %q = %q, want %q", raw, got, want)
		}
	}
	for _, raw := range []string{"stable", "prune", "STAGED"} {
		if _, err := parseDualTrustPhase(raw); err == nil {
			t.Fatalf("parse %q must fail", raw)
		}
	}
}

func TestCheckKeyringExpectation(t *testing.T) {
	staged := raftKeyringStatus{Enabled: true, Phase: "staged", KeyCount: 2, ActiveKeyID: "legacy", PresentationKeyID: "new", Digest: "d"}
	if err := checkKeyringExpectation("n0", staged, expectationFor(dualTrustStaged)); err != nil {
		t.Fatalf("valid STAGED rejected: %v", err)
	}
	if err := checkKeyringExpectation("n0", staged, expectationFor(dualTrustActiveDual)); err == nil {
		t.Fatal("STAGED must fail the ACTIVE_DUAL expectation")
	}
	active := raftKeyringStatus{Enabled: true, Phase: "active-dual", KeyCount: 2, ActiveKeyID: "new", PresentationKeyID: "new", Digest: "d"}
	if err := checkKeyringExpectation("n0", active, expectationFor(dualTrustActiveDual)); err != nil {
		t.Fatalf("valid ACTIVE_DUAL rejected: %v", err)
	}
	if err := checkKeyringExpectation("n0", active, expectationFor(dualTrustPostPrune)); err == nil {
		t.Fatal("ACTIVE_DUAL must fail the post-prune expectation")
	}
	settled := raftKeyringStatus{Enabled: true, Phase: "stable", KeyCount: 1, ActiveKeyID: "new", PresentationKeyID: "new", Digest: "d"}
	if err := checkKeyringExpectation("n0", settled, expectationFor(dualTrustPostPrune)); err != nil {
		t.Fatalf("valid post-prune state rejected: %v", err)
	}
	if err := checkKeyringExpectation("n0", raftKeyringStatus{}, expectationFor(dualTrustReport)); err == nil {
		t.Fatal("a missing managed keyring must fail")
	}
}

func TestCheckKeyringConvergence(t *testing.T) {
	base := nodeKeyringView{nodeID: "n0", keyring: raftKeyringStatus{
		Enabled: true, Term: 2, AppliedIndex: 10, Digest: "d", Phase: "staged",
		ActiveKeyID: "legacy", PresentationKeyID: "new", KeyCount: 2,
	}}
	same := nodeKeyringView{nodeID: "n1", keyring: base.keyring}
	if err := checkKeyringConvergence([]nodeKeyringView{base, same}); err != nil {
		t.Fatalf("identical tuples rejected: %v", err)
	}
	diverged := same
	diverged.keyring.Digest = "other"
	if err := checkKeyringConvergence([]nodeKeyringView{base, diverged}); err == nil {
		t.Fatal("digest divergence must fail")
	}
	empty := nodeKeyringView{nodeID: "n2"}
	if err := checkKeyringConvergence([]nodeKeyringView{empty, empty}); err == nil {
		t.Fatal("an empty digest must fail")
	}
}
