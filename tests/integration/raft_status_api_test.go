//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"

	"github.com/webcenter-fr/gohookbridge/internal/server"
	"gotest.tools/v3/assert"
)

// TestRaftStatusAndMetricsAPI proves the diagnostics endpoints are
// authenticated, non-sensitive, and only mounted on the internal listener.
func TestRaftStatusAndMetricsAPI(t *testing.T) {
	httpPort := freePort(t)
	publicPort := freePort(t)
	raftAddr := freeTCPAddr(t)
	natsPort := freePort(t)
	natsClusterPort := freePort(t)

	ctx := newServerContext(t,
		"--address", "127.0.0.1",
		"--port", fmt.Sprintf("%d", httpPort),
		"--public-address", "127.0.0.1",
		"--public-port", fmt.Sprintf("%d", publicPort),
		"--raft-dir", t.TempDir(),
		"--raft-bind-addr", raftAddr,
		"--nats-port", fmt.Sprintf("%d", natsPort),
		"--nats-cluster-port", fmt.Sprintf("%d", natsClusterPort),
		"--dev-admin",
		"--dev-admin-password", "integration-password",
	)

	srv, err := server.NewServer(ctx)
	assert.NilError(t, err)

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- srv.Run(runCtx) }()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	publicURL := fmt.Sprintf("http://127.0.0.1:%d", publicPort)
	waitForReady(runCtx, t, runDone, baseURL+"/health", cancel)

	jar, err := cookiejar.New(nil)
	assert.NilError(t, err)
	client := &http.Client{Jar: jar, Timeout: 10 * time.Second}

	// Unauthenticated request is rejected.
	statusReq, err := http.NewRequestWithContext(runCtx, http.MethodGet, baseURL+"/api/raft/status", nil)
	assert.NilError(t, err)
	resp, err := client.Do(statusReq)
	assert.NilError(t, err)
	assert.Equal(t, resp.StatusCode, http.StatusUnauthorized)
	_ = resp.Body.Close()

	// Login with the dev admin.
	loginBody, err := json.Marshal(map[string]string{"username": "admin", "password": "integration-password"})
	assert.NilError(t, err)
	loginReq, err := http.NewRequestWithContext(runCtx, http.MethodPost, baseURL+"/api/auth/login", bytes.NewReader(loginBody))
	assert.NilError(t, err)
	loginReq.Header.Set("Content-Type", "application/json")
	loginResp, err := client.Do(loginReq)
	assert.NilError(t, err)
	assert.Equal(t, loginResp.StatusCode, http.StatusOK)
	_ = loginResp.Body.Close()

	// Authorized status.
	statusReq2, err := http.NewRequestWithContext(runCtx, http.MethodGet, baseURL+"/api/raft/status", nil)
	assert.NilError(t, err)
	statusResp, err := client.Do(statusReq2)
	assert.NilError(t, err)
	assert.Equal(t, statusResp.StatusCode, http.StatusOK)
	var status map[string]any
	assert.NilError(t, json.NewDecoder(statusResp.Body).Decode(&status))
	_ = statusResp.Body.Close()

	members, ok := status["members"].([]any)
	assert.Assert(t, ok, "members must be a JSON array, never null")
	assert.Assert(t, len(members) >= 1)
	assert.Assert(t, status["node_id"] != "")
	assert.Assert(t, status["cluster_id"] != "")
	assert.Assert(t, status["last_index"] != nil, "last_index must be present")
	latest, ok := status["latest_config"].(map[string]any)
	assert.Assert(t, ok, "latest_config must be present")
	assert.Equal(t, latest["source"], "get_configuration")
	committed, ok := status["committed_config"].(map[string]any)
	assert.Assert(t, ok, "committed_config must be present")
	assert.Equal(t, committed["source"], "log_store")
	if committedMembers, ok := committed["members"].([]any); ok {
		assert.Assert(t, committedMembers != nil, "committed_config.members must be an array when present")
	}
	raw, err := json.Marshal(status)
	assert.NilError(t, err)
	for _, forbidden := range []string{"ca.key", "PRIVATE KEY", "key_pem", "bootstrap-token", "keyring.json"} {
		assert.Assert(t, !strings.Contains(string(raw), forbidden), "status must not expose %q", forbidden)
	}

	// Authorized metrics.
	metricsReq, err := http.NewRequestWithContext(runCtx, http.MethodGet, baseURL+"/api/raft/metrics", nil)
	assert.NilError(t, err)
	metricsResp, err := client.Do(metricsReq)
	assert.NilError(t, err)
	assert.Equal(t, metricsResp.StatusCode, http.StatusOK)
	var metrics bytes.Buffer
	_, err = metrics.ReadFrom(metricsResp.Body)
	assert.NilError(t, err)
	_ = metricsResp.Body.Close()
	assert.Assert(t, strings.Contains(metrics.String(), "raft_state"), "expected Raft metrics")

	// The public listener exposes no diagnostics route.
	publicReq, err := http.NewRequestWithContext(runCtx, http.MethodGet, publicURL+"/api/raft/status", nil)
	assert.NilError(t, err)
	publicResp, err := http.DefaultClient.Do(publicReq)
	assert.NilError(t, err)
	assert.Assert(t, publicResp.StatusCode == http.StatusNotFound || publicResp.StatusCode == http.StatusUnauthorized,
		"the public listener must not serve diagnostics (got %d)", publicResp.StatusCode)
	_ = publicResp.Body.Close()
}

func waitForReady(ctx context.Context, t *testing.T, runDone chan error, url string, cancel context.CancelFunc) {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(30 * time.Second)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		assert.NilError(t, err)
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("server did not become ready in time (run err: %v)", <-runDone)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
