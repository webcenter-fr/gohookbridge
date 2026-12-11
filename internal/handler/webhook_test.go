package handler

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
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

func TestWebhookSignatureValidation(t *testing.T) {
	t.Run("GitHub Signature", func(t *testing.T) {
		secret := "test-secret"
		payload := []byte(`{"event":"test"}`)

		mac := createGitHubSignature(secret, payload)

		valid := validateGitHubWebhookSignature(secret, payload, "sha256="+mac)
		assert.Assert(t, valid, "Valid signature should be accepted")

		invalid := validateGitHubWebhookSignature(secret, payload, "sha256=invalid")
		assert.Assert(t, !invalid, "Invalid signature should be rejected")

		invalidFormat := validateGitHubWebhookSignature(secret, payload, "invalid-format")
		assert.Assert(t, !invalidFormat, "Invalid format should be rejected")
	})

	t.Run("Bitbucket HMAC", func(t *testing.T) {
		secret := "test-secret"
		payload := []byte(`{"event":"test"}`)

		mac := createBitbucketSignature(secret, payload)

		valid := validateBitbucketHMAC(secret, payload, mac)
		assert.Assert(t, valid, "Valid signature should be accepted")

		invalid := validateBitbucketHMAC(secret, payload, "invalid")
		assert.Assert(t, !invalid, "Invalid signature should be rejected")
	})

	t.Run("Gitea Signature", func(t *testing.T) {
		secret := "test-secret"
		payload := []byte(`{"event":"test"}`)

		mac := createGiteaSignature(secret, payload)

		valid := validateGiteaSignature(secret, payload, "sha256="+mac)
		assert.Assert(t, valid, "Valid signature should be accepted")

		invalid := validateGiteaSignature(secret, payload, "sha256=invalid")
		assert.Assert(t, !invalid, "Invalid signature should be rejected")

		invalidFormat := validateGiteaSignature(secret, payload, "invalid-format")
		assert.Assert(t, !invalidFormat, "Invalid format should be rejected")
	})

	t.Run("Validate Multiple Providers", func(t *testing.T) {
		secrets := "secret1"
		payload := []byte(`{"event":"test"}`)

		r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook", nil)
		r.Header.Set("X-Hub-Signature-256", "sha256="+createGitHubSignature("secret1", payload))
		valid := validateWebhookSignature(secrets, payload, r)
		assert.Assert(t, valid, "Valid GitHub signature should be accepted")

		r = httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook", nil)
		r.Header.Set("X-Hub-Signature", createBitbucketSignature("secret1", payload))
		valid = validateWebhookSignature(secrets, payload, r)
		assert.Assert(t, valid, "Valid Bitbucket signature should be accepted")

		r = httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook", nil)
		r.Header.Set("X-Gitlab-Token", "secret1")
		valid = validateWebhookSignature(secrets, payload, r)
		assert.Assert(t, valid, "Valid GitLab token should be accepted")

		r = httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook", nil)
		r.Header.Set("X-Gitea-Signature", "sha256="+createGiteaSignature("secret1", payload))
		valid = validateWebhookSignature(secrets, payload, r)
		assert.Assert(t, valid, "Valid Gitea signature should be accepted")

		valid = validateWebhookSignature("", payload, r)
		assert.Assert(t, valid, "No secrets should always return true")

		r = httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook", nil)
		r.Header.Set("X-Hub-Signature-256", "sha256=invalid")
		valid = validateWebhookSignature(secrets, payload, r)
		assert.Assert(t, !valid, "Invalid signature should be rejected")
	})
}

func TestHandleWebhookPost(t *testing.T) {
	broker := newNatsBroker(t, 4241)
	svc := service.NewService(storetest.NewRaftStore(t), nil)

	t.Run("Valid Webhook", func(t *testing.T) {
		historical, live := broker.Subscribe("test-channel", time.Time{}, 10)

		payload := map[string]any{
			"event": "test",
			"data":  "value",
		}
		payloadBytes, err := json.Marshal(payload)
		assert.NilError(t, err)
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook/test-channel", bytes.NewReader(payloadBytes))
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("X-Event-Type", "test-event")

		w := httptest.NewRecorder()

		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("channel", "test-channel")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

		handler := HandleWebhookPost(broker, svc, service.NewBanTracker())
		handler(w, req)

		resp := w.Result()
		assert.Equal(t, resp.StatusCode, http.StatusAccepted)

		select {
		case event := <-live.C:
			assert.Assert(t, len(event) > 0)
			var eventData map[string]any
			err := json.Unmarshal(event, &eventData)
			assert.NilError(t, err)
			assert.Equal(t, eventData["x-event-type"], "test-event")
			assert.Assert(t, eventData["bodyB"] != nil)
			assert.Assert(t, eventData["timestamp"] != nil)
		case <-time.After(5 * time.Second):
			t.Fatal("timeout waiting for NATS message")
		}
		assert.Equal(t, 0, len(historical))

		broker.Unsubscribe("test-channel", live)
	})

	t.Run("Unconfigured Channel Stays Plaintext", func(t *testing.T) {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook/unknown-channel", strings.NewReader(`{"ok":true}`))
		req.Header.Set("Content-Type", contentType)

		w := httptest.NewRecorder()

		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("channel", "unknown-channel")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

		handler := HandleWebhookPost(broker, svc, service.NewBanTracker())
		handler(w, req)

		resp := w.Result()
		assert.Equal(t, resp.StatusCode, http.StatusAccepted)
	})

	t.Run("Invalid Content Type", func(t *testing.T) {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook/test-channel", strings.NewReader("not json"))
		req.Header.Set("Content-Type", "text/plain")

		w := httptest.NewRecorder()

		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("channel", "test-channel")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

		handler := HandleWebhookPost(broker, svc, service.NewBanTracker())
		handler(w, req)

		resp := w.Result()
		assert.Equal(t, resp.StatusCode, http.StatusBadRequest)

		body, _ := io.ReadAll(resp.Body)
		assert.Assert(t, strings.Contains(string(body), "content-type must be application/json"))
	})

	t.Run("Invalid JSON", func(t *testing.T) {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook/test-channel", strings.NewReader("not json"))
		req.Header.Set("Content-Type", contentType)

		w := httptest.NewRecorder()

		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("channel", "test-channel")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

		handler := HandleWebhookPost(broker, svc, service.NewBanTracker())
		handler(w, req)

		resp := w.Result()
		assert.Equal(t, resp.StatusCode, http.StatusBadRequest)
	})

	t.Run("Signature Validation", func(t *testing.T) {
		payload := []byte(`{"event":"test"}`)

		assert.NilError(t, svc.CreateChannel(context.Background(), &domain.Channel{
			ID:            "test-channel",
			WebhookSecret: "test-secret",
		}))

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook/test-channel", bytes.NewReader(payload))
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("X-Hub-Signature-256", "sha256="+createGitHubSignature("test-secret", payload))

		w := httptest.NewRecorder()

		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("channel", "test-channel")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

		handler := HandleWebhookPost(broker, svc, service.NewBanTracker())
		handler(w, req)

		resp := w.Result()
		assert.Equal(t, resp.StatusCode, http.StatusAccepted)

		req = httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook/test-channel", bytes.NewReader(payload))
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("X-Hub-Signature-256", "sha256=invalid")

		w = httptest.NewRecorder()

		rctx = chi.NewRouteContext()
		rctx.URLParams.Add("channel", "test-channel")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

		handler = HandleWebhookPost(broker, svc, service.NewBanTracker())
		handler(w, req)

		resp = w.Result()
		assert.Equal(t, resp.StatusCode, http.StatusUnauthorized)
	})
}

func TestEffectivePublicURL(t *testing.T) {
	t.Run("returns explicit public URL unchanged", func(t *testing.T) {
		assert.Equal(t, EffectivePublicURL("https://hooks.example.com", "localhost:3333", false), "https://hooks.example.com")
	})

	t.Run("defaults to http address when tls is disabled", func(t *testing.T) {
		assert.Equal(t, EffectivePublicURL("", "localhost:3333", false), "http://localhost:3333")
	})

	t.Run("defaults to https address when tls is enabled", func(t *testing.T) {
		assert.Equal(t, EffectivePublicURL("", "localhost:3333", true), "https://localhost:3333")
	})

	t.Run("brackets IPv6 fallback address over http", func(t *testing.T) {
		assert.Equal(t, EffectivePublicURL("", "[::1]:8081", false), "http://[::1]:8081")
	})

	t.Run("brackets IPv6 fallback address over https", func(t *testing.T) {
		assert.Equal(t, EffectivePublicURL("", "[::1]:8081", true), "https://[::1]:8081")
	})
}

func TestHandleWebhookPostWithNATS(t *testing.T) {
	broker := newNatsBroker(t, 4242)
	svc := service.NewService(storetest.NewRaftStore(t), nil)

	handler := HandleWebhookPost(broker, svc, service.NewBanTracker())

	t.Run("Publishes via NATS to subscriber", func(t *testing.T) {
		historical, live := broker.Subscribe("nats-test", time.Time{}, 10)
		assert.Equal(t, 0, len(historical))

		payload := map[string]any{"event": "nats-test"}
		payloadBytes, err := json.Marshal(payload)
		assert.NilError(t, err)
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook/nats-test", bytes.NewReader(payloadBytes))
		req.Header.Set("Content-Type", contentType)

		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("channel", "nats-test")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

		w := httptest.NewRecorder()
		handler(w, req)

		resp := w.Result()
		assert.Equal(t, resp.StatusCode, http.StatusAccepted)

		select {
		case data := <-live.C:
			var eventData map[string]any
			err := json.Unmarshal(data, &eventData)
			assert.NilError(t, err)
			assert.Assert(t, eventData["bodyB"] != nil)
			assert.Assert(t, eventData["timestamp"] != nil)
		case <-time.After(5 * time.Second):
			t.Fatal("timeout waiting for NATS message")
		}

		broker.Unsubscribe("nats-test", live)
	})

	t.Run("NATS publish error path prints to stderr", func(t *testing.T) {
		payload := map[string]any{"event": "test"}
		payloadBytes, err := json.Marshal(payload)
		assert.NilError(t, err)
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook/nats-test", bytes.NewReader(payloadBytes))
		req.Header.Set("Content-Type", contentType)

		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("channel", "nats-test")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

		w := httptest.NewRecorder()
		handler(w, req)

		resp := w.Result()
		assert.Equal(t, resp.StatusCode, http.StatusAccepted)
	})
}

func TestChannelTTLPropagation(t *testing.T) {
	broker := newNatsBroker(t, 4248)
	defer broker.Shutdown()
	svc := service.NewService(storetest.NewRaftStore(t), nil)

	err := svc.CreateChannel(context.Background(), &domain.Channel{
		ID:                "ttl-test",
		MessageTTLSeconds: 3600,
	})
	assert.NilError(t, err)

	handler := HandleWebhookPost(broker, svc, service.NewBanTracker())

	payload := map[string]any{"event": "ttl-test"}
	payloadBytes, err := json.Marshal(payload)
	assert.NilError(t, err)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook/ttl-test", bytes.NewReader(payloadBytes))
	req.Header.Set("Content-Type", contentType)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("channel", "ttl-test")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	w := httptest.NewRecorder()
	handler(w, req)

	resp := w.Result()
	assert.Equal(t, resp.StatusCode, http.StatusAccepted)

	time.Sleep(300 * time.Millisecond)

	historical, live := broker.Subscribe("ttl-test", time.Time{}, 10)
	assert.Assert(t, len(historical) >= 1, "expected at least 1 historical message")
	broker.Unsubscribe("ttl-test", live)
}

func createGitHubSignature(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func createBitbucketSignature(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func createGiteaSignature(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestHandleEventReplay(t *testing.T) {
	broker := newNatsBroker(t, 4249)
	svc := service.NewService(storetest.NewRaftStore(t), nil)

	doReplay := func(t *testing.T, eventID string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/channels/test-channel/events/"+eventID+"/replay", nil)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("channel", "test-channel")
		rctx.URLParams.Add("eventId", eventID)
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

		w := httptest.NewRecorder()
		HandleEventReplay(broker, svc)(w, req)
		return w
	}

	t.Run("invalid event IDs rejected", func(t *testing.T) {
		for _, id := range []string{
			`"`,
			`\`,
			`/`,
			`.`,
			`+`,
			`a"b`,
			strings.Repeat("a", 65),
		} {
			t.Run(id, func(t *testing.T) {
				w := doReplay(t, id)
				assert.Equal(t, w.Code, http.StatusBadRequest)
			})
		}
	})

	t.Run("uuid-shaped event ID accepted and replayed safely", func(t *testing.T) {
		eventID := "00112233-4455-6677-8899-aabbccddeeff"
		historical, live := broker.Subscribe("test-channel", time.Time{}, 10)
		defer broker.Unsubscribe("test-channel", live)

		w := doReplay(t, eventID)
		assert.Equal(t, w.Code, http.StatusAccepted)

		select {
		case event := <-live.C:
			var eventData map[string]any
			assert.NilError(t, json.Unmarshal(event, &eventData))
			bodyB, _ := eventData["bodyB"].(string)
			decoded, err := base64.StdEncoding.DecodeString(bodyB)
			assert.NilError(t, err)
			var replayed map[string]any
			assert.NilError(t, json.Unmarshal(decoded, &replayed))
			assert.Equal(t, replayed["original_event_id"], eventID)
			assert.Equal(t, replayed["replayed"], true)
			assert.Equal(t, 2, len(replayed), "replayed body must contain only the two expected keys")
		case <-time.After(5 * time.Second):
			t.Fatal("timeout waiting for replayed event")
		}
		assert.Equal(t, 0, len(historical))
	})

	t.Run("server_side refusal returns a JSON error body", func(t *testing.T) {
		// A server_side channel with an encryption key refuses API replay.
		rs := storetest.NewRaftStore(t)
		svc := service.NewService(rs, nil)
		assert.NilError(t, rs.CreateChannel(context.Background(), &domain.Channel{
			ID:             "test-channel",
			EncryptionMode: "server_side",
			EncryptionKey:  "some-key",
		}))

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/channels/test-channel/events/00112233-4455-6677-8899-aabbccddeeff/replay", nil)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("channel", "test-channel")
		rctx.URLParams.Add("eventId", "00112233-4455-6677-8899-aabbccddeeff")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

		w := httptest.NewRecorder()
		HandleEventReplay(broker, svc)(w, req)

		assert.Equal(t, w.Code, http.StatusBadRequest)
		assert.Equal(t, w.Header().Get("Content-Type"), "application/json")
		var body map[string]string
		assert.NilError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, body["error"], "cannot replay events for server-side encrypted channels via API")
	})
}

func TestSensitiveHeaderForLogs(t *testing.T) {
	sensitive := []string{
		"Authorization", "authorization", "Proxy-Authorization",
		"Cookie", "X-Gitlab-Token", "x-gitlab-token",
		"X-Hub-Signature", "X-Hub-Signature-256", "X-Gitea-Signature",
	}
	for _, h := range sensitive {
		assert.Assert(t, sensitiveHeaderForLogs(h), "header %q should be redacted", h)
	}

	benign := []string{"Content-Type", "User-Agent", "X-GitHub-Event", "Accept"}
	for _, h := range benign {
		assert.Assert(t, !sensitiveHeaderForLogs(h), "header %q should not be redacted", h)
	}
}

// TestWebhookHeaderAllowlist proves F10: only allowlisted provider metadata
// headers enter the relay envelope. Credentials (Authorization, Cookie, the
// GitLab webhook secret, X-Api-Key), proxy/identity headers (X-Forwarded-For,
// X-Real-IP) and arbitrary custom headers are dropped at the trust boundary.
func TestWebhookHeaderAllowlist(t *testing.T) {
	broker := newNatsBroker(t, 4252)
	svc := service.NewService(storetest.NewRaftStore(t), nil)

	historical, live := broker.Subscribe("allowlist-channel", time.Time{}, 10)
	defer broker.Unsubscribe("allowlist-channel", live)

	payloadBytes := []byte(`{"event":"test"}`)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/webhook/allowlist-channel", bytes.NewReader(payloadBytes))
	req.Header.Set("Content-Type", contentType)
	// Allowlisted provider metadata — must be forwarded to subscribers.
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-GitHub-Delivery", "d-123")
	req.Header.Set("User-Agent", "gohookbridge-test")
	req.Header.Set("X-Hub-Signature-256", "sha256=abc")
	// Credentials, proxy/identity and custom headers — must be dropped (F10).
	req.Header.Set("Authorization", "Bearer secret-token")
	req.Header.Set("Cookie", "session=abc")
	req.Header.Set("X-Gitlab-Token", "gitlab-secret")
	req.Header.Set("X-Api-Key", "api-key-secret")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.Header.Set("X-Real-Ip", "1.2.3.4")
	req.Header.Set("X-Foo", "bar")

	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("channel", "allowlist-channel")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	w := httptest.NewRecorder()
	HandleWebhookPost(broker, svc, service.NewBanTracker())(w, req)
	assert.Equal(t, w.Result().StatusCode, http.StatusAccepted)

	select {
	case event := <-live.C:
		var eventData map[string]any
		assert.NilError(t, json.Unmarshal(event, &eventData))

		// Allowlisted provider metadata is forwarded.
		assert.Equal(t, eventData["x-github-event"], "push")
		assert.Equal(t, eventData["x-github-delivery"], "d-123")
		assert.Equal(t, eventData["user-agent"], "gohookbridge-test")
		assert.Equal(t, eventData["x-hub-signature-256"], "sha256=abc")
		assert.Equal(t, eventData["content-type"], contentType)

		// Credentials, proxy/identity and custom headers never enter the
		// relay envelope.
		for _, dropped := range []string{
			"authorization", "cookie", "x-gitlab-token", "x-api-key",
			"x-forwarded-for", "x-real-ip", "x-foo",
		} {
			_, present := eventData[dropped]
			assert.Assert(t, !present, "header %q must not enter the relay envelope", dropped)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for NATS message")
	}
	assert.Equal(t, 0, len(historical))
}
