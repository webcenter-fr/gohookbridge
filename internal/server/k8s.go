package server

import (
	"context"
	"fmt"
	"os"

	"github.com/disaster37/go-raft/discovery"
	raftk8s "github.com/disaster37/go-raft/k8s"
	"github.com/urfave/cli/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

// requireImportedBootstrapSecret fails closed when manual TLS is configured
// without the managed bootstrap Secret. Allowing the managed provider to claim
// in that situation would mint a second CA and a misleading cluster identity.
//
// Two imported shapes are accepted:
//   - the legacy raw CA pair: nonempty ca.crt and ca.key;
//   - the dual-trust generated import: nonempty keyring.json and ca-bundle.crt.
//
// Detailed trust-only/identity/sealer validation stays fail-closed in the
// library (LoadKeyring/startup). This guard never accepts mere Secret
// existence and never permits an automatic CA claim for existing state.
func requireImportedBootstrapSecret(ctx context.Context, client kubernetes.Interface, namespace, secret string) error {
	if client == nil || namespace == "" || secret == "" {
		return fmt.Errorf("manual TLS requires the imported managed bootstrap Secret %s/%s", namespace, secret)
	}
	imported, err := client.CoreV1().Secrets(namespace).Get(ctx, secret, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("manual TLS mode requires the managed bootstrap Secret %s/%s; run scripts/import-raft-bootstrap-secret.sh before upgrading", namespace, secret)
		}
		return fmt.Errorf("read managed bootstrap Secret %s/%s: %w", namespace, secret, err)
	}
	if hasRawBootstrapMaterial(imported.Data) || hasStructuredBootstrapMaterial(imported.Data) {
		return nil
	}
	return fmt.Errorf("managed bootstrap Secret %s/%s has neither an imported ca.crt/ca.key pair nor a structured keyring.json with ca-bundle.crt; run scripts/import-raft-bootstrap-secret.sh", namespace, secret)
}

// hasRawBootstrapMaterial reports the legacy raw cert+key import shape.
func hasRawBootstrapMaterial(data map[string][]byte) bool {
	return len(data["ca.crt"]) > 0 && len(data["ca.key"]) > 0
}

// hasStructuredBootstrapMaterial reports the generated dual-trust import shape.
// The keyring content itself is validated by the library, not here.
func hasStructuredBootstrapMaterial(data map[string][]byte) bool {
	return len(data["keyring.json"]) > 0 && len(data["ca-bundle.crt"]) > 0
}
