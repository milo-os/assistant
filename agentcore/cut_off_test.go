package agentcore

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestCutOffToolCallNeverRuns(t *testing.T) {
	for _, reason := range []FinishReason{FinishLength, FinishContextLength, FinishUnknown} {
		t.Run(string(reason), func(t *testing.T) {
			ran := false
			tool := funcTool{name: "delete", fn: func(context.Context, json.RawMessage) (string, error) {
				ran = true
				return "ran", nil
			}}
			m := &scriptedModel{turns: [][]StreamPart{
				{toolCallPart("c1", "delete", `{"name":"api-sta`), stepFinish(Usage{Input: 3, Output: 4}, reason)},
			}}
			parts := collect(t, Run(context.Background(), LoopOptions{
				Model: m, Messages: []Message{UserMessage("go")}, Tools: ToolSet{"delete": tool},
			}))
			if ran || m.call != 1 {
				t.Fatalf("ran = %v after %d model calls, want no run after 1", ran, m.call)
			}
			var result *ToolResult
			for _, p := range parts {
				if p.Kind == StreamPartToolResult {
					result = p.ToolResult
				}
			}
			if result == nil || !result.IsError || result.ToolCallID != "c1" {
				t.Fatalf("tool result = %+v, want an error for c1", result)
			}
			fin := terminal(t, parts)
			if fin.TotalUsage.Output != 4 {
				t.Fatalf("usage = %+v", fin.TotalUsage)
			}
			if reason == FinishUnknown {
				if fin.Kind != StreamPartError || !errors.Is(fin.Err, ErrToolCallCutOff) {
					t.Fatalf("ended with %v %v, want ErrToolCallCutOff", fin.Kind, fin.Err)
				}
			} else if fin.Kind != StreamPartFinish || fin.FinishReason != reason {
				t.Fatalf("ended with %v %q, want %q", fin.Kind, fin.FinishReason, reason)
			}
		})
	}
}
