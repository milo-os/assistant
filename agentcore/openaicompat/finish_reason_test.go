package openaicompat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/milo-os/assistant/agentcore"
)

func TestFinishReasonsReachTheLoop(t *testing.T) {
	for finish, want := range map[string]agentcore.FinishReason{
		`"stop"`:           agentcore.FinishStop,
		`"length"`:         agentcore.FinishLength,
		`"content_filter"`: agentcore.FinishUnknown,

		`"context_window_exceeded"`:       agentcore.FinishContextLength,
		`"model_context_window_exceeded"`: agentcore.FinishContextLength,
		`null`:                            agentcore.FinishUnknown,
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

type countingTool struct{ inputs []string }

func (*countingTool) Definition() agentcore.ToolDefinition {
	return agentcore.ToolDefinition{Name: "streamco__pipeline_diagnose", InputSchema: json.RawMessage(`{"type":"object"}`)}
}

func (c *countingTool) Execute(_ context.Context, input json.RawMessage) (string, error) {
	c.inputs = append(c.inputs, string(input))
	return "ok", nil
}

func TestToolCallRunsWhenALaterChunkHasNoFinishReason(t *testing.T) {
	for name, finish := range map[string]any{"null": nil, "empty": ""} {
		t.Run(name, func(t *testing.T) {
			trailing := chunk(map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}},
				"usage":   map[string]any{"prompt_tokens": 20, "completion_tokens": 9, "total_tokens": 29},
			})
			var cap capture
			srv := server(t, strings.Replace(toolSSE(), "data: [DONE]\n\n", trailing+"data: [DONE]\n\n", 1), &cap)
			defer srv.Close()
			tool := &countingTool{}
			drain(t, agentcore.Run(t.Context(), agentcore.LoopOptions{
				Model:     New(Options{ModelID: "m", BaseURL: srv.URL}),
				Messages:  []agentcore.Message{agentcore.UserMessage("go")},
				Tools:     agentcore.ToolSet{"streamco__pipeline_diagnose": tool},
				StepLimit: 1,
			}))
			if len(tool.inputs) != 1 || tool.inputs[0] != `{"id":"p-1"}` {
				t.Fatalf("tool ran with %q, want one run", tool.inputs)
			}
		})
	}
}
