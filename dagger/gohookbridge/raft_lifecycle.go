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

	// Compile and run the real-cluster lifecycle binary against k3s.
	testBinary := dag.Container().From(golangImage).
		WithDirectory("/src", source).
		WithWorkdir("/src").
		WithMountedCache("/go/pkg/mod", dag.CacheVolume("gomod")).
		WithEnvVariable(runNonceEnv, nonce).
		WithExec([]string{"go", "test", "-c", "-tags", "e2e", "-o", "/e2e", "./tests/integration"}).
		File("/e2e")

	runner := dag.Container().From(kubectlImage).
		WithFile("/e2e", testBinary, dagger.ContainerWithFileOpts{Permissions: 0o755}).
		WithFile("/kubeconfig.yaml", kubeconfig).
		WithEnvVariable("KUBECONFIG", "/kubeconfig.yaml").
		WithEnvVariable("RAFT_K8S_E2E", "1").
		WithEnvVariable(runNonceEnv, nonce).
		WithServiceBinding("k3s", k3s).
		WithExec([]string{"/e2e", "-test.v", "-test.timeout", "20m", "-test.run", "TestRaftStatefulSetLifecycleE2E"},
			dagger.ContainerWithExecOpts{Expect: dagger.ReturnTypeAny})
	e2eOut, e2eErr := combinedOutput(ctx, runner)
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
