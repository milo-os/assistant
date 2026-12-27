package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/milo-os/assistant/internal/agentwiring"
	"github.com/milo-os/assistant/internal/config"
	"github.com/milo-os/assistant/internal/logger"
)

func TestContinueAfterACutOffReply(t *testing.T) {
	type message struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	}
	const cutOff = "This reply was cut off because it reached the length limit"

	var requests [][]message
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		requests = append(requests, body.Messages)
		text, finish := "The first half", "length"
		if len(requests)%2 == 0 {
			text, finish = " and the second half", "stop"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, `data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":%q},"finish_reason":null}]}`+"\n\n", text)
		_, _ = fmt.Fprintf(w, `data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":%q}]}`+"\n\ndata: [DONE]\n\n", finish)
	}))
	defer model.Close()

	cfg, err := config.Load(config.MapGetenv(map[string]string{
		"MODEL_MODE":                "gateway",
		"GATEWAY_URL":               model.URL,
		"AUTHN_TOKENREVIEW_API_URL": "https://control-plane.test",
		"AUTHZ_SAR_API_URL":         "https://control-plane.test",

		"ALLOW_INSECURE_CREDENTIAL_FORWARDING": "true",
	}))
	if err != nil {
		t.Fatal(err)
	}
	runner, _, stop, err := agentwiring.NewRunner(t.Context(), cfg, logger.Silent(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	srv := newRecordingChatServer(t, runner)

	web := func(text string) string {
		var shown strings.Builder
		frames := readChatFrames(t, postChatStream(t, srv, goodToken, "web-1", project, map[string]any{"text": text}))
		for _, f := range frames {
			if f.Type == "text_delta" {
				shown.WriteString(f.Text)
			}
		}
		if last := frames[len(frames)-1]; last.Type != "done" || last.State != "completed" {
			t.Fatalf("last frame = %+v", last)
		}
		return shown.String()
	}
	a2aClient := func(text string) string {
		params := sendMessageParams(project, text)
		params["message"].(map[string]any)["contextId"] = "a2a-1"
		res := rpc(t, srv, goodToken, methodSendMessage, params, 1)
		defer func() { _ = res.Body.Close() }()
		raw, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "TASK_STATE_COMPLETED") {
			t.Fatalf("task = %s", raw)
		}
		return string(raw)
	}

	for name, send := range map[string]func(string) string{"web": web, "a2a": a2aClient} {
		t.Run(name, func(t *testing.T) {
			requests = nil
			if shown := send("tell me everything"); !strings.Contains(shown, "The first half") || !strings.Contains(shown, cutOff) {
				t.Fatalf("shown = %q", shown)
			}
			if shown := send("continue"); !strings.Contains(shown, "and the second half") || strings.Contains(shown, cutOff) {
				t.Fatalf("shown = %q", shown)
			}
			if len(requests) != 2 {
				t.Fatalf("got %d model calls, want 2", len(requests))
			}
			replay, err := json.Marshal(requests[1][1:])
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"tell me everything", "The first half", "continue"} {
				if !strings.Contains(string(replay), want) {
					t.Fatalf("the model did not see %q: %s", want, replay)
				}
			}
			if strings.Contains(string(replay), "cut off") {
				t.Fatalf("the model saw the notice: %s", replay)
			}
		})
	}
}
