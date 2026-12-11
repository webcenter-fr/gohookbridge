package server

import (
	"fmt"
	"time"

	goraft "github.com/disaster37/go-raft"
	"github.com/disaster37/go-raft/config"
	"github.com/disaster37/go-raft/discovery"
	raftk8s "github.com/disaster37/go-raft/k8s"
	"github.com/webcenter-fr/gohookbridge/internal/repository"
)

const (
	// minTerminationGracePeriod is the smallest accepted total pod grace.
	minTerminationGracePeriod = 15 * time.Second
	// shutdownCleanupReserve is held back from the grace period for HTTP and
	// process cleanup so drain can never consume the whole kubelet deadline.
	shutdownCleanupReserve = 10 * time.Second
)

// parsePKIMode rejects anything other than the empty compatibility value (which
// preserves SharedCA for existing installs) or one of the two supported modes.
func parsePKIMode(raw string) (config.PKIMode, error) {
	switch config.PKIMode(raw) {
	case "", config.PKIModeSharedCA, config.PKIModeSelfSigned:
		return config.PKIMode(raw), nil
	default:
		return "", fmt.Errorf("invalid --raft-tls-pki-mode %q: expected %q or %q", raw, config.PKIModeSharedCA, config.PKIModeSelfSigned)
	}
}

// validateRaftTimings validates the lifecycle durations before any default can
// mask a misconfiguration. The application grace period must equal the kubelet
// grace and cover at least 5 seconds of drain plus 10 seconds of cleanup; a
// non-zero preStop wait must leave the single supported H4 split intact.
func validateRaftTimings(grace, preStopWait, desiredPeerReapAfter, leafValidity, safetyMargin, caValidity, rotationPeriod, rotationCheck, reloadPoll time.Duration) error {
	if grace < minTerminationGracePeriod {
		return fmt.Errorf("--raft-termination-grace-period must be at least %s, got %s", minTerminationGracePeriod, grace)
	}
	if _, err := drainBudget(grace, preStopWait); err != nil {
		return err
	}
	if desiredPeerReapAfter < 0 {
		return fmt.Errorf("--raft-desired-peer-reap-after must be >= 0, got %s", desiredPeerReapAfter)
	}
	if desiredPeerReapAfter > 0 && desiredPeerReapAfter < 2*grace {
		return fmt.Errorf("--raft-desired-peer-reap-after must be at least 2x --raft-termination-grace-period (%s), got %s", 2*grace, desiredPeerReapAfter)
	}
	if caValidity <= 0 {
		return fmt.Errorf("--raft-tls-ca-validity must be positive, got %s", caValidity)
	}
	if safetyMargin <= 0 {
		return fmt.Errorf("--raft-tls-safety-margin must be positive, got %s", safetyMargin)
	}
	if leafValidity > 0 && safetyMargin >= leafValidity {
		return fmt.Errorf("--raft-tls-safety-margin (%s) must be shorter than --raft-tls-validity (%s)", safetyMargin, leafValidity)
	}
	if rotationPeriod <= 0 {
		return fmt.Errorf("--raft-tls-rotation-period must be positive, got %s", rotationPeriod)
	}
	if rotationCheck <= 0 {
		return fmt.Errorf("--raft-tls-rotation-check-interval must be positive, got %s", rotationCheck)
	}
	if rotationCheck > rotationPeriod {
		return fmt.Errorf("--raft-tls-rotation-check-interval (%s) must not exceed --raft-tls-rotation-period (%s)", rotationCheck, rotationPeriod)
	}
	if reloadPoll <= 0 {
		return fmt.Errorf("--raft-tls-reload-poll-interval must be positive, got %s", reloadPoll)
	}
	return nil
}

// observedDesiredPeers avoids storing a typed-nil *ObservedDesiredPeers in the
// DesiredPeerSource interface (which would be non-nil and defeat validation).
func observedDesiredPeers(observed *repository.ObservedDesiredPeers) discovery.DesiredPeerSource {
	if observed == nil {
		return nil
	}
	return observed
}

// generationFencerInterface avoids storing a typed-nil *GenerationStore in the
// GenerationFencer interface (which would be non-nil and fail closed on every
// local deployment).
func generationFencerInterface(store *raftk8s.GenerationStore) goraft.GenerationFencer {
	if store == nil {
		return nil
	}
	return store
}

// replicaAuthorizerInterface avoids storing a typed-nil reader in the
// ReplicaCountAuthorizer interface.
func replicaAuthorizerInterface(reader *raftk8s.StatefulSetReplicaReader) goraft.ReplicaCountAuthorizer {
	if reader == nil {
		return nil
	}
	return reader
}
