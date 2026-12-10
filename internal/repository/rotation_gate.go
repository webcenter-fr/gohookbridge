package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/disaster37/go-raft/keyring"
)

// RotationGatePhase is the durable operator approval phase that withholds
// in-band keyring transitions during a managed dual-trust CA migration.
//
// The phase is an additional gate on top of the upstream installation gate: it
// can only withhold a transition that the installation gate would have allowed,
// never allow one the installation gate refuses.
type RotationGatePhase string

const (
	// RotationGateOff installs no wrapper and keeps the historical automatic
	// rotation behavior.
	RotationGateOff RotationGatePhase = "off"
	// RotationGateStaged holds at STAGED: no activation and no prune.
	RotationGateStaged RotationGatePhase = "staged"
	// RotationGateActiveDual allows activation but holds before prune.
	RotationGateActiveDual RotationGatePhase = "active-dual"
	// RotationGatePrune allows activation and prune.
	RotationGatePrune RotationGatePhase = "prune"
)

// String returns the flag value of the phase.
func (p RotationGatePhase) String() string { return string(p) }

// ParseRotationGatePhase parses the operator-visible phase value. Empty and
// unknown values are rejected so a typo fails startup instead of silently
// allowing an irreversible transition.
func ParseRotationGatePhase(raw string) (RotationGatePhase, error) {
	switch RotationGatePhase(raw) {
	case RotationGateOff, RotationGateStaged, RotationGateActiveDual, RotationGatePrune:
		return RotationGatePhase(raw), nil
	default:
		return "", fmt.Errorf("invalid --raft-tls-keyring-rotation-gate %q: expected %q, %q, %q or %q",
			raw, RotationGateOff, RotationGateStaged, RotationGateActiveDual, RotationGatePrune)
	}
}

// operatorPhaseGate wraps the upstream installation gate. It answers false for
// a transition the operator phase withholds without consulting the delegate;
// otherwise it returns the delegate's exact result. The wrapper therefore
// implements an AND: allowed = phaseAllows(phase) && installationGateAllows.
type operatorPhaseGate struct {
	phase    RotationGatePhase
	delegate keyring.TransitionGate
}

// NewOperatorPhaseGate builds the wrapping gate for a non-off phase. The
// delegate is the exact upstream installation gate, including its original
// arguments; it is never replaced. A nil delegate is a wiring error and must
// fail startup rather than fall back to a permissive gate.
func NewOperatorPhaseGate(phase RotationGatePhase, delegate keyring.TransitionGate) (keyring.TransitionGate, error) {
	parsed, err := ParseRotationGatePhase(string(phase))
	if err != nil {
		return nil, err
	}
	if parsed == RotationGateOff {
		return nil, errors.New("rotation gate phase \"off\" installs no wrapper and must not be constructed")
	}
	if delegate == nil {
		return nil, fmt.Errorf("rotation gate phase %q requires the upstream installation gate, got nil", parsed)
	}
	return &operatorPhaseGate{phase: parsed, delegate: delegate}, nil
}

// KeyringInstalled implements keyring.TransitionGate.
func (g *operatorPhaseGate) KeyringInstalled(ctx context.Context, kr *keyring.TLSKeyring, digest string) (bool, error) {
	if g == nil || g.delegate == nil {
		return false, errors.New("rotation gate: upstream installation gate is not configured")
	}
	if kr == nil {
		return false, errors.New("rotation gate: nil keyring")
	}
	if !g.phaseAllows(kr.Phase()) {
		return false, nil
	}
	allowed, err := g.delegate.KeyringInstalled(ctx, kr, digest)
	if err != nil {
		return false, err
	}
	return allowed, nil
}

// phaseAllows reports whether the operator phase permits the transition that
// the rotator is about to perform in the keyring's current phase.
//
//   - staged:      deny STAGED activation and ACTIVE_DUAL prune;
//   - active-dual: allow STAGED activation, deny ACTIVE_DUAL prune;
//   - prune:       allow both.
//
// Any other phase or keyring phase is denied (fail closed).
func (g *operatorPhaseGate) phaseAllows(phase keyring.RotationPhase) bool {
	switch g.phase {
	case RotationGateStaged:
		return false
	case RotationGateActiveDual:
		return phase == keyring.PhaseStaged
	case RotationGatePrune:
		return phase == keyring.PhaseStaged || phase == keyring.PhaseActiveDual
	case RotationGateOff:
		return false
	default:
		return false
	}
}

// rotationGateConfigurator returns the NodeOptions.ConfigureRotator decorator
// for a phase. It runs after the upstream production wiring, so the delegate is
// the upstream Node (the same installation gate used by activation and prune).
// It returns nil for off to leave the rotator untouched.
func rotationGateConfigurator(phase RotationGatePhase, configureErr *error) func(*keyring.RotatorConfig) {
	if phase == RotationGateOff {
		return nil
	}
	return func(cfg *keyring.RotatorConfig) {
		wrapped, err := NewOperatorPhaseGate(phase, cfg.Gate)
		if err != nil {
			*configureErr = err
			return
		}
		cfg.Gate = wrapped
	}
}
