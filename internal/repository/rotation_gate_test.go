package repository

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/disaster37/go-raft/keyring"
	"github.com/disaster37/go-raft/storage"
	"github.com/disaster37/go-raft/testutil"
	"gotest.tools/v3/assert"
)

// recordingGate is a fake installation gate that records the exact arguments it
// received and returns a configurable result.
type recordingGate struct {
	allow  bool
	err    error
	calls  int
	kr     *keyring.TLSKeyring
	digest string
}

func (g *recordingGate) KeyringInstalled(_ context.Context, kr *keyring.TLSKeyring, digest string) (bool, error) {
	g.calls++
	g.kr = kr
	g.digest = digest
	return g.allow, g.err
}

// phaseKeyring builds the minimal keyring whose Phase() is the requested one.
// Activation/prune decisions depend only on the active/pending indexes.
func phaseKeyring(t *testing.T, phase keyring.RotationPhase) *keyring.TLSKeyring {
	t.Helper()
	oldKey := &keyring.TLSKey{ID: "old-key", AppliedIndex: 1}
	newKey := &keyring.TLSKey{ID: "new-key", AppliedIndex: 2}
	switch phase {
	case keyring.PhaseStaged:
		return &keyring.TLSKeyring{Keys: []*keyring.TLSKey{oldKey, newKey}, ActiveKeyID: oldKey.ID, Term: 1}
	case keyring.PhaseActiveDual:
		return &keyring.TLSKeyring{Keys: []*keyring.TLSKey{oldKey, newKey}, ActiveKeyID: newKey.ID, Term: 2}
	case keyring.PhaseStable:
		return &keyring.TLSKeyring{Keys: []*keyring.TLSKey{newKey}, ActiveKeyID: newKey.ID, Term: 3}
	default:
		t.Fatalf("unsupported test phase %q", phase)
		return nil
	}
}

func TestParseRotationGatePhase(t *testing.T) {
	for _, value := range []string{"off", "staged", "active-dual", "prune"} {
		parsed, err := ParseRotationGatePhase(value)
		assert.NilError(t, err)
		assert.Equal(t, string(parsed), value)
	}
	for _, value := range []string{"", "Staged", "active_dual", "stable", "pruned"} {
		_, err := ParseRotationGatePhase(value)
		assert.ErrorContains(t, err, "invalid --raft-tls-keyring-rotation-gate")
	}
}

func TestOperatorPhaseGateWithholdsTransitions(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name      string
		gate      RotationGatePhase
		phase     keyring.RotationPhase
		want      bool
		wantDeleg bool
	}{
		{name: "staged withholds activation", gate: RotationGateStaged, phase: keyring.PhaseStaged, want: false},
		{name: "staged withholds prune", gate: RotationGateStaged, phase: keyring.PhaseActiveDual, want: false},
		{name: "active-dual delegates activation", gate: RotationGateActiveDual, phase: keyring.PhaseStaged, want: true, wantDeleg: true},
		{name: "active-dual withholds prune", gate: RotationGateActiveDual, phase: keyring.PhaseActiveDual, want: false},
		{name: "prune delegates activation", gate: RotationGatePrune, phase: keyring.PhaseStaged, want: true, wantDeleg: true},
		{name: "prune delegates prune", gate: RotationGatePrune, phase: keyring.PhaseActiveDual, want: true, wantDeleg: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delegate := &recordingGate{allow: true}
			gate, err := NewOperatorPhaseGate(tc.gate, delegate)
			assert.NilError(t, err)

			kr := phaseKeyring(t, tc.phase)
			allowed, err := gate.KeyringInstalled(ctx, kr, "digest-1")
			assert.NilError(t, err)
			assert.Equal(t, allowed, tc.want)
			if tc.wantDeleg {
				assert.Equal(t, delegate.calls, 1)
				assert.Equal(t, delegate.kr, kr, "delegation must pass the exact keyring")
				assert.Equal(t, delegate.digest, "digest-1", "delegation must pass the exact digest")
			} else {
				assert.Equal(t, delegate.calls, 0, "a withheld phase must not consult or bypass the installation gate")
			}
		})
	}
}

func TestOperatorPhaseGateCannotBypassInstallationGate(t *testing.T) {
	ctx := context.Background()
	kr := phaseKeyring(t, keyring.PhaseActiveDual)

	t.Run("delegate denial is final", func(t *testing.T) {
		delegate := &recordingGate{allow: false}
		gate, err := NewOperatorPhaseGate(RotationGatePrune, delegate)
		assert.NilError(t, err)
		allowed, err := gate.KeyringInstalled(ctx, kr, "d")
		assert.NilError(t, err)
		assert.Assert(t, !allowed, "the most permissive phase still requires the installation gate")
		assert.Equal(t, delegate.calls, 1)
	})

	t.Run("delegate error is propagated", func(t *testing.T) {
		delegate := &recordingGate{allow: true, err: errors.New("missing echo")}
		gate, err := NewOperatorPhaseGate(RotationGatePrune, delegate)
		assert.NilError(t, err)
		allowed, err := gate.KeyringInstalled(ctx, kr, "d")
		assert.Assert(t, !allowed)
		assert.ErrorContains(t, err, "missing echo")
	})
}

func TestOperatorPhaseGateConfiguration(t *testing.T) {
	t.Run("off installs no wrapper", func(t *testing.T) {
		var configureErr error
		configure := rotationGateConfigurator(RotationGateOff, &configureErr)
		assert.Assert(t, configure == nil, "off must leave NodeOptions.ConfigureRotator nil")
		assert.NilError(t, configureErr)
	})

	t.Run("non-off wraps the delegate", func(t *testing.T) {
		var configureErr error
		configure := rotationGateConfigurator(RotationGateStaged, &configureErr)
		assert.Assert(t, configure != nil)
		delegate := &recordingGate{allow: true}
		cfg := &keyring.RotatorConfig{Gate: delegate}
		configure(cfg)
		assert.NilError(t, configureErr)
		assert.Assert(t, cfg.Gate != nil)
		assert.Assert(t, cfg.Gate != keyring.TransitionGate(delegate), "the upstream gate must be wrapped, not replaced")
		allowed, err := cfg.Gate.KeyringInstalled(context.Background(), phaseKeyring(t, keyring.PhaseStaged), "d")
		assert.NilError(t, err)
		assert.Assert(t, !allowed)
		assert.Equal(t, delegate.calls, 0)
	})

	t.Run("nil delegate fails startup", func(t *testing.T) {
		var configureErr error
		configure := rotationGateConfigurator(RotationGatePrune, &configureErr)
		configure(&keyring.RotatorConfig{})
		assert.ErrorContains(t, configureErr, "requires the upstream installation gate")

		_, err := NewOperatorPhaseGate(RotationGatePrune, nil)
		assert.ErrorContains(t, err, "requires the upstream installation gate")
	})

	t.Run("unknown phase fails startup", func(t *testing.T) {
		var configureErr error
		configure := rotationGateConfigurator(RotationGatePhase("bogus"), &configureErr)
		configure(&keyring.RotatorConfig{Gate: &recordingGate{allow: true}})
		assert.ErrorContains(t, configureErr, "invalid --raft-tls-keyring-rotation-gate")
	})
}

func TestNewRaftStoreRejectsInvalidRotationGate(t *testing.T) {
	t.Run("unknown phase", func(t *testing.T) {
		_, err := NewRaftStore(RaftConfig{
			Dir:                    t.TempDir(),
			NodeID:                 "gate-node",
			BindAddr:               "127.0.0.1:0",
			PerformanceMultiplier:  0.2,
			TLSEnabled:             true,
			TLSKeyringRotationGate: RotationGatePhase("bogus"),
		})
		assert.ErrorContains(t, err, "invalid --raft-tls-keyring-rotation-gate")
	})

	t.Run("manual TLS contradiction", func(t *testing.T) {
		_, err := NewRaftStore(RaftConfig{
			Dir:                    t.TempDir(),
			NodeID:                 "gate-node",
			BindAddr:               "127.0.0.1:0",
			PerformanceMultiplier:  0.2,
			TLSEnabled:             true,
			TLSCACertPath:          "/nonexistent/ca.crt",
			TLSCertPath:            "/nonexistent/tls.crt",
			TLSKeyPath:             "/nonexistent/tls.key",
			TLSKeyringRotationGate: RotationGateStaged,
		})
		assert.ErrorContains(t, err, "incompatible with manual TLS")
	})
}

func startRotationGateNode(t *testing.T, dir, addr string, ln net.Listener, gate RotationGatePhase, sealer storage.Sealer) *RaftStore {
	t.Helper()
	store, err := NewRaftStore(RaftConfig{
		Dir:                      dir,
		NodeID:                   "gate-node",
		BindAddr:                 addr,
		CustomListener:           ln,
		PerformanceMultiplier:    0.2,
		TLSEnabled:               true,
		AtRest:                   sealer,
		TLSKeyringRotationGate:   gate,
		TLSRotationPeriod:        100 * time.Millisecond,
		TLSRotationCheckInterval: 30 * time.Millisecond,
	})
	assert.NilError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	assert.NilError(t, store.WaitForLeader(ctx))
	return store
}

func waitKeyring(t *testing.T, store *RaftStore, match func(*keyring.TLSKeyring) bool) *keyring.TLSKeyring {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if kr := store.node.KeyringManager().CurrentKeyring(); kr != nil && match(kr) {
			return kr
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("keyring did not reach the expected state")
	return nil
}

func gateTestSealer(t *testing.T) storage.Sealer {
	t.Helper()
	sealer, err := storage.NewAESGCMKeeper("k1", map[string][]byte{"k1": randomKey(t)}, AtRestAAD)
	assert.NilError(t, err)
	return sealer
}

func TestRotationGateHoldsPhases(t *testing.T) {
	t.Run("staged withholds activation across restart", func(t *testing.T) {
		dir := t.TempDir()
		ln := testutil.FreeListener(t)
		addr := testutil.FreeAddrFromListener(t, ln)
		sealer := gateTestSealer(t)
		store := startRotationGateNode(t, dir, addr, ln, RotationGateStaged, sealer)
		t.Cleanup(func() { _ = store.Shutdown() })

		staged := waitKeyring(t, store, func(kr *keyring.TLSKeyring) bool {
			return kr.Phase() == keyring.PhaseStaged && kr.Term >= 2
		})
		stagedTerm := staged.Term

		time.Sleep(500 * time.Millisecond)
		held := store.node.KeyringManager().CurrentKeyring()
		assert.Equal(t, held.Phase(), keyring.PhaseStaged, "staged must hold before activation")
		assert.Equal(t, held.Term, stagedTerm, "no transition may commit while staged")
		assert.Equal(t, len(held.Keys), 2)

		assert.NilError(t, store.Shutdown())
		var listenConfig net.ListenConfig
		reln, err := listenConfig.Listen(context.Background(), "tcp", addr)
		assert.NilError(t, err)
		restarted := startRotationGateNode(t, dir, addr, reln, RotationGateStaged, sealer)
		t.Cleanup(func() { _ = restarted.Shutdown() })

		recovered := waitKeyring(t, restarted, func(kr *keyring.TLSKeyring) bool {
			return kr.Phase() == keyring.PhaseStaged && kr.Term == stagedTerm
		})
		assert.Equal(t, len(recovered.Keys), 2)
		time.Sleep(300 * time.Millisecond)
		assert.Equal(t, restarted.node.KeyringManager().CurrentKeyring().Phase(), keyring.PhaseStaged,
			"a restart must not drop the staged hold")
	})

	t.Run("active-dual withholds prune", func(t *testing.T) {
		ln := testutil.FreeListener(t)
		store := startRotationGateNode(t, t.TempDir(), testutil.FreeAddrFromListener(t, ln), ln, RotationGateActiveDual, gateTestSealer(t))
		t.Cleanup(func() { _ = store.Shutdown() })

		activated := waitKeyring(t, store, func(kr *keyring.TLSKeyring) bool {
			return kr.Phase() == keyring.PhaseActiveDual && len(kr.Keys) == 2
		})
		activeTerm := activated.Term

		time.Sleep(500 * time.Millisecond)
		held := store.node.KeyringManager().CurrentKeyring()
		assert.Equal(t, held.Phase(), keyring.PhaseActiveDual, "active-dual must hold before prune")
		assert.Equal(t, held.Term, activeTerm)
		assert.Equal(t, len(held.Keys), 2)
	})

	t.Run("prune allows the transition", func(t *testing.T) {
		ln := testutil.FreeListener(t)
		store := startRotationGateNode(t, t.TempDir(), testutil.FreeAddrFromListener(t, ln), ln, RotationGatePrune, gateTestSealer(t))
		t.Cleanup(func() { _ = store.Shutdown() })

		settled := waitKeyring(t, store, func(kr *keyring.TLSKeyring) bool {
			return kr.Phase() == keyring.PhaseStable && len(kr.Keys) == 1 && kr.Term >= 3
		})
		active := settled.GetActive()
		assert.Assert(t, active != nil)
		assert.Equal(t, settled.ActiveKeyID, active.ID)
	})

	t.Run("off keeps automatic rotation", func(t *testing.T) {
		ln := testutil.FreeListener(t)
		store := startRotationGateNode(t, t.TempDir(), testutil.FreeAddrFromListener(t, ln), ln, RotationGateOff, gateTestSealer(t))
		t.Cleanup(func() { _ = store.Shutdown() })

		waitKeyring(t, store, func(kr *keyring.TLSKeyring) bool {
			return kr.Phase() == keyring.PhaseStable && len(kr.Keys) == 1 && kr.Term >= 3
		})
	})
}
