package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/webcenter-fr/gohookbridge/internal/domain"
	"github.com/webcenter-fr/gohookbridge/internal/repository/storetest"
	"github.com/webcenter-fr/gohookbridge/internal/service"
	"gotest.tools/v3/assert"
)

type fakeRaftStatusProvider struct {
	status domain.RaftStatus
	err    error
	calls  int
}

func (f *fakeRaftStatusProvider) RaftStatus(context.Context) (domain.RaftStatus, error) {
	f.calls++
	return f.status, f.err
}

func TestRaftStatusRequiresAuthentication(t *testing.T) {
	provider := &fakeRaftStatusProvider{status: domain.RaftStatus{NodeID: "n1", Members: []domain.RaftMemberStatus{}}}
	svc := service.NewService(storetest.NewRaftStore(t), nil)
	router := chi.NewRouter()
	RegisterRaftStatusHandlers(router, svc, provider)

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/raft/status", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, w.Code, http.StatusUnauthorized)
	assert.Equal(t, provider.calls, 0, "an unauthenticated request must not reach the provider")
}

func TestToRaftStatusResponseNeverEmitsNullMembers(t *testing.T) {
	readAt := time.Now().UTC().Add(-time.Minute)
	resp := toRaftStatusResponse(domain.RaftStatus{
		NodeID:            "sts-0",
		ClusterID:         "cluster",
		Generation:        4,
		Ready:             true,
		Members:           nil,
		DesiredReplicas:   3,
		DesiredGeneration: 12,
		LastDesiredReadAt: readAt,
		LeaderID:          "sts-0",
		LeaderAddress:     "sts-0:6001",
		Term:              7,
		AppliedIndex:      10,
		CommittedIndex:    10,
		LastIndex:         11,
		Latest: domain.RaftConfigView{
			Available:   true,
			Source:      "get_configuration",
			SelfPresent: false,
			Members:     []domain.RaftMemberStatus{{ID: "sts-1", Address: "sts-1:6001", Suffrage: "Voter"}},
		},
		Committed: domain.RaftConfigView{
			Available:   true,
			Source:      "log_store",
			Index:       9,
			SelfPresent: true,
			Members:     []domain.RaftMemberStatus{{ID: "sts-0", Address: "sts-0:6001", Suffrage: "Voter"}},
		},
		Keyring: domain.RaftKeyringStatus{
			Enabled:           true,
			Term:              2,
			Digest:            "digest",
			ActiveKeyID:       "k2",
			Phase:             "staged",
			KeyCount:          2,
			PresentationKeyID: "k2",
		},
		Drain: domain.RaftDrainStatus{Draining: true, Mode: "restart"},
	})

	raw, err := json.Marshal(resp)
	assert.NilError(t, err)

	var decoded map[string]any
	assert.NilError(t, json.Unmarshal(raw, &decoded))
	members, ok := decoded["members"].([]any)
	assert.Assert(t, ok, "members must encode as an array")
	assert.Equal(t, len(members), 0)
	assert.Equal(t, decoded["node_id"], "sts-0")
	assert.Equal(t, decoded["term"], float64(7))
	assert.Equal(t, decoded["last_index"], float64(11))

	latest, ok := decoded["latest_config"].(map[string]any)
	assert.Assert(t, ok, "latest_config must be an object")
	assert.Equal(t, latest["self_present"], false)
	assert.Equal(t, latest["source"], "get_configuration")
	committed, ok := decoded["committed_config"].(map[string]any)
	assert.Assert(t, ok, "committed_config must be an object")
	assert.Equal(t, committed["self_present"], true)
	assert.Equal(t, committed["index"], float64(9))
	assert.Equal(t, committed["source"], "log_store")
	committedMembers, ok := committed["members"].([]any)
	assert.Assert(t, ok, "committed_config.members must encode as an array")
	assert.Equal(t, len(committedMembers), 1)

	text := string(raw)
	for _, forbidden := range []string{"ca.key", "key_pem", "PRIVATE KEY", "token", "secret", "keyring.json"} {
		assert.Assert(t, !strings.Contains(text, forbidden), "status JSON must not contain %q", forbidden)
	}

	if _, ok := decoded["last_desired_read_at"]; !ok {
		t.Fatal("last_desired_read_at must be present when the last read is nonzero")
	}
}
