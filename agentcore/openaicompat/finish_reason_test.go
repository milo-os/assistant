package openaicompat

import (
	"strings"
	"testing"

	"github.com/milo-os/assistant/agentcore"
)

func TestFinishReasonsReachTheLoop(t *testing.T) {
	for finish, want := range map[string]agentcore.FinishReason{
		`"stop"`:           agentcore.FinishStop,
		`"length"`:         agentcore.FinishLength,
		`"content_filter"`: agentcore.FinishUnknown,
		`null`:             agentcore.FinishUnknown,
	} {
		t.Run(finish, func(t *testing.T) {
			var cap capture
			srv := server(t, strings.Replace(textSSE(), `"finish_reason":"stop"`, `"finish_reason":`+finish, 1), &cap)
			defer srv.Close()
			stream, err := New(Options{ModelID: "m", BaseURL: srv.URL}).Stream(t.Context(), agentcore.Request{
				Messages: []agentcore.Message{agentcore.UserMessage("hi")},
			})
			if err != nil {
				t.Fatal(err)
			}
			parts := drain(t, stream)
			last := parts[len(parts)-1]
			if last.Kind != agentcore.StreamPartStepFinish || last.FinishReason != want {
				t.Fatalf("ended with %v %q, want %q", last.Kind, last.FinishReason, want)
			}
		})
	}
}
