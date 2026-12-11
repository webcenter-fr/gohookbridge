package server

import (
	"context"
	"flag"
	"testing"

	"github.com/urfave/cli/v2"
	"github.com/webcenter-fr/gohookbridge/internal/app"
	"gotest.tools/v3/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// newTestCLIContext builds a cli.Context with the server flags and their
// defaults, optionally overridden by args.
func newTestCLIContext(t *testing.T, args ...string) *cli.Context {
	t.Helper()
	cliApp := cli.NewApp()
	cliApp.Flags = app.ServerFlags
	set := flag.NewFlagSet("test", flag.ContinueOnError)
	for _, f := range cliApp.Flags {
		assert.NilError(t, f.Apply(set))
	}
	assert.NilError(t, set.Parse(args))
	return cli.NewContext(cliApp, set, nil)
}

func TestEffectiveNamespace(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "from-env")
	assert.Equal(t, effectiveNamespace(newTestCLIContext(t)), "from-env")
	assert.Equal(t, effectiveNamespace(newTestCLIContext(t, "--raft-namespace", "explicit")), "explicit")
}

func statefulSet(name string, replicas *int32, generation int64) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "gohookbridge", Generation: generation},
		Spec:       appsv1.StatefulSetSpec{Replicas: replicas},
	}
}

func TestStatefulSetReplicaReader(t *testing.T) {
	const ns = "gohookbridge"
	one := int32(1)
	three := int32(3)

	t.Run("desired state returns replicas and generation", func(t *testing.T) {
		client := fake.NewSimpleClientset(statefulSet("sts", &three, 42))
		reader := newStatefulSetReplicaReader(client, ns, "sts")
		replicas, generation, err := reader.DesiredState(context.Background())
		assert.NilError(t, err)
		assert.Equal(t, replicas, int32(3))
		assert.Equal(t, generation, int64(42))
	})

	t.Run("nil spec.replicas is an error, never one replica", func(t *testing.T) {
		client := fake.NewSimpleClientset(statefulSet("sts", nil, 1))
		reader := newStatefulSetReplicaReader(client, ns, "sts")
		_, _, err := reader.DesiredState(context.Background())
		assert.Assert(t, err != nil)
		assert.ErrorContains(t, err, "no spec.replicas")

		replicas, ok := reader.Replicas(context.Background())
		assert.Assert(t, !ok)
		assert.Equal(t, replicas, int32(0))
	})

	t.Run("missing StatefulSet is an error", func(t *testing.T) {
		reader := newStatefulSetReplicaReader(fake.NewSimpleClientset(), ns, "absent")
		_, ok := reader.Replicas(context.Background())
		assert.Assert(t, !ok)
	})

	t.Run("constructor returns nil without a client", func(t *testing.T) {
		assert.Assert(t, newStatefulSetReplicaReader(nil, ns, "sts") == nil)
	})

	t.Run("initial one replica authorizes recovery", func(t *testing.T) {
		client := fake.NewSimpleClientset(statefulSet("sts", &one, 1))
		reader := newStatefulSetReplicaReader(client, ns, "sts")
		replicas, _, err := reader.DesiredState(context.Background())
		assert.NilError(t, err)
		assert.Equal(t, replicas, int32(1))
	})
}

func TestGenerationStoreFailsClosed(t *testing.T) {
	const ns, secret = "gohookbridge", "raft-ca"

	t.Run("read missing secret returns an error", func(t *testing.T) {
		store := newGenerationStore(fake.NewSimpleClientset(), ns, secret)
		_, err := store.ReadClusterGenerationE(context.Background())
		assert.Assert(t, err != nil)
	})

	t.Run("bump increments the generation", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secret, Namespace: ns},
		})
		store := newGenerationStore(clientset, ns, secret)
		gen, err := store.BumpClusterGeneration(context.Background())
		assert.NilError(t, err)
		assert.Equal(t, gen, uint64(1))

		read, err := store.ReadClusterGenerationE(context.Background())
		assert.NilError(t, err)
		assert.Equal(t, read, uint64(1))
	})

	t.Run("forbidden read returns an error", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secret, Namespace: ns},
		})
		clientset.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, forbiddenError()
		})
		store := newGenerationStore(clientset, ns, secret)
		_, err := store.ReadClusterGenerationE(context.Background())
		assert.Assert(t, err != nil)
	})

	t.Run("forbidden bump returns an error instead of success", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secret, Namespace: ns},
		})
		clientset.PrependReactor("update", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, forbiddenError()
		})
		store := newGenerationStore(clientset, ns, secret)
		gen, err := store.BumpClusterGeneration(context.Background())
		assert.Assert(t, err != nil, "a forbidden bump must fail closed")
		assert.Equal(t, gen, uint64(0))
	})

	t.Run("constructor returns nil without inputs", func(t *testing.T) {
		assert.Assert(t, newGenerationStore(nil, ns, secret) == nil)
		assert.Assert(t, newGenerationStore(fake.NewSimpleClientset(), "", secret) == nil)
	})
}

func TestDesiredPeerResolver(t *testing.T) {
	const ns = "gohookbridge"
	three := int32(3)

	t.Run("resolves live replicas with generation", func(t *testing.T) {
		client := fake.NewSimpleClientset(statefulSet("gohookbridge-server", &three, 7))
		source := newDesiredPeerResolver(client, ns, "gohookbridge-server", "gohookbridge-server-headless", "cluster.local", 6001)
		peers, generation, err := source.ResolveDesiredPeers(context.Background())
		assert.NilError(t, err)
		assert.Equal(t, generation, int64(7))
		assert.Equal(t, len(peers), 3)
		assert.Equal(t, peers[0].ID, "gohookbridge-server-0")
		assert.Equal(t, peers[0].Address, "gohookbridge-server-0.gohookbridge-server-headless.gohookbridge.svc.cluster.local:6001")
	})

	t.Run("API failure is an error, never zero peers", func(t *testing.T) {
		client := fake.NewSimpleClientset(statefulSet("gohookbridge-server", &three, 7))
		client.PrependReactor("get", "statefulsets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "statefulsets"}, "gohookbridge-server", nil)
		})
		source := newDesiredPeerResolver(client, ns, "gohookbridge-server", "gohookbridge-server-headless", "", 6001)
		peers, generation, err := source.ResolveDesiredPeers(context.Background())
		assert.Assert(t, err != nil)
		assert.Assert(t, peers == nil)
		assert.Equal(t, generation, int64(0))
	})

	t.Run("missing configuration returns nil", func(t *testing.T) {
		assert.Assert(t, newDesiredPeerResolver(fake.NewSimpleClientset(), ns, "sts", "", "", 6001) == nil)
	})
}

// forbiddenError mimics a Kubernetes RBAC Forbidden error.
func forbiddenError() error {
	return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "raft-ca", nil)
}

func TestRequireImportedBootstrapSecret(t *testing.T) {
	const ns, secret = "gohookbridge", "raft-bootstrap"
	t.Run("missing Secret fails closed", func(t *testing.T) {
		err := requireImportedBootstrapSecret(context.Background(), fake.NewSimpleClientset(), ns, secret)
		assert.Assert(t, err != nil)
		assert.ErrorContains(t, err, "import-raft-bootstrap-secret.sh")
	})

	t.Run("API error fails closed", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		client.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, forbiddenError()
		})
		err := requireImportedBootstrapSecret(context.Background(), client, ns, secret)
		assert.Assert(t, err != nil)
		assert.ErrorContains(t, err, "read managed bootstrap Secret")
	})

	t.Run("existing raw cert and key import is accepted", func(t *testing.T) {
		client := fake.NewSimpleClientset(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secret, Namespace: ns},
			Data:       map[string][]byte{"ca.crt": []byte("cert"), "ca.key": []byte("key")},
		})
		assert.NilError(t, requireImportedBootstrapSecret(context.Background(), client, ns, secret))
	})

	t.Run("structured dual-trust import is accepted", func(t *testing.T) {
		client := fake.NewSimpleClientset(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secret, Namespace: ns},
			Data: map[string][]byte{
				"keyring.json":  []byte(`{"keys":[],"term":1}`),
				"ca-bundle.crt": []byte("legacy+new"),
				"generation":    []byte("3"),
			},
		})
		assert.NilError(t, requireImportedBootstrapSecret(context.Background(), client, ns, secret))
	})

	t.Run("empty or partial Secret fails closed", func(t *testing.T) {
		cases := map[string]map[string][]byte{
			"no data":                nil,
			"empty keyring":          {"keyring.json": nil, "ca-bundle.crt": []byte("bundle")},
			"keyring without bundle": {"keyring.json": []byte(`{"keys":[]}`)},
			"bundle without keyring": {"ca-bundle.crt": []byte("bundle")},
			"cert without key":       {"ca.crt": []byte("cert")},
			"key without cert":       {"ca.key": []byte("key")},
			"unrelated data":         {"cluster-id": []byte("id")},
		}
		for name, data := range cases {
			t.Run(name, func(t *testing.T) {
				client := fake.NewSimpleClientset(&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: secret, Namespace: ns},
					Data:       data,
				})
				err := requireImportedBootstrapSecret(context.Background(), client, ns, secret)
				assert.Assert(t, err != nil, "a %s Secret must be rejected", name)
				assert.ErrorContains(t, err, "scripts/import-raft-bootstrap-secret.sh")
			})
		}
	})
}
