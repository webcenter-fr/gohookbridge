//go:build e2e

package integration_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	admissionNamespace = "gohookbridge"
	admissionSA        = "gohookbridge-gohookbridge"
	admissionSecret    = "gohookbridge-gohookbridge-server-raft-keyring"
	admissionGuardName = "gohookbridge-gohookbridge-gohookbridge-raft-secret-create"
)

var (
	validatingAdmissionPolicyGVR = schema.GroupVersionResource{
		Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicies",
	}
	validatingAdmissionPolicyBindingGVR = schema.GroupVersionResource{
		Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicybindings",
	}
)

// TestRaftSecretAdmissionEnforcementE2E is the approval-gated real-API proof
// that the per-release ValidatingAdmissionPolicy denies unexpected Secret
// creates by the server ServiceAccount and that removing the binding reopens
// the residual RBAC grant. It mutates the live release namespace, so it needs
// an explicit second approval beyond RAFT_K8S_E2E. The typed client in this
// module predates the GA admission API, so the policy objects use the dynamic
// client.
func TestRaftSecretAdmissionEnforcementE2E(t *testing.T) {
	if os.Getenv("RAFT_K8S_E2E") != "1" {
		t.Skip("RAFT_K8S_E2E=1 is required")
	}
	if os.Getenv("RAFT_K8S_ADMISSION") != "1" {
		t.Skip("RAFT_K8S_ADMISSION=1 approval is required: this test temporarily removes the admission binding")
	}
	kubeconfig := os.Getenv("KUBECONFIG")
	var cfg *rest.Config
	var err error
	if kubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		cfg, err = rest.InClusterConfig()
	}
	assert.NilError(t, err)
	admin, err := kubernetes.NewForConfig(cfg)
	assert.NilError(t, err)
	dyn, err := dynamic.NewForConfig(cfg)
	assert.NilError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	policy, err := dyn.Resource(validatingAdmissionPolicyGVR).Get(ctx, admissionGuardName, metav1.GetOptions{})
	assert.NilError(t, err, "the admission policy must exist")
	failurePolicy, found, err := unstructured.NestedString(policy.Object, "spec", "failurePolicy")
	assert.NilError(t, err)
	assert.Assert(t, found)
	assert.Equal(t, failurePolicy, "Fail")
	validations, found, err := unstructured.NestedSlice(policy.Object, "spec", "validations")
	assert.NilError(t, err)
	assert.Assert(t, found)
	assert.Equal(t, len(validations), 1)

	binding, err := dyn.Resource(validatingAdmissionPolicyBindingGVR).Get(ctx, admissionGuardName, metav1.GetOptions{})
	assert.NilError(t, err, "the admission binding must exist")
	policyName, _, err := unstructured.NestedString(binding.Object, "spec", "policyName")
	assert.NilError(t, err)
	assert.Equal(t, policyName, admissionGuardName)
	actions, _, err := unstructured.NestedStringSlice(binding.Object, "spec", "validationActions")
	assert.NilError(t, err)
	assert.DeepEqual(t, actions, []string{"Deny", "Audit"})

	impersonatedCfg := rest.CopyConfig(cfg)
	impersonatedCfg.Impersonate = rest.ImpersonationConfig{UserName: fmt.Sprintf("system:serviceaccount:%s:%s", admissionNamespace, admissionSA)}
	serverClient, err := kubernetes.NewForConfig(impersonatedCfg)
	assert.NilError(t, err)

	// The exact managed name passes admission. When the Secret already exists
	// (normal after bootstrap), the storage conflict proves admission allowed
	// it: authorization and admission run before the storage write.
	expected := corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: admissionSecret, Namespace: admissionNamespace}, Data: map[string][]byte{"probe": []byte("1")}}
	created, createErr := serverClient.CoreV1().Secrets(admissionNamespace).Create(ctx, &expected, metav1.CreateOptions{})
	switch {
	case createErr == nil:
		assert.NilError(t, admin.CoreV1().Secrets(admissionNamespace).Delete(ctx, created.Name, metav1.DeleteOptions{}))
	case apierrors.IsAlreadyExists(createErr):
		// Admission allowed the exact name; this is the existing bootstrap Secret.
	default:
		t.Fatalf("the expected managed Secret create must pass admission: %v", createErr)
	}

	// Another Secret name is denied for the server ServiceAccount.
	unexpected := corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "unexpected-secret-probe", Namespace: admissionNamespace}, Data: map[string][]byte{"probe": []byte("1")}}
	_, err = serverClient.CoreV1().Secrets(admissionNamespace).Create(ctx, &unexpected, metav1.CreateOptions{})
	assert.Assert(t, apierrors.IsForbidden(err), "an unexpected Secret create must be denied, got %v", err)

	// Other ServiceAccounts are unaffected by the policy.
	otherCfg := rest.CopyConfig(cfg)
	otherCfg.Impersonate = rest.ImpersonationConfig{UserName: fmt.Sprintf("system:serviceaccount:%s:unrelated-probe", admissionNamespace)}
	otherClient, err := kubernetes.NewForConfig(otherCfg)
	assert.NilError(t, err)
	other, err := otherClient.CoreV1().Secrets(admissionNamespace).Create(ctx, &unexpected, metav1.CreateOptions{})
	if err == nil {
		assert.NilError(t, admin.CoreV1().Secrets(admissionNamespace).Delete(ctx, other.Name, metav1.DeleteOptions{}))
	} else {
		assert.Assert(t, apierrors.IsForbidden(err), "unexpected failure for an unrelated account: %v", err)
	}

	// Removing the binding reopens the residual namespace-wide RBAC grant.
	// Restore it immediately, even on failure.
	restoreBinding := binding.DeepCopy()
	for _, field := range []string{"resourceVersion", "uid", "creationTimestamp", "managedFields", "generation"} {
		unstructured.RemoveNestedField(restoreBinding.Object, "metadata", field)
	}
	restore := func() {
		restoreCtx, restoreCancel := context.WithTimeout(context.Background(), time.Minute)
		defer restoreCancel()
		if _, getErr := dyn.Resource(validatingAdmissionPolicyBindingGVR).Get(restoreCtx, admissionGuardName, metav1.GetOptions{}); getErr == nil {
			return
		}
		if _, restoreErr := dyn.Resource(validatingAdmissionPolicyBindingGVR).Create(restoreCtx, restoreBinding, metav1.CreateOptions{}); restoreErr != nil {
			t.Errorf("CRITICAL: restore the admission binding manually: %v", restoreErr)
		}
	}
	assert.NilError(t, dyn.Resource(validatingAdmissionPolicyBindingGVR).Delete(ctx, admissionGuardName, metav1.DeleteOptions{}))
	t.Cleanup(restore)
	defer restore()

	reopened := corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "unexpected-secret-probe", Namespace: admissionNamespace}, Data: map[string][]byte{"probe": []byte("1")}}
	created, err = serverClient.CoreV1().Secrets(admissionNamespace).Create(ctx, &reopened, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("without the binding the residual RBAC grant must allow the create: %v", err)
	}
	assert.NilError(t, admin.CoreV1().Secrets(admissionNamespace).Delete(ctx, created.Name, metav1.DeleteOptions{}))
}
