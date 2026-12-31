package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/milo-os/assistant/agentcore"
)

// sseFrame renders one Anthropic SSE event.
func sseFrame(event string, data any) string {
	b, _ := json.Marshal(data)
	return "event: " + event + "\ndata: " + string(b) + "\n\n"
}

// textStreamSSE is a full streamed text answer whose usage reports cache
// read and cache write tokens (message_start carries input+cache; the
// message_delta carries the output count).
func textStreamSSE() string {
	return strings.Join([]string{
		sseFrame("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-test",
				"content": []any{}, "stop_reason": nil,
				"usage": map[string]any{
					"input_tokens": 80, "cache_read_input_tokens": 20,
					"cache_creation_input_tokens": 15, "output_tokens": 1,
				},
			},
		}),
		sseFrame("content_block_start", map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "text", "text": ""},
		}),
		sseFrame("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": "All clear."},
		}),
		sseFrame("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}),
		sseFrame("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
			"usage": map[string]any{"output_tokens": 30},
		}),
		sseFrame("message_stop", map[string]any{"type": "message_stop"}),
	}, "")
}

// toolStreamSSE is a streamed turn that requests a tool call and stops with
// tool_use.
func toolStreamSSE() string {
	return strings.Join([]string{
		sseFrame("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id": "msg_2", "type": "message", "role": "assistant", "model": "claude-test",
				"content": []any{}, "stop_reason": nil,
				"usage": map[string]any{"input_tokens": 40, "output_tokens": 1},
			},
		}),
		sseFrame("content_block_start", map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "tool_use", "id": "toolu_1", "name": "streamco__pipeline_diagnose", "input": map[string]any{}},
		}),
		sseFrame("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": `{"id":"p-1"}`},
		}),
		sseFrame("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}),
		sseFrame("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil},
			"usage": map[string]any{"output_tokens": 12},
		}),
		sseFrame("message_stop", map[string]any{"type": "message_stop"}),
	}, "")
}

type capturedRequest struct {
	headers http.Header
	body    map[string]any
}

func fakeServer(t *testing.T, sse string, captured *capturedRequest) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured.headers = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &captured.body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, sse)
	}))
}

func drain(t *testing.T, s agentcore.StreamReader) []agentcore.StreamPart {
	t.Helper()
	defer s.Close()
	var parts []agentcore.StreamPart
	for {
		p, err := s.Recv()
		if err == io.EOF {
			return parts
		}
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		parts = append(parts, p)
	}
}

func TestStreamExtractsCacheReadAndWriteUsage(t *testing.T) {
	var cap capturedRequest
	srv := fakeServer(t, textStreamSSE(), &cap)
	defer srv.Close()

	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL})
	parts := drain(t, mustStream(t, m, agentcore.Request{
		System:   "sys",
		Messages: []agentcore.Message{agentcore.UserMessage("hi")},
	}))

	var text strings.Builder
	var finish *agentcore.StreamPart
	for i := range parts {
		switch parts[i].Kind {
		case agentcore.StreamPartTextDelta:
			text.WriteString(parts[i].Text)
		case agentcore.StreamPartStepFinish:
			finish = &parts[i]
		}
	}
	if text.String() != "All clear." {
		t.Fatalf("text = %q", text.String())
	}
	if finish == nil {
		t.Fatal("no step-finish emitted")
	}
	want := agentcore.Usage{Input: 100, Output: 30, CacheRead: 20, CacheWrite: 15}
	if finish.Usage != want {
		t.Fatalf("usage = %+v, want %+v (Input must include cache read)", finish.Usage, want)
	}
	if finish.FinishReason != agentcore.FinishStop {
		t.Fatalf("finish reason = %v", finish.FinishReason)
	}
}

func TestStreamGatewayModeSendsAttributionAndNoCredential(t *testing.T) {
	var cap capturedRequest
	srv := fakeServer(t, textStreamSSE(), &cap)
	defer srv.Close()

	// Gateway posture: no API key, base URL points at the gateway,
	// attribution headers supplied per-request.
	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL})
	drain(t, mustStream(t, m, agentcore.Request{
		Messages: []agentcore.Message{agentcore.UserMessage("hi")},
		Headers: map[string]string{
			"x-datum-project":      "demo-project",
			"x-datum-conversation": "conv-1",
			"x-datum-agent":        "patch",
		},
	}))

	if got := cap.headers.Get("x-datum-project"); got != "demo-project" {
		t.Fatalf("attribution header not forwarded: x-datum-project=%q", got)
	}
	if got := cap.headers.Get("x-datum-agent"); got != "patch" {
		t.Fatalf("x-datum-agent=%q", got)
	}
	if got := cap.headers.Get("x-api-key"); got != "" {
		t.Fatalf("no credential must be sent in gateway mode, got x-api-key=%q", got)
	}
	if got := cap.headers.Get("Authorization"); got != "" {
		t.Fatalf("no Authorization must be sent in gateway mode, got %q", got)
	}
}

func TestStreamWithAPIKeySendsCredential(t *testing.T) {
	var cap capturedRequest
	srv := fakeServer(t, textStreamSSE(), &cap)
	defer srv.Close()

	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL, APIKey: "sk-secret"})
	drain(t, mustStream(t, m, agentcore.Request{Messages: []agentcore.Message{agentcore.UserMessage("hi")}}))

	if got := cap.headers.Get("x-api-key"); got != "sk-secret" {
		t.Fatalf("x-api-key = %q, want sk-secret", got)
	}
}

func TestStreamEmitsToolCall(t *testing.T) {
	var cap capturedRequest
	srv := fakeServer(t, toolStreamSSE(), &cap)
	defer srv.Close()

	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL})
	parts := drain(t, mustStream(t, m, agentcore.Request{
		Messages: []agentcore.Message{agentcore.UserMessage("diagnose p-1")},
		Tools: []agentcore.ToolDefinition{{
			Name:        "streamco__pipeline_diagnose",
			Description: "diagnose",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`),
		}},
	}))

	var call *agentcore.ToolCall
	var finish *agentcore.StreamPart
	for i := range parts {
		switch parts[i].Kind {
		case agentcore.StreamPartToolCall:
			call = parts[i].ToolCall
		case agentcore.StreamPartStepFinish:
			finish = &parts[i]
		}
	}
	if call == nil {
		t.Fatal("no tool call emitted")
	}
	if call.ID != "toolu_1" || call.Name != "streamco__pipeline_diagnose" {
		t.Fatalf("tool call = %+v", call)
	}
	if string(call.Input) != `{"id":"p-1"}` {
		t.Fatalf("tool input = %s", call.Input)
	}
	if finish == nil || finish.FinishReason != agentcore.FinishToolCalls {
		t.Fatalf("finish = %+v", finish)
	}

	// The request body carried the tool definition to the wire.
	tools, _ := cap.body["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("want 1 tool on the wire, got %d", len(tools))
	}
}

// TestMisroutedRequestFailsLoudly pins the fix for a silent-failure mode: a
// proxy that returns HTTP 200 with a non-SSE body (HTML, or a JSON object
// because it ignored stream:true) gives the SSE parser nothing to parse,
// which surfaced as a COMPLETED, empty, zero-token turn. Any response with no
// stream events must be an error part.
func TestMisroutedRequestFailsLoudly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","content":[]}`)
	}))
	defer srv.Close()

	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL})
	s, err := m.Stream(context.Background(), agentcore.Request{
		Messages: []agentcore.Message{agentcore.UserMessage("hi")},
	})
	if err != nil {
		return // an eager error is also acceptable
	}
	defer s.Close()

	var sawError bool
	for {
		p, rerr := s.Recv()
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			sawError = true
			break
		}
		if p.Kind == agentcore.StreamPartError {
			sawError = true
			break
		}
		if p.Kind == agentcore.StreamPartStepFinish {
			t.Fatalf("misrouted request finished gracefully (usage %+v) — must error", p.Usage)
		}
	}
	if !sawError {
		t.Fatal("misrouted request produced neither an error part nor a stream error")
	}
}

func mustStream(t *testing.T, m *Model, req agentcore.Request) agentcore.StreamReader {
	t.Helper()
	s, err := m.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	return s
}

// errorServer returns an HTTP error with the given status/body/headers on every
// request, and records how many requests it saw (to prove the adapter does not
// retry internally — retry is the loop's job).
func errorServer(t *testing.T, status int, body string, headers map[string]string, hits *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
}

// streamErr drives the model and returns the terminal error the stream carries.
func streamErr(t *testing.T, m *Model) error {
	t.Helper()
	s, err := m.Stream(context.Background(), agentcore.Request{Messages: []agentcore.Message{agentcore.UserMessage("hi")}})
	if err != nil {
		return err
	}
	defer s.Close()
	for {
		p, rerr := s.Recv()
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
		if p.Kind == agentcore.StreamPartError {
			return p.Err
		}
	}
}

// TestClassifiesRetryableStatuses pins that HTTP errors surface as classified
// [agentcore.ModelError]s the loop can act on: 429/503/529 retryable, 400/401
// terminal — and that the adapter itself makes exactly one request (no hidden
// SDK retry compounding the loop's).
func TestClassifiesRetryableStatuses(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		wantClass agentcore.ErrorClass
		retryable bool
	}{
		{"rate-limited", 429, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, agentcore.ErrClassRateLimited, true},
		{"overloaded", 529, `{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`, agentcore.ErrClassOverloaded, true},
		{"unavailable", 503, `{"type":"error","error":{"type":"api_error","message":"unavailable"}}`, agentcore.ErrClassOverloaded, true},
		{"auth", 401, `{"type":"error","error":{"type":"authentication_error","message":"bad key"}}`, agentcore.ErrClassAuth, false},
		{"invalid", 400, `{"type":"error","error":{"type":"invalid_request_error","message":"nope"}}`, agentcore.ErrClassInvalidRequest, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var hits int
			srv := errorServer(t, c.status, c.body, nil, &hits)
			defer srv.Close()

			m := New(Options{ModelID: "claude-test", BaseURL: srv.URL})
			err := streamErr(t, m)
			if err == nil {
				t.Fatal("expected an error part")
			}
			var me *agentcore.ModelError
			if !errors.As(err, &me) {
				t.Fatalf("error is not a classified ModelError: %v", err)
			}
			if me.Class != c.wantClass {
				t.Fatalf("class = %v, want %v", me.Class, c.wantClass)
			}
			if me.Class.Retryable() != c.retryable {
				t.Fatalf("retryable = %v, want %v", me.Class.Retryable(), c.retryable)
			}
			if hits != 1 {
				t.Fatalf("adapter made %d requests, want exactly 1 (SDK retry must be off)", hits)
			}
		})
	}
}

// TestClassifiesContextLength pins that a length-flavored 400 is bucketed as
// context-length (terminal) and surfaces a clear, actionable message — a real
// model hits this on long histories.
func TestClassifiesContextLength(t *testing.T) {
	var hits int
	srv := errorServer(t, 400, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 250000 tokens > 200000 maximum"}}`, nil, &hits)
	defer srv.Close()

	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL})
	err := streamErr(t, m)
	var me *agentcore.ModelError
	if !errors.As(err, &me) {
		t.Fatalf("not a ModelError: %v", err)
	}
	if me.Class != agentcore.ErrClassContextLength {
		t.Fatalf("class = %v, want context-length", me.Class)
	}
	if me.Class.Retryable() {
		t.Fatal("context-length must be terminal")
	}
	if !strings.Contains(err.Error(), "context window") {
		t.Fatalf("message should be actionable, got %q", err.Error())
	}
}

// TestClassifyHonorsRetryAfterHeader pins that a Retry-After on a 429 is parsed
// onto the classified error so the loop can honor the server's pacing.
func TestClassifyHonorsRetryAfterHeader(t *testing.T) {
	var hits int
	srv := errorServer(t, 429, `{"type":"error","error":{"type":"rate_limit_error","message":"slow"}}`,
		map[string]string{"Retry-After": "7"}, &hits)
	defer srv.Close()

	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL})
	err := streamErr(t, m)
	var me *agentcore.ModelError
	if !errors.As(err, &me) {
		t.Fatalf("not a ModelError: %v", err)
	}
	if me.RetryAfter != 7*time.Second {
		t.Fatalf("RetryAfter = %v, want 7s", me.RetryAfter)
	}
}

// TestClassifyPassesThroughCancellation pins that a context cancellation or
// deadline expiry is NOT wrapped into a retryable [agentcore.ModelError]: it is
// returned unchanged so the loop ends the run as canceled rather than retrying
// a dead request. (classify is exercised directly — the concrete cancellation
// error the SDK surfaces on an aborted request is context.Canceled/Deadline.)
func TestClassifyPassesThroughCancellation(t *testing.T) {
	for _, cancelErr := range []error{context.Canceled, context.DeadlineExceeded} {
		got := classify(cancelErr, nil)
		if !errors.Is(got, cancelErr) {
			t.Fatalf("classify(%v) = %v, want the cancellation passed through", cancelErr, got)
		}
		var me *agentcore.ModelError
		if errors.As(got, &me) {
			t.Fatalf("cancellation must not become a ModelError, got class %v", me.Class)
		}
	}
	// A wrapped cancellation is also recognized (SDKs wrap the context error).
	if _, isModelErr := classify(fmt.Errorf("do request: %w", context.Canceled), nil).(*agentcore.ModelError); isModelErr {
		t.Fatal("a wrapped cancellation must not be classified as a retryable ModelError")
	}
}

func TestClassifiesErrorsReportedInsideAStream(t *testing.T) {
	cases := []struct {
		name string
		body string
		want agentcore.ErrorClass
	}{
		{"too long", `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 250000 tokens > 200000 maximum"}}`, agentcore.ErrClassContextLength},
		{"input plus output too long", inputPlusOutputTooLong, agentcore.ErrClassContextLength},
		{"rate limit", `{"type":"error","error":{"type":"rate_limit_error","message":"maximum input tokens per minute reached"}}`, agentcore.ErrClassUpstream},
		{"unrelated", `{"type":"error","error":{"type":"api_error","message":"private words"}}`, agentcore.ErrClassUpstream},
		{"text, not an object", `"private words"`, agentcore.ErrClassUpstream},
		{"list, not an object", `["private words"]`, agentcore.ErrClassUpstream},
		{"text, too long", `"prompt is too long"`, agentcore.ErrClassContextLength},
		{"not JSON", `private words`, agentcore.ErrClassUpstream},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var hits int
			srv := errorServer(t, 200, "event: error\ndata: "+c.body+"\n\n", map[string]string{"Content-Type": "text/event-stream"}, &hits)
			defer srv.Close()

			err := streamErr(t, New(Options{ModelID: "claude-test", BaseURL: srv.URL}))
			var me *agentcore.ModelError
			if !errors.As(err, &me) {
				t.Fatalf("not a ModelError: %v", err)
			}
			if me.Class != c.want {
				t.Fatalf("class = %v, want %v", me.Class, c.want)
			}
			if tooLong := strings.Contains(err.Error(), "context window"); tooLong != (c.want == agentcore.ErrClassContextLength) {
				t.Fatalf("unexpected advice in %q", err.Error())
			}
			if strings.Contains(err.Error(), "private words") {
				t.Fatalf("error text repeats the provider: %q", err.Error())
			}
		})
	}
}

func notTooLong() map[string]string {
	return map[string]string{
		"output limit":  `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens: 100000 > 8192, which is the maximum allowed number of output tokens"}}`,
		"Gemini output": `{"error":{"message":"max_tokens is above the maximum number of tokens allowed for output (65536)","code":400}}`,
		"quota":         `{"error":{"message":"You exceeded your current quota, please check the maximum tokens on your plan","type":"insufficient_quota","code":"insufficient_quota"}}`,
		"tokens/minute": `{"error":{"message":"Rate limit reached: maximum tokens per minute (TPM) for this context length","type":"tokens","code":"rate_limit_exceeded"}}`,
		"throttling":    `{"error":{"message":"Too many tokens, the maximum was reached","type":"ThrottlingException"}}`,
	}
}

func TestOrdinaryFailuresAreNotTooLong(t *testing.T) {
	for name, body := range notTooLong() {
		for _, status := range []int{200, 400} {
			t.Run(fmt.Sprintf("%s %d", name, status), func(t *testing.T) {
				headers, reply, want := map[string]string(nil), body, agentcore.ErrClassInvalidRequest
				if status == 200 {
					headers = map[string]string{"Content-Type": "text/event-stream"}
					reply = "event: error\ndata: " + body + "\n\n"
					want = agentcore.ErrClassUpstream
				}
				var hits int
				srv := errorServer(t, status, reply, headers, &hits)
				defer srv.Close()

				err := streamErr(t, New(Options{ModelID: "m", BaseURL: srv.URL}))
				var me *agentcore.ModelError
				if !errors.As(err, &me) || me.Provider == nil {
					t.Fatalf("no provider failure on %v", err)
				}
				if me.Class != want {
					t.Fatalf("class = %v, want %v", me.Class, want)
				}
			})
		}
	}
}

func TestStreamErrorTextIsFixed(t *testing.T) {
	for name, sse := range map[string]string{
		"malformed event":  "event: message_start\ndata: private words\n\n",
		"unexpected event": "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":7,\"delta\":{\"type\":\"text_delta\",\"text\":\"private words\"}}\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			var hits int
			srv := errorServer(t, 200, sse, map[string]string{"Content-Type": "text/event-stream"}, &hits)
			defer srv.Close()

			err := streamErr(t, New(Options{ModelID: "m", BaseURL: srv.URL}))
			if err == nil || err.Error() != "Anthropic API error while streaming" {
				t.Fatalf("error text = %v", err)
			}
		})
	}
}

func TestDescribesRejectionsWithoutTheProvidersWords(t *testing.T) {
	const providerWords = "private words"
	for name, body := range map[string]string{
		"error object":  `{"type":"error","error":{"type":"invalid_request_error","message":"private words"}}`,
		"error as text": `{"error":"private words"}`,
		"text":          `"private words"`,
		"not JSON":      `private words`,
	} {
		t.Run(name, func(t *testing.T) {
			var hits int
			srv := errorServer(t, 400, body, map[string]string{"Request-Id": "req_011CSHoEeqs5C35K2UUqR7Fy"}, &hits)
			defer srv.Close()

			err := streamErr(t, New(Options{ModelID: "m", BaseURL: srv.URL}))
			var me *agentcore.ModelError
			if !errors.As(err, &me) || me.Provider == nil {
				t.Fatalf("no provider failure on %v", err)
			}
			if p := me.Provider; p.RequestID != "req_011CSHoEeqs5C35K2UUqR7Fy" || p.Status != 400 || p.MessageLength != len(providerWords) {
				t.Fatalf("failure = %+v", *p)
			}
			if err.Error() != "Anthropic API error: 400 Bad Request" {
				t.Fatalf("error text = %q", err.Error())
			}
		})
	}
}

const inputPlusOutputTooLong = `{"type":"error","error":{"type":"invalid_request_error","message":"input length and ` + "`max_tokens`" + ` exceed context limit: 197000 + 8192 > 200000, decrease input length or ` + "`max_tokens`" + ` and try again"}}`

func TestInputPlusOutputTooLong(t *testing.T) {
	var hits int
	srv := errorServer(t, 400, inputPlusOutputTooLong, nil, &hits)
	defer srv.Close()

	err := streamErr(t, New(Options{ModelID: "m", BaseURL: srv.URL}))
	var me *agentcore.ModelError
	if !errors.As(err, &me) || me.Class != agentcore.ErrClassContextLength {
		t.Fatalf("not classified as context-length: %v", err)
	}
}

// The gateway token is a projected ServiceAccount token the kubelet rewrites in
// place, so the second request must carry a token written after construction.
func TestStreamGatewayModeTokenFileRereadPerRequest(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("first-token\n"), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}

	var cap capturedRequest
	srv := fakeServer(t, textStreamSSE(), &cap)
	defer srv.Close()

	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL, TokenFile: tokenPath, AllowInsecureCredentialForwarding: true})

	drain(t, mustStream(t, m, agentcore.Request{Messages: []agentcore.Message{agentcore.UserMessage("hello")}}))
	if got := cap.headers.Get("Authorization"); got != "Bearer first-token" {
		t.Fatalf("first request Authorization=%q, want %q", got, "Bearer first-token")
	}
	if got := cap.headers.Get("x-api-key"); got != "" {
		t.Fatalf("a gateway token is not a model credential, got x-api-key=%q", got)
	}

	if err := os.WriteFile(tokenPath, []byte("second-token\n"), 0o600); err != nil {
		t.Fatalf("rotate token: %v", err)
	}

	drain(t, mustStream(t, m, agentcore.Request{Messages: []agentcore.Message{agentcore.UserMessage("again")}}))
	if got := cap.headers.Get("Authorization"); got != "Bearer second-token" {
		t.Fatalf("after rotation Authorization=%q, want %q", got, "Bearer second-token")
	}
}

func TestStreamGatewayModeTokenFileUnreadable(t *testing.T) {
	var cap capturedRequest
	srv := fakeServer(t, textStreamSSE(), &cap)
	defer srv.Close()

	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL, TokenFile: filepath.Join(t.TempDir(), "absent")})

	parts := drain(t, mustStream(t, m, agentcore.Request{Messages: []agentcore.Message{agentcore.UserMessage("hello")}}))
	if len(parts) == 0 {
		t.Fatal("want a terminal error part, got no parts")
	}
	last := parts[len(parts)-1]
	if last.Kind != agentcore.StreamPartError || last.Err == nil {
		t.Fatalf("last part = %+v, want a StreamPartError carrying an error", last)
	}
	if !strings.Contains(last.Err.Error(), "reading gateway token") {
		t.Fatalf("err = %v, want it to name the unreadable token file", last.Err)
	}
	if cap.headers != nil {
		t.Error("no request should have been sent without a token")
	}
}

func cacheMarked(v any) bool {
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	cc, ok := m["cache_control"].(map[string]any)
	return ok && cc["type"] == "ephemeral"
}

func lastBlock(t *testing.T, list any) any {
	t.Helper()
	items, ok := list.([]any)
	if !ok || len(items) == 0 {
		t.Fatalf("want a non-empty list, got %#v", list)
	}
	return items[len(items)-1]
}

func countMarked(list any) int {
	items, _ := list.([]any)
	n := 0
	for _, item := range items {
		if cacheMarked(item) {
			n++
		}
	}
	return n
}

func TestStreamMarksCacheBreakpoints(t *testing.T) {
	var cap capturedRequest
	srv := fakeServer(t, textStreamSSE(), &cap)
	defer srv.Close()

	schema := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}}}`)
	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL, CachePrompts: true})
	drain(t, mustStream(t, m, agentcore.Request{
		System: "sys",
		Tools: []agentcore.ToolDefinition{
			{Name: "first", InputSchema: schema},
			{Name: "second", InputSchema: schema},
		},
		Messages: []agentcore.Message{
			agentcore.UserMessage("diagnose p-1"),
			{Role: agentcore.RoleAssistant, Content: []agentcore.ContentPart{
				agentcore.TextPart("checking"),
				{Kind: agentcore.ContentToolCall, ToolCall: &agentcore.ToolCall{ID: "tc-1", Name: "first", Input: json.RawMessage(`{"id":"p-1"}`)}},
			}},
			{Role: agentcore.RoleTool, Content: []agentcore.ContentPart{
				{Kind: agentcore.ContentToolResult, ToolResult: &agentcore.ToolResult{ToolCallID: "tc-1", Name: "first", Content: "lagging"}},
			}},
		},
	}))

	tools := cap.body["tools"]
	if !cacheMarked(lastBlock(t, tools)) || countMarked(tools) != 1 {
		t.Errorf("want only the last tool marked, got %v", tools)
	}
	if !cacheMarked(lastBlock(t, cap.body["system"])) {
		t.Errorf("want the system prompt marked, got %v", cap.body["system"])
	}

	messages, _ := cap.body["messages"].([]any)
	for i, msg := range messages {
		content := msg.(map[string]any)["content"]
		want := 0
		if i == len(messages)-1 {
			want = 1
			if !cacheMarked(lastBlock(t, content)) {
				t.Errorf("want the final block of the last message marked, got %v", content)
			}
		}
		if got := countMarked(content); got != want {
			t.Errorf("message %d: %d marked blocks, want %d", i, got, want)
		}
	}
}

// Notes that change every turn must not change the block the cache mark is on.
func TestStreamKeepsTurnNotesOutOfTheCachedSystemPrompt(t *testing.T) {
	var cap capturedRequest
	srv := fakeServer(t, textStreamSSE(), &cap)
	defer srv.Close()

	req := agentcore.Request{System: "sys", TurnNotes: "note", Messages: []agentcore.Message{agentcore.UserMessage("hi")}}
	for cached, want := range map[bool]string{
		true:  `[{"cache_control":{"type":"ephemeral"},"text":"sys","type":"text"},{"text":"note","type":"text"}]`,
		false: `[{"text":"sys\n\nnote","type":"text"}]`,
	} {
		drain(t, mustStream(t, New(Options{ModelID: "claude-test", BaseURL: srv.URL, CachePrompts: cached}), req))
		got, err := json.Marshal(cap.body["system"])
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("CachePrompts=%v: system = %s, want %s", cached, got, want)
		}
	}
}

func TestStreamDoesNotCacheOneOffMessages(t *testing.T) {
	var cap capturedRequest
	srv := fakeServer(t, textStreamSSE(), &cap)
	defer srv.Close()

	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL, CachePrompts: true})
	drain(t, mustStream(t, m, agentcore.Request{System: "sys", OneOff: true, Messages: []agentcore.Message{agentcore.UserMessage("hi")}}))

	messages, _ := cap.body["messages"].([]any)
	if n := countMarked(lastBlock(t, messages).(map[string]any)["content"]); n != 0 {
		t.Errorf("a one-off request marked its messages: %v", messages)
	}
	if !cacheMarked(lastBlock(t, cap.body["system"])) {
		t.Errorf("want the system prompt still marked, got %v", cap.body["system"])
	}
}

func TestStreamCachesWithoutToolsOrSystem(t *testing.T) {
	var cap capturedRequest
	srv := fakeServer(t, textStreamSSE(), &cap)
	defer srv.Close()

	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL, CachePrompts: true})
	drain(t, mustStream(t, m, agentcore.Request{Messages: []agentcore.Message{agentcore.UserMessage("hi")}}))

	if _, ok := cap.body["tools"]; ok {
		t.Errorf("no tools were given, got %v", cap.body["tools"])
	}
	if _, ok := cap.body["system"]; ok {
		t.Errorf("no system prompt was given, got %v", cap.body["system"])
	}
	messages, _ := cap.body["messages"].([]any)
	if !cacheMarked(lastBlock(t, lastBlock(t, messages).(map[string]any)["content"])) {
		t.Errorf("want the only message marked, got %v", messages)
	}
}

// The API refuses cache_control on an empty text block, so a marker there would
// turn a request about empty input into a confusing cache error.
func TestStreamSkipsCacheMarkOnEmptyText(t *testing.T) {
	var cap capturedRequest
	srv := fakeServer(t, textStreamSSE(), &cap)
	defer srv.Close()

	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL, CachePrompts: true})
	drain(t, mustStream(t, m, agentcore.Request{Messages: []agentcore.Message{agentcore.UserMessage("")}}))

	messages, _ := cap.body["messages"].([]any)
	if countMarked(lastBlock(t, messages).(map[string]any)["content"]) != 0 {
		t.Errorf("an empty text block must not be marked, got %v", messages)
	}
}

// A plaintext gateway is refused before the Authorization header is set. The
// adapter reports it as a terminal error part, and no request reaches the
// server.
func TestStreamGatewayModeTokenFileRefusesPlaintext(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("secret-token\n"), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}

	var cap capturedRequest
	srv := fakeServer(t, textStreamSSE(), &cap)
	defer srv.Close()

	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL, TokenFile: tokenPath})
	parts := drain(t, mustStream(t, m, agentcore.Request{Messages: []agentcore.Message{agentcore.UserMessage("hello")}}))
	if len(parts) == 0 {
		t.Fatal("want a terminal error part, got no parts")
	}
	last := parts[len(parts)-1]
	if last.Kind != agentcore.StreamPartError || last.Err == nil {
		t.Fatalf("last part = %+v, want a StreamPartError carrying an error", last)
	}
	// The adapter keeps transport errors' text, so the refusal reaches the log.
	if !strings.Contains(last.Err.Error(), "https") {
		t.Fatalf("err = %v, want an https refusal", last.Err)
	}
	if strings.Contains(last.Err.Error(), "secret-token") {
		t.Fatalf("refusal leaked the token: %v", last.Err)
	}
	if cap.headers != nil {
		t.Fatal("a refused request still reached the gateway")
	}
}

// An https gateway that redirects to plaintext must not be followed: the client
// would carry the token with it.
func TestStreamGatewayModeTokenFileRefusesDowngradeRedirect(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("secret-token\n"), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}

	var cap capturedRequest
	plain := fakeServer(t, textStreamSSE(), &cap)
	defer plain.Close()
	var gotAuth string
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		http.Redirect(w, r, plain.URL+"/v1/messages", http.StatusTemporaryRedirect)
	}))
	defer secure.Close()

	// The adapter clones the default transport at construction, so this is how
	// it comes to trust the test server without an HTTPClient override, which
	// would replace the redirect policy under test.
	original := http.DefaultTransport
	http.DefaultTransport = secure.Client().Transport
	defer func() { http.DefaultTransport = original }()

	m := New(Options{ModelID: "claude-test", BaseURL: secure.URL, TokenFile: tokenPath})
	// The adapter fixes the text of a failure that has a response, so the
	// refusal is told apart by what each server saw.
	if err := streamErr(t, m); err == nil {
		t.Fatal("want an error from the refused redirect")
	}
	if gotAuth != "Bearer secret-token" {
		t.Fatalf("https Authorization = %q, want the token", gotAuth)
	}
	if cap.headers != nil {
		t.Fatal("the redirect to plaintext was followed")
	}
}

func TestStreamSendsNoCacheMarksByDefault(t *testing.T) {
	var cap capturedRequest
	srv := fakeServer(t, textStreamSSE(), &cap)
	defer srv.Close()

	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL})
	drain(t, mustStream(t, m, agentcore.Request{
		System:   "sys",
		Tools:    []agentcore.ToolDefinition{{Name: "first", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		Messages: []agentcore.Message{agentcore.UserMessage("hi")},
	}))

	body, err := json.Marshal(cap.body)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "cache_control") {
		t.Errorf("caching is opt-in, got %s", body)
	}
}

type namedTool string

func (n namedTool) Definition() agentcore.ToolDefinition {
	return agentcore.ToolDefinition{Name: string(n), InputSchema: json.RawMessage(`{"type":"object"}`)}
}

func (namedTool) Execute(context.Context, json.RawMessage) (string, error) { return "", nil }

// A cache read needs the later request to repeat the earlier one exactly up to
// a marked block, so everything the first turn marked must come back unchanged.
func TestStreamLaterTurnRepeatsTheCachedPrefix(t *testing.T) {
	var cap capturedRequest
	srv := fakeServer(t, textStreamSSE(), &cap)
	defer srv.Close()

	tools := agentcore.ToolSet{}
	for _, name := range []string{"c", "a", "e", "b", "d", "f", "g", "h"} {
		tools[name] = namedTool(name)
	}
	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL, CachePrompts: true})
	send := func(messages ...agentcore.Message) map[string]any {
		drain(t, mustStream(t, m, agentcore.Request{System: "sys", Tools: tools.Definitions(), Messages: messages}))
		return cap.body
	}
	asJSON := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(b), `"cache_control":{"type":"ephemeral"},`, "")
	}

	question := agentcore.UserMessage("first question")
	answer := agentcore.Message{Role: agentcore.RoleAssistant, Content: []agentcore.ContentPart{agentcore.TextPart("answer")}}
	first := send(question)
	second := send(question, answer, agentcore.UserMessage("second question"))

	for _, field := range []string{"tools", "system"} {
		if got, want := asJSON(second[field]), asJSON(first[field]); got != want {
			t.Errorf("%s changed between turns:\n got %s\nwant %s", field, got, want)
		}
	}
	got, want := second["messages"].([]any)[0], first["messages"].([]any)[0]
	if asJSON(got) != asJSON(want) {
		t.Errorf("the earlier turn changed:\n got %s\nwant %s", asJSON(got), asJSON(want))
	}
}

// The gateway holds the model credential, so nothing the SDK finds in the
// environment may reach it.
func TestStreamGatewayModeIgnoresEnvironmentCredentials(t *testing.T) {
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "from-the-environment")
	t.Setenv("ANTHROPIC_API_KEY", "")

	var cap capturedRequest
	srv := fakeServer(t, textStreamSSE(), &cap)
	defer srv.Close()

	m := New(Options{ModelID: "claude-test", BaseURL: srv.URL})
	drain(t, mustStream(t, m, agentcore.Request{Messages: []agentcore.Message{agentcore.UserMessage("hi")}}))

	if got := cap.headers.Get("Authorization"); got != "" {
		t.Errorf("Authorization = %q, want none", got)
	}
	if got := cap.headers.Get("x-api-key"); got != "" {
		t.Errorf("x-api-key = %q, want none", got)
	}
}

func TestStreamFullToolSchemas(t *testing.T) {
	var cap capturedRequest
	srv := fakeServer(t, textStreamSSE(), &cap)
	defer srv.Close()

	schema := `{"$defs":{"ref":{"type":"string"}},"additionalProperties":false,"properties":{"id":{"$ref":"#/$defs/ref"}},"required":["id"],"type":"object"}`
	for full, want := range map[bool]string{
		true:  schema,
		false: `{"properties":{"id":{"$ref":"#/$defs/ref"}},"required":["id"],"type":"object"}`,
	} {
		m := New(Options{ModelID: "claude-test", BaseURL: srv.URL, FullToolSchemas: full})
		drain(t, mustStream(t, m, agentcore.Request{
			Tools:    []agentcore.ToolDefinition{{Name: "lookup", InputSchema: json.RawMessage(schema)}},
			Messages: []agentcore.Message{agentcore.UserMessage("hi")},
		}))
		got, err := json.Marshal(lastBlock(t, cap.body["tools"]).(map[string]any)["input_schema"])
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("FullToolSchemas=%v: schema = %s, want %s", full, got, want)
		}
	}
}
