package anthropic

import (
	"strings"
	"testing"

	"github.com/milo-os/assistant/agentcore"
)

func TestStopReasonsReachTheLoop(t *testing.T) {
	for stop, want := range map[string]agentcore.FinishReason{
		`"end_turn"`:                      agentcore.FinishStop,
		`"stop_sequence"`:                 agentcore.FinishStop,
		`"max_tokens"`:                    agentcore.FinishLength,
		`"model_context_window_exceeded"`: agentcore.FinishContextLength,
		`"refusal"`:                       agentcore.FinishUnknown,
		`null`:                            agentcore.FinishUnknown,
	} {
		t.Run(stop, func(t *testing.T) {
			var cap capturedRequest
			srv := fakeServer(t, strings.Replace(textStreamSSE(), `"stop_reason":"end_turn"`, `"stop_reason":`+stop, 1), &cap)
			defer srv.Close()
			parts := drain(t, mustStream(t, New(Options{ModelID: "claude-test", BaseURL: srv.URL}), agentcore.Request{
				Messages: []agentcore.Message{agentcore.UserMessage("hi")},
			}))
			last := parts[len(parts)-1]
			if last.Kind != agentcore.StreamPartStepFinish || last.FinishReason != want {
				t.Fatalf("ended with %v %q, want %q", last.Kind, last.FinishReason, want)
			}
		})
	}
}
