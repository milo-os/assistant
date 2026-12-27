package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/milo-os/assistant/agentcore"
	"github.com/milo-os/assistant/internal/history"
)

func TestCutOffReplySaysSo(t *testing.T) {
	text := agentcore.StreamPart{Kind: agentcore.StreamPartTextDelta, Text: "The first half"}
	call := agentcore.StreamPart{Kind: agentcore.StreamPartToolCall,
		ToolCall: &agentcore.ToolCall{ID: "c1", Name: "lookup", Input: json.RawMessage(`{"id":`)}}

	for reason, shown := range map[agentcore.FinishReason]string{
		agentcore.FinishContextLength: errContextFull,
		agentcore.FinishLength:        errOutputLimit,
	} {
		for name, parts := range map[string][]agentcore.StreamPart{
			"text":      {text},
			"empty":     {},
			"tool call": {text, call},
		} {
			t.Run(string(reason)+" "+name, func(t *testing.T) {
				reply := append(append([]agentcore.StreamPart{}, parts...),
					agentcore.StreamPart{Kind: agentcore.StreamPartStepFinish, FinishReason: reason})
				model := &scriptedModel{script: []scriptedReply{{parts: reply}}}
				store := history.NewMemoryStore()
				conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter(), History: store})
				res := runTurn(t, conv, Params{UserText: "q", ProjectName: "demo-project", ContextID: "ctx-1"})

				want := ""
				if len(parts) > 0 {
					want = text.Text
				}
				if res.State != StateFailed || res.Error != shown || res.Text != want {
					t.Fatalf("result = %s %q %q, want failed %q %q", res.State, res.Error, res.Text, shown, want)
				}
				if len(model.requests) != 1 {
					t.Fatalf("got %d model calls, want 1", len(model.requests))
				}
				messages, err := store.Messages(context.Background(), "demo-project", "ctx-1")
				if err != nil {
					t.Fatal(err)
				}
				last := messages[len(messages)-1]
				if last.Status != history.TurnFailed || (want != "" && last.Content != want) {
					t.Fatalf("stored %q as %s", last.Content, last.Status)
				}
			})
		}
	}
}

func TestCutOffSummaryIsNotStored(t *testing.T) {
	for _, reason := range []agentcore.FinishReason{
		agentcore.FinishLength, agentcore.FinishContextLength, agentcore.FinishUnknown,
	} {
		t.Run(string(reason), func(t *testing.T) {
			model, store := &compactModel{summarizeParts: []agentcore.StreamPart{
				{Kind: agentcore.StreamPartTextDelta, Text: "partial digest"},
				{Kind: agentcore.StreamPartStepFinish, FinishReason: reason},
			}}, newSpyStore()
			conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter(), History: store, HistoryTokenBudget: 200})
			params := Params{ProjectName: "demo-project", ContextID: "ctx-1"}
			fillTurns(t, conv, params, 7)
			if len(model.summarizeCalls()) != 1 || store.compactCalls != 0 {
				t.Fatalf("got %d summary calls and %d writes, want 1 and 0", len(model.summarizeCalls()), store.compactCalls)
			}
			if err := conv.Compact(context.Background(), params); err == nil {
				t.Fatal("Compact reported success for a partial digest")
			}
		})
	}
}
