package repository

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/disaster37/go-raft/config"
	"github.com/disaster37/go-raft/discovery"
	"github.com/disaster37/go-raft/storage"
	"github.com/disaster37/go-raft/testutil"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// mutableDesired is a thread-safe desired-peer source used to drive live
// membership changes in tests.
type mutableDesired struct {
	mu         sync.Mutex
	peers      []discovery.Peer
	generation int64
	err        error
}

func (m *mutableDesired) ResolveDesiredPeers(context.Context) ([]discovery.Peer, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return nil, 0, m.err
	}
	out := make([]discovery.Peer, len(m.peers))
	copy(out, m.peers)
	return out, m.generation, nil
}

func (m *mutableDesired) set(peers []discovery.Peer, generation int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.peers = peers
	m.generation = generation
}

func (m *mutableDesired) setError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.err = err
}

// statefulHarnessNode is one file-backed loopback node with a replaceable
// listener (its real address is stable across a store restart).
type statefulHarnessNode struct {
	id      string
	dir     string
	addr    string
	ln      net.Listener
	store   *RaftStore
	sealer  storage.Sealer
	desired *mutableDesired
}

type statefulHarness struct {
	t      *testing.T
	nodes  []*statefulHarnessNode
	sealer storage.Sealer
}

func newStatefulHarness(t *testing.T, count int) *statefulHarness {
	t.Helper()
	h := &statefulHarness{t: t, sealer: testSealer{}}
	for i := 0; i < count; i++ {
		ln := testutil.FreeListener(t)
		h.nodes = append(h.nodes, &statefulHarnessNode{
			id:      fmt.Sprintf("node-%d", i),
			dir:     t.TempDir(),
			addr:    testutil.FreeAddrFromListener(t, ln),
			ln:      ln,
			sealer:  h.sealer,
			desired: &mutableDesired{},
		})
	}
	peers := h.peers()
	for _, node := range h.nodes {
		node.desired.set(peers, 1)
	}
	return h
}

func (h *statefulHarness) peers() []discovery.Peer {
	out := make([]discovery.Peer, 0, len(h.nodes))
	for _, node := range h.nodes {
		out = append(out, discovery.Peer{ID: node.id, Address: node.addr})
	}
	return out
}

// startAll starts every node against the same static resolver and live desired
// source.
func (h *statefulHarness) startAll() {
	h.t.Helper()
	for i := range h.nodes {
		h.startNode(i)
	}
}

// startNode starts (or restarts) one node against its persistent directory and
// stable loopback address.
func (h *statefulHarness) startNode(index int) {
	h.t.Helper()
	node := h.nodes[index]
	if node.ln == nil {
		var err error
		var ListenConfig net.ListenConfig
		node.ln, err = ListenConfig.Listen(context.Background(), "tcp", node.addr)
		assert.NilError(h.t, err)
	}
	peers := h.peers()
	resolver := discovery.NewPeerResolver(&discovery.Config{
		NodeID:        node.id,
		AdvertiseAddr: node.addr,
		Peers:         peers,
		Replicas:      len(peers),
	})
	store, err := NewRaftStore(RaftConfig{
		Dir:                   node.dir,
		NodeID:                node.id,
		BindAddr:              node.addr,
		AdvertiseAddr:         node.addr,
		Replicas:              len(peers),
		Peers:                 legacyPeerStrings(peers),
		PerformanceMultiplier: 0.2,
		ApplyTimeout:          5 * time.Second,
		CustomListener:        node.ln,
		Resolver:              resolver,
		DesiredPeers:          NewObservedDesiredPeers(node.desired),
		AtRest:                node.sealer,
	})
	assert.NilError(h.t, err)
	node.store = store
	h.t.Cleanup(func() { _ = store.Shutdown() })
}

func (h *statefulHarness) waitLeader() *RaftStore {
	h.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		for _, node := range h.nodes {
			if node.store != nil && node.store.IsLeader() {
				return node.store
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	h.t.Fatal("no leader elected")
	return nil
}

func (h *statefulHarness) waitMembership(leader *RaftStore, want int) {
	h.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		cfg, err := leader.GetConfiguration()
		if err == nil && len(cfg.Servers) == want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	cfg, _ := leader.GetConfiguration()
	h.t.Fatalf("membership did not converge to %d voters: %+v", want, cfg.Servers)
}

func (h *statefulHarness) shutdownNode(index int) {
	h.t.Helper()
	node := h.nodes[index]
	if node.store != nil {
		_ = node.store.Shutdown()
		node.store = nil
	}
	if node.ln != nil {
		_ = node.ln.Close()
		node.ln = nil
	}
}

// managedSecretHarness starts one managed self-signed node against a fake
// clientset and returns its store plus that clientset.
func managedSecretHarness(t *testing.T) (*RaftStore, *fake.Clientset, *mutableDesired, func() *RaftStore) {
	t.Helper()
	const namespace, secret = "gohookbridge", "raft-bootstrap"
	clientset := fake.NewSimpleClientset()
	listener := testutil.FreeListener(t)
	addr := testutil.FreeAddrFromListener(t, listener)
	dir := t.TempDir()
	peers := []discovery.Peer{{ID: "sts-0", Address: addr}}
	desired := &mutableDesired{peers: peers, generation: 1}

	var store *RaftStore
	start := func(ln net.Listener) *RaftStore {
		s, err := NewRaftStore(RaftConfig{
			Dir:                    dir,
			NodeID:                 "sts-0",
			BindAddr:               addr,
			AdvertiseAddr:          addr,
			Replicas:               1,
			StatefulSetName:        "sts",
			HeadlessService:        "sts-headless",
			Namespace:              namespace,
			PerformanceMultiplier:  0.2,
			ApplyTimeout:           5 * time.Second,
			CustomListener:         ln,
			DesiredPeers:           NewObservedDesiredPeers(desired),
			TLSEnabled:             true,
			PKIMode:                config.PKIModeSelfSigned,
			TLSCASecret:            secret,
			TLSCABootstrap:         true,
			TLSDir:                 dir + "/tls",
			Clientset:              clientset,
			AtRest:                 testSealer{},
			GenerationFencer:       newFakeGenerationStore(clientset, namespace, secret),
			TerminationGracePeriod: 60 * time.Second,
		})
		assert.NilError(t, err)
		return s
	}
	store = start(listener)
	t.Cleanup(func() { _ = store.Shutdown() })

	restart := func() *RaftStore {
		_ = store.Shutdown()
		var ListenConfig net.ListenConfig
		ln, err := ListenConfig.Listen(context.Background(), "tcp", addr)
		assert.NilError(t, err)
		store = start(ln)
		return store
	}
	return store, clientset, desired, restart
}

// fakeGenerationStore mirrors go-raft's GenerationStore over the same fake
// clientset while exposing only the minimal interface.
type fakeGenerationStore struct {
	client    *fake.Clientset
	namespace string
	secret    string
}

func newFakeGenerationStore(client *fake.Clientset, namespace, secret string) *fakeGenerationStore {
	return &fakeGenerationStore{client: client, namespace: namespace, secret: secret}
}

func (g *fakeGenerationStore) ReadClusterGeneration(ctx context.Context) (uint64, bool) {
	gen, err := g.ReadClusterGenerationE(ctx)
	if err != nil {
		return 0, false
	}
	return gen, true
}

func (g *fakeGenerationStore) ReadClusterGenerationE(ctx context.Context) (uint64, error) {
	secret, err := g.client.CoreV1().Secrets(g.namespace).Get(ctx, g.secret, metav1.GetOptions{})
	if err != nil {
		return 0, err
	}
	raw, ok := secret.Data["generation"]
	if !ok {
		return 0, errors.New("generation missing")
	}
	var gen uint64
	if _, err := fmt.Sscanf(string(raw), "%d", &gen); err != nil {
		return 0, err
	}
	return gen, nil
}

func (g *fakeGenerationStore) BumpClusterGeneration(ctx context.Context) (uint64, error) {
	gen, _ := g.ReadClusterGenerationE(ctx)
	gen++
	secret, err := g.client.CoreV1().Secrets(g.namespace).Get(ctx, g.secret, metav1.GetOptions{})
	if err != nil {
		return 0, err
	}
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data["generation"] = []byte(fmt.Sprintf("%d", gen))
	if _, err := g.client.CoreV1().Secrets(g.namespace).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		return 0, err
	}
	return gen, nil
}

func listSecrets(t *testing.T, client *fake.Clientset, namespace string) []corev1.Secret {
	t.Helper()
	list, err := client.CoreV1().Secrets(namespace).List(context.Background(), metav1.ListOptions{})
	assert.NilError(t, err)
	return list.Items
}
