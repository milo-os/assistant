package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/milo-os/assistant/agentcore"
	"github.com/milo-os/assistant/agentcore/anthropic"
	"github.com/milo-os/assistant/agentcore/openaicompat"
)

func TestProviderTextStaysOutOfLogsTracesAndChat(t *testing.T) {
	const words = "zebra"
	body, err := json.Marshal(map[string]any{"type": "error", "error": map[string]any{
		"type": words, "code": words, "param": words, "message": "Unsupported value " + words,
	}})
	if err != nil {
		t.Fatal(err)
	}
	openAI := func(url string) agentcore.Model {
		return openaicompat.New(openaicompat.Options{ModelID: "m", BaseURL: url})
	}
	claude := func(url string) agentcore.Model {
		return anthropic.New(anthropic.Options{ModelID: "m", BaseURL: url})
	}
	cases := []struct {
		name     string
		model    func(string) agentcore.Model
		status   int
		reply    string
		retrying []bool
		shown    string
	}{
		{"openai", openAI, 400, string(body), []bool{false}, "OpenAI API error: 400 Bad Request"},
		{"openai retried", openAI, 429, string(body), []bool{true, false}, "OpenAI API error: 429 Too Many Requests"},
		{"openai stream", openAI, 200, "data: " + string(body) + "\n\n", []bool{false}, "OpenAI API error while streaming"},
		{"openai stream cut, retried", openAI, 200, `data: {"error":{"message":"zebra: unexpected EOF"}}` + "\n\n", []bool{true, false}, "OpenAI API error while streaming"},
		{"anthropic", claude, 400, string(body), []bool{false}, "Anthropic API error: 400 Bad Request"},
		{"anthropic stream", claude, 200, "event: error\ndata: " + string(body) + "\n\n", []bool{false}, "Anthropic API error while streaming"},
		{"anthropic stream text", claude, 200, "event: error\ndata: \"" + words + "\"\n\n", []bool{false}, "Anthropic API error while streaming"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spansBefore := len(globalRecorder.Ended())

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if c.status == http.StatusOK {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.reply)
			}))
			defer srv.Close()

			var logs bytes.Buffer
			conv := New(Deps{
				Model:          c.model(srv.URL),
				ModelMode:      "mock",
				Emitter:        noopEmitter(),
				Logger:         slog.New(slog.NewJSONHandler(&logs, nil)),
				MaxRetries:     1,
				RetryBaseDelay: time.Millisecond,
			})
			stream := conv.Run(context.Background(), Params{UserText: "hi", ProjectName: "demo-project", ContextID: "ctx-1", TaskID: "task-1"})
			drainEvents(t, stream)

			if got := stream.Result().Error; got != c.shown {
				t.Fatalf("shown = %q, want %q", got, c.shown)
			}
			if strings.Contains(logs.String(), words) {
				t.Fatalf("log repeats the provider: %s", logs.String())
			}
			spans := globalRecorder.Ended()[spansBefore:]
			if len(spans) == 0 {
				t.Fatal("no span recorded")
			}
			for _, span := range spans {
				recorded := span.Status().Description
				for _, event := range span.Events() {
					for _, attr := range event.Attributes {
						recorded += attr.Value.Emit()
					}
				}
				if strings.Contains(recorded, words) {
					t.Fatalf("span %s repeats the provider: %s", span.Name(), recorded)
				}
			}

			events := modelFailures(logs.String())
			if len(events) != len(c.retrying) {
				t.Fatalf("got %d events, want %d: %s", len(events), len(c.retrying), logs.String())
			}
			for i, event := range events {
				if event["retrying"] != c.retrying[i] || event["status"] != float64(c.status) || event["modelId"] != "m" ||
					event["projectName"] != "demo-project" || event["contextId"] != "ctx-1" || event["taskId"] != "task-1" ||
					event["messageLength"] == float64(0) {
					t.Fatalf("event = %v", event)
				}
			}
		})
	}
}

func modelFailures(logs string) []map[string]any {
	var events []map[string]any
	for _, line := range strings.Split(logs, "\n") {
		var event map[string]any
		if json.Unmarshal([]byte(line), &event) == nil && event["msg"] == "agent.model.call_failed" {
			events = append(events, event)
		}
	}
	return events
}
