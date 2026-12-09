package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	goraft "github.com/disaster37/go-raft"
	"github.com/disaster37/go-raft/config"
	"github.com/disaster37/go-raft/discovery"
	"github.com/disaster37/go-raft/keyring"
	"github.com/disaster37/go-raft/storage"
	"github.com/disaster37/go-raft/testutil"
	"gotest.tools/v3/assert"
	"k8s.io/client-go/kubernetes/fake"
)

type fakeGenerationFencer struct {
	generation uint64
	err        error
}

func (f *fakeGenerationFencer) ReadClusterGeneration(context.Context) (uint64, bool) {
	return f.generation, f.err == nil
}

func (f *fakeGenerationFencer) ReadClusterGenerationE(context.Context) (uint64, error) {
	return f.generation, f.err
}

func (f *fakeGenerationFencer) BumpClusterGeneration(context.Context) (uint64, error) {
	if f.err != nil {
		return 0, f.err
	}
	f.generation++
	return f.generation, nil
}

type testSealer struct{}

func (testSealer) Seal(plain []byte) (storage.EncryptedValue, error) {
	return storage.EncryptedValue{Ct: string(plain)}, nil
}

func (testSealer) Open(ev storage.EncryptedValue) ([]byte, error) {
	return []byte(ev.Ct), nil
}

func (testSealer) SealString(plain string) (string, error) { return plain, nil }

func (testSealer) OpenString(stored string) (string, error) { return stored, nil }

func validLifecycleConfig(t *testing.T) RaftConfig {
	t.Helper()
	peers := []discovery.Peer{{ID: "sts-0", Address: "sts-0.headless.ns.svc:6001"}}
	return RaftConfig{
		Dir:                    t.TempDir(),
		NodeID:                 "sts-0",
		BindAddr:               "127.0.0.1:6001",
		Replicas:               1,
		StatefulSetName:        "sts",
		HeadlessService:        "headless",
		Namespace:              "ns",
		TLSEnabled:             true,
		TLSCASecret:            "raft-ca",
		Clientset:              fake.NewSimpleClientset(),
		DesiredPeers:           NewObservedDesiredPeers(&fakeDesiredSource{peers: peers}),
		AtRest:                 testSealer{},
		GenerationFencer:       &fakeGenerationFencer{},
		TerminationGracePeriod: 60 * time.Second,
		CAValidity:             262800 * time.Hour,
	}
}

func TestNormalizeAndValidateRaftConfig(t *testing.T) {
	t.Run("zero replicas normalizes to one", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.Replicas = 0
		assert.NilError(t, normalizeAndValidateRaftConfig(&cfg))
		assert.Equal(t, cfg.Replicas, 1)
	})

	t.Run("negative replicas are rejected", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.Replicas = -1
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "must be >= 0")
	})

	t.Run("partial statefulset tuple is rejected", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.HeadlessService = ""
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "requires statefulset name, headless service, and namespace")
	})

	t.Run("static peers combined with statefulset discovery are rejected", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.Peers = []string{"node1=127.0.0.1:6001"}
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "ambiguous")
	})

	t.Run("statefulset lifecycle requires TLS", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.TLSEnabled = false
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "requires TLS")
	})

	t.Run("statefulset lifecycle requires a clientset", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.Clientset = nil
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "clientset")
	})

	t.Run("statefulset lifecycle requires a managed secret", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.TLSCASecret = ""
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "managed bootstrap Secret")
	})

	t.Run("statefulset lifecycle requires a live desired source", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.DesiredPeers = nil
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "desired peer source")
	})

	t.Run("statefulset lifecycle requires a shared sealer", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.AtRest = nil
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "shared at-rest sealer")
	})

	t.Run("statefulset lifecycle requires a generation store", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.GenerationFencer = nil
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "generation store")
	})

	t.Run("invalid PKI mode is rejected", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.PKIMode = config.PKIMode("bogus")
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "PKI mode")
	})

	t.Run("partial manual TLS paths are rejected", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.TLSCACertPath = "/tmp/ca.crt"
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "ca certificate, leaf certificate, and key")
	})

	t.Run("manual certificate mode cannot claim self-signed", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.PKIMode = config.PKIModeSelfSigned
		cfg.TLSCACertPath = "/tmp/ca.crt"
		cfg.TLSCertPath = "/tmp/tls.crt"
		cfg.TLSKeyPath = "/tmp/tls.key"
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "self-signed")
	})

	t.Run("termination grace below the minimum is rejected", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.TerminationGracePeriod = 5 * time.Second
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "at least 15s")
	})

	t.Run("desired peer reap threshold below twice the grace is rejected", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.DesiredPeerReapAfter = 119 * time.Second
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "at least 2x the termination grace period (2m0s)")
	})

	t.Run("desired peer reap threshold of zero derives the library default", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.DesiredPeerReapAfter = 0
		assert.NilError(t, normalizeAndValidateRaftConfig(&cfg))
	})

	t.Run("desired peer reap threshold at twice the grace is accepted", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.DesiredPeerReapAfter = 2 * cfg.TerminationGracePeriod
		assert.NilError(t, normalizeAndValidateRaftConfig(&cfg))
	})

	t.Run("negative desired peer reap threshold is rejected", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.DesiredPeerReapAfter = -time.Second
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "must be >= 0")
	})

	t.Run("unset grace uses the library 60s default for the reap minimum", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.TerminationGracePeriod = 0
		cfg.DesiredPeerReapAfter = 119 * time.Second
		assert.ErrorContains(t, normalizeAndValidateRaftConfig(&cfg), "at least 2x the termination grace period (2m0s)")
	})
}

func TestBuildManagedBootstrapProvider(t *testing.T) {
	t.Run("statefulset lifecycle builds one Secret provider", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		provider := buildManagedBootstrapProvider(&cfg, testSealer{}, config.PKIModeSelfSigned, false)
		assert.Assert(t, provider != nil)
		store, ok := provider.(keyring.Store)
		assert.Assert(t, ok, "the managed provider must implement keyring.Store")
		assert.Assert(t, store != nil)
	})

	t.Run("manual mode provider uses shared-ca", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.TLSCACertPath = "/tmp/ca.crt"
		cfg.TLSCertPath = "/tmp/tls.crt"
		cfg.TLSKeyPath = "/tmp/tls.key"
		provider := buildManagedBootstrapProvider(&cfg, testSealer{}, config.PKIModeSelfSigned, true)
		assert.Assert(t, provider != nil)
	})

	t.Run("missing clientset disables the managed provider", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.Clientset = nil
		assert.Assert(t, buildManagedBootstrapProvider(&cfg, testSealer{}, config.PKIModeSelfSigned, false) == nil)
	})

	t.Run("explicit manual non-statefulset deployment keeps file mode", func(t *testing.T) {
		cfg := validLifecycleConfig(t)
		cfg.StatefulSetName, cfg.HeadlessService, cfg.Namespace = "", "", ""
		cfg.TLSCACertPath = "/tmp/ca.crt"
		cfg.TLSCertPath = "/tmp/tls.crt"
		cfg.TLSKeyPath = "/tmp/tls.key"
		assert.Assert(t, buildManagedBootstrapProvider(&cfg, testSealer{}, config.PKIModeSharedCA, true) == nil)
	})
}

func TestDrainForShutdownRestartKeepsMembership(t *testing.T) {
	dir := t.TempDir()
	listener := testutil.FreeListener(t)
	addr := testutil.FreeAddrFromListener(t, listener)
	peers := []discovery.Peer{{ID: "sts-0", Address: addr}}

	rs, err := NewRaftStore(RaftConfig{
		Dir:                   dir,
		NodeID:                "sts-0",
		BindAddr:              addr,
		CustomListener:        listener,
		PerformanceMultiplier: 0.2,
		DesiredPeers:          NewObservedDesiredPeers(&fakeDesiredSource{peers: peers}),
	})
	assert.NilError(t, err)
	t.Cleanup(func() { _ = rs.Shutdown() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	assert.NilError(t, rs.WaitForLeader(ctx))

	before, err := rs.GetConfiguration()
	assert.NilError(t, err)

	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDrain()
	mode, err := rs.DrainForShutdown(drainCtx)
	assert.NilError(t, err)
	assert.Equal(t, mode, goraft.ShutdownRestart)

	after, err := rs.GetConfiguration()
	assert.NilError(t, err)
	assert.Assert(t, sameConfiguration(before, after), "ordinary restart drain must not change the voter set")

	draining, drainMode, drainErr := rs.DrainStatus()
	assert.Assert(t, draining)
	assert.Equal(t, drainMode, "restart")
	assert.Equal(t, drainErr, "")
}

// TestDrainForShutdownDesiredReadFailureIsObservationOnly proves the wrapper
// never attempts a membership operation after a drain error: an unknown
// desired set must leave the voter configuration byte-for-byte unchanged.
func TestDrainForShutdownDesiredReadFailureIsObservationOnly(t *testing.T) {
	dir := t.TempDir()
	listener := testutil.FreeListener(t)
	addr := testutil.FreeAddrFromListener(t, listener)
	peers := []discovery.Peer{{ID: "sts-0", Address: addr}}
	source := &mutableDesired{peers: peers, generation: 1}

	rs, err := NewRaftStore(RaftConfig{
		Dir:                   dir,
		NodeID:                "sts-0",
		BindAddr:              addr,
		CustomListener:        listener,
		PerformanceMultiplier: 0.2,
		DesiredPeers:          NewObservedDesiredPeers(source),
	})
	assert.NilError(t, err)
	t.Cleanup(func() { _ = rs.Shutdown() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	assert.NilError(t, rs.WaitForLeader(ctx))

	before, err := rs.GetConfiguration()
	assert.NilError(t, err)

	source.setError(errors.New("kubernetes API unavailable"))
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelDrain()
	mode, err := rs.DrainForShutdown(drainCtx)
	assert.Assert(t, err != nil, "an unknown desired set must fail the drain")
	assert.Equal(t, string(mode), "")

	after, err := rs.GetConfiguration()
	assert.NilError(t, err)
	assert.Assert(t, sameConfiguration(before, after), "a failed drain must never change membership")

	draining, drainMode, drainErr := rs.DrainStatus()
	assert.Assert(t, draining)
	assert.Equal(t, drainMode, "")
	assert.Assert(t, drainErr != "", "the drain error must be surfaced")
}
