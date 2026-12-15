package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/milo-os/assistant/internal/logger"
	appmetrics "github.com/milo-os/assistant/internal/metrics"
	"github.com/milo-os/assistant/internal/ratelimit"
)

func newRateLimitedServer(t *testing.T, limit int) *httptest.Server {
	t.Helper()
	authn, authz := testAuth()
	metrics := appmetrics.New()
	app := New(Deps{
		Config:        testConfig(t),
		Logger:        logger.Silent(),
		Authenticator: authn,
		Authorizer:    authz,
		Runner:        fakeRunner{},
		Metrics:       metrics,
		ChatLimiter:   ratelimit.New(ratelimit.NewMemoryStore(), limit, 24*time.Hour, logger.Silent(), metrics),
	})
	srv := httptest.NewServer(app)
	t.Cleanup(srv.Close)
	return srv
}

func assertTooManyRequests(t *testing.T, res *http.Response) {
	t.Helper()
	defer res.Body.Close()
	if res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", res.StatusCode)
	}
	seconds, err := strconv.Atoi(res.Header.Get("Retry-After"))
	if err != nil || seconds < 1 {
		t.Errorf("Retry-After = %q, want a positive number of seconds", res.Header.Get("Retry-After"))
	}
	var body map[string]string
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatalf("decode 429 body: %v", err)
	}
	if !strings.Contains(body["error"], "Too many chat requests") {
		t.Errorf("error = %q", body["error"])
	}
}

func TestChatStream_429PastTheRateLimit(t *testing.T) {
	srv := newRateLimitedServer(t, 1)

	first := postChatStream(t, srv, goodToken, "c1", project, map[string]any{"text": "hi"})
	if first.StatusCode != http.StatusOK {
		t.Fatalf("first turn status = %d, want 200", first.StatusCode)
	}
	readChatFrames(t, first)

	assertTooManyRequests(t, postChatStream(t, srv, goodToken, "c1", project, map[string]any{"text": "again"}))
}

func TestChatStream_RefusedRequestsDoNotCount(t *testing.T) {
	srv := newRateLimitedServer(t, 1)

	for range 3 {
		res := postChatStream(t, srv, wrongToken, "c1", project, map[string]any{"text": "hi"})
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", res.StatusCode)
		}
	}
	res := postChatStream(t, srv, wrongToken, "c1", "other-project", map[string]any{"text": "hi"})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("first authorized turn status = %d, want 200", res.StatusCode)
	}
	readChatFrames(t, res)
}

func TestA2A_429PastTheRateLimit(t *testing.T) {
	srv := newRateLimitedServer(t, 1)

	sent := decodeRPC(t, rpc(t, srv, goodToken, "SendMessage", sendMessageParams(project, "hi"), "s"))
	taskID := sent.task(t).ID

	assertTooManyRequests(t, rpc(t, srv, goodToken, "SendStreamingMessage", sendMessageParams(project, "again"), "s2"))

	got := decodeRPC(t, rpc(t, srv, goodToken, "GetTask", map[string]any{"id": string(taskID)}, "g"))
	if got.Error != nil {
		t.Fatalf("GetTask was limited with the turns: %+v", got.Error)
	}
}

func TestRateLimit_SharedAcrossChatAndA2A(t *testing.T) {
	srv := newRateLimitedServer(t, 1)

	res := postChatStream(t, srv, goodToken, "c1", project, map[string]any{"text": "hi"})
	readChatFrames(t, res)

	assertTooManyRequests(t, rpc(t, srv, goodToken, "SendMessage", sendMessageParams(project, "again"), "s"))
}

func TestRateLimit_RefusalsOnMetrics(t *testing.T) {
	srv := newRateLimitedServer(t, 1)

	readChatFrames(t, postChatStream(t, srv, goodToken, "c1", project, map[string]any{"text": "hi"}))
	postChatStream(t, srv, goodToken, "c1", project, map[string]any{"text": "again"}).Body.Close()

	res, err := srv.Client().Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(body), `assistant_chat_rate_limited_total{route="chat"} 1`) {
		t.Errorf("/metrics is missing the refused turn:\n%s", body)
	}
}
