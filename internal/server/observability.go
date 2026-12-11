package server

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/webcenter-fr/gohookbridge/internal/repository"
)

const identityWatchInterval = 15 * time.Second

// clusterIdentityWatcher publishes the current cluster/node identity and counts
// real identity changes (a change means data from a previous cluster/CA must
// not be trusted). It only reads the non-sensitive identity and never a Secret
// or key.
type clusterIdentityWatcher struct {
	info    *prometheus.GaugeVec
	changes prometheus.Counter

	mu          sync.Mutex
	rs          *repository.RaftStore
	lastCluster string
	lastNode    string
	baseline    bool
}

func newClusterIdentityWatcher(registry prometheus.Registerer) *clusterIdentityWatcher {
	w := &clusterIdentityWatcher{
		info: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "gohookbridge_raft_identity_info",
			Help: "Current Raft cluster identity (labels are the cluster and node IDs).",
		}, []string{"cluster_id", "node_id"}),
		changes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gohookbridge_raft_cluster_identity_changes_total",
			Help: "Number of observed Raft cluster identity changes after the initial baseline.",
		}),
	}
	registry.MustRegister(w.info, w.changes)
	return w
}

func (w *clusterIdentityWatcher) bind(rs *repository.RaftStore) {
	w.mu.Lock()
	w.rs = rs
	w.mu.Unlock()
}

func (w *clusterIdentityWatcher) run(ctx context.Context) {
	ticker := time.NewTicker(identityWatchInterval)
	defer ticker.Stop()
	for {
		w.observe(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *clusterIdentityWatcher) observe(ctx context.Context) {
	w.mu.Lock()
	rs := w.rs
	w.mu.Unlock()
	if rs == nil {
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	clusterID, nodeID, err := rs.Identity(readCtx)
	if err != nil || clusterID == "" || nodeID == "" {
		return
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.baseline {
		w.info.Reset()
		w.info.WithLabelValues(clusterID, nodeID).Set(1)
		w.lastCluster, w.lastNode = clusterID, nodeID
		w.baseline = true
		return
	}
	if clusterID == w.lastCluster && nodeID == w.lastNode {
		return
	}
	w.info.Reset()
	w.info.WithLabelValues(clusterID, nodeID).Set(1)
	w.lastCluster, w.lastNode = clusterID, nodeID
	w.changes.Inc()
}
