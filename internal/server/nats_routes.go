package server

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/disaster37/go-raft/discovery"
	"github.com/webcenter-fr/gohookbridge/pkg/nats"
)

// natsRouteReconcileInterval is the cadence at which NATS routes follow the
// live desired Raft peer set.
const natsRouteReconcileInterval = 5 * time.Second

// natsRoutesFromPeers builds nats:// URLs from each desired peer's FQDN host
// and the NATS cluster port, excluding this node. Results are sorted by peer ID
// and deduplicated. An error (e.g. a malformed peer address) is returned to the
// caller; a successful empty result (single replica) is valid and must not be
// confused with an API failure.
func natsRoutesFromPeers(selfID string, peers []discovery.Peer, clusterPort int) ([]string, error) {
	if clusterPort <= 0 || clusterPort > 65535 {
		return nil, fmt.Errorf("nats cluster port %d is out of range", clusterPort)
	}
	ordered := make([]discovery.Peer, len(peers))
	copy(ordered, peers)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })

	seen := make(map[string]struct{}, len(ordered))
	routes := make([]string, 0, len(ordered))
	for _, peer := range ordered {
		if peer.ID == selfID {
			continue
		}
		host, _, err := net.SplitHostPort(peer.Address)
		if err != nil || host == "" {
			return nil, fmt.Errorf("desired peer %q has an invalid address %q: %w", peer.ID, peer.Address, err)
		}
		route := fmt.Sprintf("nats://%s", net.JoinHostPort(host, fmt.Sprintf("%d", clusterPort)))
		if _, ok := seen[route]; ok {
			continue
		}
		seen[route] = struct{}{}
		routes = append(routes, route)
	}
	return routes, nil
}

// watchNATSRoutes reconciles the embedded NATS cluster routes with the live
// desired peer set on a fixed cadence. A failed desired read is skipped and the
// last good routes are retained (SetRoutes is never called with an empty set
// derived from an outage).
func watchNATSRoutes(ctx context.Context, source discovery.DesiredPeerSource, selfID string, clusterPort int, broker *nats.Broker) {
	if source == nil || broker == nil {
		return
	}
	ticker := time.NewTicker(natsRouteReconcileInterval)
	defer ticker.Stop()

	last := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		resolveCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		peers, _, err := source.ResolveDesiredPeers(resolveCtx)
		cancel()
		if err != nil {
			continue
		}
		routes, err := natsRoutesFromPeers(selfID, peers, clusterPort)
		if err != nil {
			continue
		}
		signature := strings.Join(routes, ",")
		if signature == last {
			continue
		}
		if err := broker.SetRoutes(routes); err != nil {
			continue
		}
		last = signature
	}
}
