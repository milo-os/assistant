package agent

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/milo-os/assistant/agentcore"
	"github.com/milo-os/assistant/internal/history"
	appmetrics "github.com/milo-os/assistant/internal/metrics"
)

func TestCutOffReplyCompletesWithANotice(t *testing.T) {
	text := agentcore.StreamPart{Kind: agentcore.StreamPartTextDelta, Text: "The first half"}
	params := Params{UserText: "q", ProjectName: "demo-project", ContextID: "ctx-1"}

	for reason, notice := range map[agentcore.FinishReason]string{
		agentcore.FinishContextLength: noticeContextFull,
		agentcore.FinishLength:        noticeOutputLimit,
	} {
		t.Run(string(reason), func(t *testing.T) {
			var logs bytes.Buffer
			m := appmetrics.New()
			model := &scriptedModel{script: []scriptedReply{
				{parts: []agentcore.StreamPart{text, {Kind: agentcore.StreamPartStepFinish, FinishReason: reason}}},
				textReply("The second half"),
			}}
			conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter(), History: history.NewMemoryStore(),
				Metrics: m, Logger: slog.New(slog.NewJSONHandler(&logs, nil))})

			res := runTurn(t, conv, params)
			if res.State != StateCompleted || res.Error != "" || res.Text != text.Text || res.Notice != notice {
				t.Fatalf("result = %+v", res)
			}
			if got := histogramSampleCount(t, m.TurnDuration, "assistant_conversation_turn_duration_seconds", "state", "completed"); got != 1 {
				t.Fatalf("completed turns = %d, want 1", got)
			}
			if got := histogramSampleCount(t, m.ModelCallDuration, "assistant_model_call_duration_seconds", "outcome", string(reason)); got != 1 {
				t.Fatalf("%s model calls = %d, want 1", reason, got)
			}
			if !strings.Contains(logs.String(), `"msg":"agent.turn.cut_off","reason":"`+string(reason)+`"`) {
				t.Fatalf("no cut-off event: %s", logs.String())
			}

			next := params
			next.UserText = "continue"
			if res := runTurn(t, conv, next); res.State != StateCompleted || res.Notice != "" {
				t.Fatalf("next result = %+v", res)
			}
			want := []string{"q", text.Text, "continue"}
			sent := model.requests[1].Messages
			if len(sent) != len(want) {
				t.Fatalf("the model saw %d messages, want %d", len(sent), len(want))
			}
			for i, message := range sent {
				if message.Content[0].Text != want[i] {
					t.Fatalf("message %d = %q, want %q", i, message.Content[0].Text, want[i])
				}
			}
		})
	}
}

func TestEmptyCutOffReplyHasItsOwnMessage(t *testing.T) {
	for reason, shown := range map[agentcore.FinishReason]string{
		agentcore.FinishContextLength: errContextFull,
		agentcore.FinishLength:        errOutputLimit,
		agentcore.FinishStop:          errEmptyAnswer,
	} {
		t.Run(string(reason), func(t *testing.T) {
			model := &scriptedModel{script: []scriptedReply{{parts: []agentcore.StreamPart{
				{Kind: agentcore.StreamPartStepFinish, FinishReason: reason}}}}}
			conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter()})
			res := runTurn(t, conv, Params{UserText: "q", ProjectName: "demo-project", ContextID: "ctx-1"})
			if res.State != StateFailed || res.Error != shown || res.Notice != "" {
				t.Fatalf("result = %+v, want failed %q", res, shown)
			}
		})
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
