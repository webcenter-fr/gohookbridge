package server

import (
	"os"

	"github.com/disaster37/go-raft/discovery"
	raftk8s "github.com/disaster37/go-raft/k8s"
	"github.com/urfave/cli/v2"
	"k8s.io/client-go/kubernetes"
)

// newK8sClientset builds a Kubernetes clientset from the in-cluster config,
// falling back to the default kubeconfig (local development). Callers must
// treat an error as fatal in StatefulSet lifecycle mode and must not silently
// disable fencing, discovery, or recovery.
func newK8sClientset() (kubernetes.Interface, error) {
	return raftk8s.NewClientset()
}

// effectiveNamespace returns the raft namespace: the explicit flag, else the
// POD_NAMESPACE environment variable injected by the Kubernetes downward API.
func effectiveNamespace(c *cli.Context) string {
	if ns := c.String("raft-namespace"); ns != "" {
		return ns
	}
	return os.Getenv("POD_NAMESPACE")
}

// newStatefulSetReplicaReader builds a reader for the given StatefulSet using
// the shared clientset. It returns nil when the namespace/name are unset or no
// clientset is available (local development); every other failure is handled by
// the caller, which must fail closed instead of treating it as one replica.
func newStatefulSetReplicaReader(client kubernetes.Interface, namespace, name string) *raftk8s.StatefulSetReplicaReader {
	if client == nil || namespace == "" || name == "" {
		return nil
	}
	return raftk8s.NewStatefulSetReplicaReader(client, namespace, name)
}

// newGenerationStore builds the generation fence over the managed bootstrap
// Secret. It returns nil when the inputs are incomplete (local development).
func newGenerationStore(client kubernetes.Interface, namespace, secret string) *raftk8s.GenerationStore {
	if client == nil || namespace == "" || secret == "" {
		return nil
	}
	return raftk8s.NewGenerationStore(client, namespace, secret)
}

// newDesiredPeerResolver builds the live StatefulSet desired-peer source using
// the same clientset as the generation store and replica reader.
func newDesiredPeerResolver(client kubernetes.Interface, namespace, statefulSet, headless, clusterDomain string, raftPort int) discovery.DesiredPeerSource {
	if client == nil || namespace == "" || statefulSet == "" || headless == "" || raftPort <= 0 {
		return nil
	}
	return raftk8s.NewDesiredPeerResolver(client, namespace, statefulSet, headless, clusterDomain, raftPort)
}
