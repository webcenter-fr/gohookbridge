package main

import (
	"context"
	"fmt"
	"strings"

	"dagger/gohookbridge/internal/dagger"
	"dagger/gohookbridge/internal/pipeline"
)

// RaftLifecycle is the canonical HA lifecycle gate. It runs focused race tests,
// builds the real server image, deploys the chart with managed TLS on the
// pinned ephemeral k3s cluster, and executes the real-cluster lifecycle test
// binary.
//
// +cache="never"
func (m *Gohookbridge) RaftLifecycle(
	ctx context.Context,
	// +required
	source *dagger.Directory,
	// +required
	version string,
	// +optional
	// +default="1.0.0"
	previousVersion string,
	// +optional
	// +default="0.1.0"
	previousChartVersion string,
	// +optional
	// +default=false
	includeUpgrade bool,
) (string, error) {
	resolved := pipeline.ResolveVersion(version)
	if err := pipeline.ValidateVersion(resolved); err != nil {
		return "", err
	}
	if includeUpgrade {
		// The upgrade/downgrade matrix needs explicitly approved previous
		// artifacts. Implementing the run without those would fabricate
		// evidence, so it stays an approval gate.
		return "", fmt.Errorf("upgrade matrix for previous app %q / chart %q is approval-gated and is not executed by this run", previousVersion, previousChartVersion)
	}

	nonce, err := pipeline.NewRunNonce()
	if err != nil {
		return "", err
	}
	sections := []pipeline.ReportSection{{
		Title: "Inputs",
		Body:  fmt.Sprintf("- Version: %s\n- Lifecycle: managed self-signed, 3 replicas\n- Cluster: %s", resolved, k3sImage),
	}}

	// Focused fallback tests in a container (not the host).
	testContainer := pipelineGoContainer(source, nonce).
		WithExec([]string{"go", "test", "-race", "./internal/repository", "./internal/server", "./pkg/nats"},
			dagger.ContainerWithExecOpts{Expect: dagger.ReturnTypeAny})
	testOut, err := combinedOutput(ctx, testContainer)
	if err != nil {
		sections = append(sections, pipeline.ReportSection{Title: "Focused tests", Body: "FAILED\n\n```text\n" + testOut + "\n```"})
		return pipeline.BuildReport(sections...), fmt.Errorf("focused race tests: %w", err)
	}
	sections = append(sections, pipeline.ReportSection{Title: "Focused tests", Body: "PASSED\n\n```text\n" + testOut + "\n```"})

	registrySvc, err := startRegistry(ctx)
	if err != nil {
		return "", err
	}
	built := source.DockerBuild(dagger.DirectoryDockerBuildOpts{
		Dockerfile: "Dockerfile",
		Platform:   "linux/amd64",
		BuildArgs:  []dagger.BuildArg{{Name: "VERSION", Value: resolved}},
	})
	if _, err := built.Publish(ctx, localPushRefFor("", resolved), dagger.ContainerPublishOpts{RegistryService: registrySvc}); err != nil {
		return "", fmt.Errorf("publish server image to the in-pipeline registry: %w", err)
	}

	k3s, kubeconfig, err := startK3s(ctx, nonce)
	if err != nil {
		return "", err
	}
	values, err := pipeline.RaftLifecycleHelmValues(pipeline.ImageRepositories{
		Server: localRegistryHost + "/" + localRepositoryName(""),
		Client: localRegistryHost + "/" + localRepositoryName("-client"),
		Proxy:  localRegistryHost + "/" + localRepositoryName("-proxy"),
	}, resolved, "raft-lifecycle", "self-signed")
	if err != nil {
		return "", err
	}
	valuesFile := dag.Directory().WithNewFile("values.yaml", values).File("values.yaml")
	if err := deployHelm(ctx, source, kubeconfig, valuesFile, nonce); err != nil {
		return pipeline.BuildReport(append(sections, pipeline.ReportSection{
			Title: "Helm install",
			Body:  fmt.Sprintf("FAILED: %s\n\n%s", err, collectDiagnostics(ctx, kubeconfig, nonce)),
		})...), err
	}
	sections = append(sections, pipeline.ReportSection{Title: "Helm install", Body: "Managed self-signed StatefulSet installed (3 replicas)."})

	// Compile the real-cluster lifecycle binary and run it IN-CLUSTER as a
	// Job: pod IPs are only routable from inside the k3s pod network, and the
	// kube-apiserver pod proxy speaks plain HTTP to backends, so an HTTPS pod
	// cannot be reached from outside the cluster. The static (CGO-free)
	// binary rides the kubectl base image and is published to the same
	// in-pipeline registry the chart pulls from.
	testBinary := dag.Container().From(golangImage).
		WithDirectory("/src", source).
		WithWorkdir("/src").
		WithMountedCache("/go/pkg/mod", dag.CacheVolume("gomod")).
		WithEnvVariable("CGO_ENABLED", "0").
		WithEnvVariable(runNonceEnv, nonce).
		WithExec([]string{"go", "test", "-c", "-tags", "e2e", "-o", "/e2e", "./tests/integration"}).
		File("/e2e")

	e2eImage := dag.Container().From(kubectlImage).
		WithFile("/e2e", testBinary, dagger.ContainerWithFileOpts{Permissions: 0o755})
	if _, err := e2eImage.Publish(ctx, localPushRefFor("-e2e", resolved), dagger.ContainerPublishOpts{RegistryService: registrySvc}); err != nil {
		return "", fmt.Errorf("publish e2e image to the in-pipeline registry: %w", err)
	}

	jobFile := dag.Directory().WithNewFile("e2e-job.yaml", fmt.Sprintf(e2eJobManifest,
		localRegistryHost+"/"+localRepositoryName("-e2e")+":"+resolved)).
		File("e2e-job.yaml")
	apply := kubectlExec(k3s, kubeconfig, nonce).
		WithFile("/e2e-job.yaml", jobFile).
		WithExec([]string{"kubectl", "apply", "-f", "/e2e-job.yaml"},
			dagger.ContainerWithExecOpts{Expect: dagger.ReturnTypeAny})
	if out, err := combinedOutput(ctx, apply); err != nil {
		sections = append(sections, pipeline.ReportSection{
			Title: "Lifecycle matrix",
			Body:  fmt.Sprintf("apply e2e job FAILED\n\n```text\n%s\n```\n\n%s", out, collectDiagnostics(ctx, kubeconfig, nonce)),
		})
		return pipeline.BuildReport(sections...), fmt.Errorf("apply e2e job: %w", err)
	}

	wait := kubectlExec(k3s, kubeconfig, nonce).
		WithExec([]string{"sh", "-c", e2eWaitScript}, dagger.ContainerWithExecOpts{Expect: dagger.ReturnTypeAny})
	e2eOut, e2eErr := combinedOutput(ctx, wait)
	if e2eErr != nil {
		sections = append(sections, pipeline.ReportSection{
			Title: "Lifecycle matrix",
			Body:  "FAILED\n\n```text\n" + e2eOut + "\n```\n\n" + collectDiagnostics(ctx, kubeconfig, nonce),
		})
		return pipeline.BuildReport(sections...), fmt.Errorf("raft lifecycle matrix: %w", e2eErr)
	}
	sections = append(sections, pipeline.ReportSection{Title: "Lifecycle matrix", Body: "PASSED\n\n```text\n" + e2eOut + "\n```"})
	sections = append(sections, pipeline.ReportSection{Title: "Approval gates", Body: "- Upgrade/downgrade matrix: NOT RUN (requires explicitly approved previous artifacts)."})
	sections = append(sections, pipeline.ReportSection{Title: "Result", Body: "- Result: **PASSED**"})
	return pipeline.BuildReport(sections...), nil
}

func pipelineGoContainer(source *dagger.Directory, nonce string) *dagger.Container {
	return dag.Container().From(golangImage).
		WithDirectory("/src", source).
		WithWorkdir("/src").
		WithMountedCache("/go/pkg/mod", dag.CacheVolume("gomod")).
		WithMountedCache("/root/.cache/go-build", dag.CacheVolume("go-build")).
		WithEnvVariable(runNonceEnv, nonce)
}

// kubectlExec builds the base kubectl container against the live k3s service.
func kubectlExec(k3s *dagger.Service, kubeconfig *dagger.File, nonce string) *dagger.Container {
	return dag.Container().From(kubectlImage).
		WithServiceBinding("k3s", k3s).
		WithFile("/kubeconfig.yaml", kubeconfig).
		WithEnvVariable("KUBECONFIG", "/kubeconfig.yaml").
		WithEnvVariable(runNonceEnv, nonce)
}

// e2eJobManifest creates the in-cluster runner: a ServiceAccount scoped to
// the statefulset/pod operations the lifecycle matrix performs, and a Job
// that executes the compiled test binary with RAFT_K8S_E2E=1 and no
// KUBECONFIG (the binary then uses the in-cluster ServiceAccount config).
// The printf verb receives the e2e image reference.
const e2eJobManifest = `apiVersion: v1
kind: ServiceAccount
metadata:
  name: raft-lifecycle-e2e
  namespace: gohookbridge
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: raft-lifecycle-e2e
  namespace: gohookbridge
rules:
- apiGroups: ["apps"]
  resources: ["statefulsets"]
  verbs: ["get", "list", "update"]
- apiGroups: [""]
  resources: ["pods", "pods/log"]
  verbs: ["get", "list", "delete"]
- apiGroups: [""]
  resources: ["pods/exec"]
  verbs: ["create"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: raft-lifecycle-e2e
  namespace: gohookbridge
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: raft-lifecycle-e2e
subjects:
- kind: ServiceAccount
  name: raft-lifecycle-e2e
  namespace: gohookbridge
---
apiVersion: batch/v1
kind: Job
metadata:
  name: raft-lifecycle-e2e
  namespace: gohookbridge
spec:
  backoffLimit: 0
  template:
    metadata:
      labels:
        app.kubernetes.io/name: raft-lifecycle-e2e
    spec:
      serviceAccountName: raft-lifecycle-e2e
      restartPolicy: Never
      containers:
      - name: e2e
        image: %s
        command: ["/e2e", "-test.v", "-test.timeout", "25m", "-test.run", "TestRaft(StatefulSetLifecycle|ParallelColdStart|ExistingPodContainerRestart)E2E"]
        env:
        - name: RAFT_K8S_E2E
          value: "1"
        resources:
          requests:
            cpu: 200m
            memory: 256Mi
          limits:
            memory: 512Mi
`

// e2eWaitScript waits for the Job's terminal condition and prints the test
// output either way; a non-zero exit is the failure verdict.
const e2eWaitScript = `set -u
if kubectl wait --for=condition=complete job/raft-lifecycle-e2e --namespace gohookbridge --timeout=26m >/dev/null 2>&1; then
  echo "e2e job completed"
  kubectl logs job/raft-lifecycle-e2e --namespace gohookbridge --all-containers --prefix=true
  exit 0
fi
echo "e2e job did not complete"
kubectl get pods --namespace gohookbridge -o wide || true
echo "--- e2e logs ---"
kubectl logs job/raft-lifecycle-e2e --namespace gohookbridge --all-containers --prefix=true || true
exit 1
`

func combinedOutput(ctx context.Context, container *dagger.Container) (string, error) {
	stdout, stdoutErr := container.Stdout(ctx)
	stderr, stderrErr := container.Stderr(ctx)
	out := strings.TrimSpace(stdout + stderr + errSuffix(stdoutErr) + errSuffix(stderrErr))
	_, err := container.Sync(ctx)
	if err != nil {
		return out, err
	}
	// The execs above use Expect: ReturnTypeAny, so a non-zero exit does not
	// fail Sync; honor the real exit code or the gate reports PASSED for a
	// failing command (the same discipline validate.go applies).
	code, codeErr := container.ExitCode(ctx)
	if codeErr != nil {
		return out, codeErr
	}
	if code != 0 {
		return out, fmt.Errorf("exit code %d", code)
	}
	return out, nil
}
