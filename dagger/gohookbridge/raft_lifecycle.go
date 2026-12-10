package main

import (
	"context"
	"fmt"
	"strconv"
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

	// The D8 discriminating experiment is opt-in so the canonical gate stays a
	// healthy-lifecycle gate. The caller drops a tmp/d8-experiment.conf file
	// into the source tree (tmp/ is gitignored) with grace=60|120|180 and
	// mode=experiment or experiment-only. Module functions execute in the
	// engine, so a host environment variable cannot configure them.
	graceSeconds, experimentMode, experimentOnly, err := readExperimentConfig(ctx, source)
	if err != nil {
		return "", err
	}

	nonce, err := pipeline.NewRunNonce()
	if err != nil {
		return "", err
	}
	sections := []pipeline.ReportSection{{
		Title: "Inputs",
		Body:  fmt.Sprintf("- Version: %s\n- Lifecycle: managed self-signed, 3 replicas\n- Grace: %ds\n- Mode: %s\n- Cluster: %s", resolved, graceSeconds, raftRunMode(experimentMode, experimentOnly), k3sImage),
	}}

	if !experimentOnly {
		// Focused fallback tests in a container (not the host). internal/web
		// embeds the built SPA (//go:embed all:static), which is gitignored:
		// generate it in-pipeline exactly like the Dockerfile's webbuild
		// stage so the gate compiles on a clean checkout instead of relying
		// on a locally built internal/web/static riding along in --source.
		webStatic := buildWebStatic(source)
		if _, err := webStatic.File("index.html").Sync(ctx); err != nil {
			return "", fmt.Errorf("build web static assets for the focused tests: %w", err)
		}
		testContainer := pipelineGoContainer(source.WithDirectory("internal/web/static", webStatic), nonce).
			WithExec([]string{"go", "test", "-race", "./internal/repository", "./internal/server", "./pkg/nats"},
				dagger.ContainerWithExecOpts{Expect: dagger.ReturnTypeAny})
		testOut, err := combinedOutput(ctx, testContainer)
		if err != nil {
			sections = append(sections, pipeline.ReportSection{Title: "Focused tests", Body: "FAILED\n\n```text\n" + testOut + "\n```"})
			return pipeline.BuildReport(sections...), fmt.Errorf("focused race tests: %w", err)
		}
		sections = append(sections, pipeline.ReportSection{Title: "Focused tests", Body: "PASSED\n\n```text\n" + testOut + "\n```"})
	}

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
	}, resolved, "raft-lifecycle", "self-signed", graceSeconds)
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

	e2eImageRef := localRegistryHost + "/" + localRepositoryName("-e2e") + ":" + resolved

	if !experimentOnly {
		jobFile := dag.Directory().WithNewFile("e2e-job.yaml", fmt.Sprintf(e2eJobManifest, e2eImageRef)).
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
			WithExec([]string{"sh", "-c", jobWaitScript("raft-lifecycle-e2e", 1560)}, dagger.ContainerWithExecOpts{Expect: dagger.ReturnTypeAny})
		e2eOut, e2eErr := combinedOutput(ctx, wait)
		if e2eErr != nil {
			sections = append(sections, pipeline.ReportSection{
				Title: "Lifecycle matrix",
				Body:  "FAILED\n\n```text\n" + e2eOut + "\n```\n\n" + collectDiagnostics(ctx, kubeconfig, nonce),
			})
			return pipeline.BuildReport(sections...), fmt.Errorf("raft lifecycle matrix: %w", e2eErr)
		}
		sections = append(sections, pipeline.ReportSection{Title: "Lifecycle matrix", Body: "PASSED\n\n```text\n" + e2eOut + "\n```"})
	}

	if experimentMode {
		experimentFile := dag.Directory().WithNewFile("experiment-job.yaml", fmt.Sprintf(experimentJobManifest, e2eImageRef, graceSeconds)).
			File("experiment-job.yaml")
		apply := kubectlExec(k3s, kubeconfig, nonce).
			WithFile("/experiment-job.yaml", experimentFile).
			WithExec([]string{"kubectl", "apply", "-f", "/experiment-job.yaml"},
				dagger.ContainerWithExecOpts{Expect: dagger.ReturnTypeAny})
		if out, err := combinedOutput(ctx, apply); err != nil {
			sections = append(sections, pipeline.ReportSection{
				Title: "D8 experiment",
				Body:  fmt.Sprintf("apply experiment job FAILED\n\n```text\n%s\n```\n\n%s", out, collectDiagnostics(ctx, kubeconfig, nonce)),
			})
			return pipeline.BuildReport(sections...), fmt.Errorf("apply experiment job: %w", err)
		}
		wait := kubectlExec(k3s, kubeconfig, nonce).
			WithExec([]string{"sh", "-c", jobWaitScript("raft-experiment-e2e", 3300)}, dagger.ContainerWithExecOpts{Expect: dagger.ReturnTypeAny})
		out, err := combinedOutput(ctx, wait)
		if err != nil {
			sections = append(sections, pipeline.ReportSection{
				Title: "D8 experiment",
				Body:  "FAILED\n\n```text\n" + out + "\n```\n\n" + collectDiagnostics(ctx, kubeconfig, nonce),
			})
			return pipeline.BuildReport(sections...), fmt.Errorf("D8 experiment grace=%ds: %w", graceSeconds, err)
		}
		sections = append(sections, pipeline.ReportSection{Title: fmt.Sprintf("D8 experiment (grace=%ds)", graceSeconds), Body: "COMPLETED\n\n```text\n" + out + "\n```"})
	}
	sections = append(sections, pipeline.ReportSection{Title: "Approval gates", Body: "- Upgrade/downgrade matrix: NOT RUN (requires explicitly approved previous artifacts)."})
	resultBody := "- Result: **PASSED** (permanent healthy lifecycle matrix)"
	if experimentOnly {
		resultBody = "- Result: **PASSED for the D8 experiment only — the permanent healthy lifecycle matrix was NOT RUN**"
	} else if experimentMode {
		resultBody = "- Result: **PASSED** (permanent healthy lifecycle matrix + D8 experiment)"
	}
	sections = append(sections, pipeline.ReportSection{Title: "Result", Body: resultBody})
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

// buildWebStatic reproduces the Dockerfile's webbuild stage (npm ci + nuxt
// generate + copy-to-static) so the focused race tests can compile
// internal/web: its //go:embed all:static requires the built SPA, which is
// gitignored and therefore absent on a clean checkout. A locally built
// internal/web/static already present in the mounted source is ignored and
// rebuilt, so the gate never depends on the caller's tree state. node_modules
// and previous build outputs are excluded from the copy, matching
// .dockerignore.
func buildWebStatic(source *dagger.Directory) *dagger.Directory {
	return dag.Container().From(nodeImage).
		WithDirectory("/src/web", source.Directory("web"), dagger.ContainerWithDirectoryOpts{
			Exclude: []string{"node_modules", ".nuxt", ".output"},
		}).
		WithDirectory("/src/internal/web", source.Directory("internal/web")).
		WithWorkdir("/src/web").
		WithExec([]string{"npm", "ci"}).
		WithExec([]string{"npm", "run", "build"}).
		Directory("/src/internal/web/static")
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
  verbs: ["get", "list", "watch", "delete", "deletecollection"]
- apiGroups: [""]
  resources: ["pods/exec"]
  verbs: ["create"]
- apiGroups: [""]
  resources: ["secrets"]
  resourceNames: ["gohookbridge-server-raft-keyring", "gohookbridge-gohookbridge-server-raft-keyring", "gohookbridge-server-tls-nodes"]
  verbs: ["get"]
- apiGroups: [""]
  resources: ["persistentvolumeclaims"]
  verbs: ["get", "list"]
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
        command: ["/e2e", "-test.v", "-test.timeout", "25m", "-test.run", "TestRaft(StatefulSetLifecycle|ParallelColdStart|ExistingPodContainerRestart|DualTrustPhaseVerifier)E2E"]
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

// raftRunMode renders the report label for the gate mode.
func raftRunMode(experiment, only bool) string {
	switch {
	case only:
		return "D8 experiment only"
	case experiment:
		return "permanent matrix + D8 experiment"
	default:
		return "permanent healthy lifecycle matrix"
	}
}

// experimentJobManifest runs only the D8 discriminating harness against the
// deployed grace value. It reuses the same ServiceAccount/Role as the
// permanent matrix so experiment-only invocations are self-contained.
// Verbatim formatting: %s is the e2e image reference and %d the grace seconds.
const experimentJobManifest = `apiVersion: v1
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
  verbs: ["get", "list", "watch", "delete", "deletecollection"]
- apiGroups: [""]
  resources: ["pods/exec"]
  verbs: ["create"]
- apiGroups: [""]
  resources: ["secrets"]
  - apiGroups: [""]
  resources: ["persistentvolumeclaims"]
  verbs: ["get", "list"]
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
  name: raft-experiment-e2e
  namespace: gohookbridge
spec:
  backoffLimit: 0
  template:
    metadata:
      labels:
        app.kubernetes.io/name: raft-experiment-e2e
    spec:
      serviceAccountName: raft-lifecycle-e2e
      restartPolicy: Never
      containers:
      - name: e2e
        image: %s
        command: ["/e2e", "-test.v", "-test.timeout", "45m", "-test.run", "TestRaft(ScaleDown|StepwiseScaleDown)ExperimentE2E"]
        env:
        - name: RAFT_K8S_E2E
          value: "1"
        - name: RAFT_K8S_EXPERIMENT
          value: "1"
        - name: RAFT_EXPERIMENT_GRACE
          value: "%d"
        resources:
          requests:
            cpu: 200m
            memory: 256Mi
          limits:
            memory: 512Mi
`

// jobWaitScript polls the named Job and returns as soon as it completes or
// fails, instead of waiting out the full timeout on an early failure.
func jobWaitScript(job string, timeoutSeconds int) string {
	return fmt.Sprintf(`set -u
deadline=$(( $(date +%%s) + %d ))
while [ "$(date +%%s)" -lt "$deadline" ]; do
  types=$(kubectl get job %s --namespace gohookbridge -o jsonpath='{.status.conditions[*].type}' 2>/dev/null || true)
  case "$types" in
    *Complete*)
      echo "%s completed"
      kubectl logs job/%s --namespace gohookbridge --all-containers --prefix=true
      exit 0
      ;;
    *Failed*)
      echo "%s failed"
      kubectl get pods --namespace gohookbridge -o wide || true
      kubectl logs job/%s --namespace gohookbridge --all-containers --prefix=true || true
      exit 1
      ;;
  esac
  sleep 5
done
echo "%s timed out"
kubectl get pods --namespace gohookbridge -o wide || true
kubectl logs job/%s --namespace gohookbridge --all-containers --prefix=true || true
exit 1
`, timeoutSeconds, job, job, job, job, job, job, job)
}

func readExperimentConfig(ctx context.Context, source *dagger.Directory) (grace int, experiment, only bool, err error) {
	grace = 60
	contents, readErr := source.File("tmp/d8-experiment.conf").Contents(ctx)
	if readErr != nil {
		return grace, false, false, nil
	}
	for _, line := range strings.Split(contents, "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if !found {
			continue
		}
		switch key {
		case "grace":
			parsed, parseErr := strconv.Atoi(value)
			if parseErr != nil || (parsed != 60 && parsed != 120 && parsed != 180) {
				return 0, false, false, fmt.Errorf("d8-experiment grace must be 60, 120, or 180, got %q", value)
			}
			grace = parsed
		case "mode":
			switch value {
			case "experiment":
				experiment = true
			case "experiment-only":
				experiment, only = true, true
			default:
				return 0, false, false, fmt.Errorf("d8-experiment mode must be experiment or experiment-only, got %q", value)
			}
		}
	}
	return grace, experiment, only, nil
}
