package agent

import (
	"bytes"
	"context"
	"encoding/json"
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

func TestNextTurnKnowsWhichActionDidNotRun(t *testing.T) {
	call := agentcore.StreamPart{Kind: agentcore.StreamPartToolCall,
		ToolCall: &agentcore.ToolCall{ID: "c1", Name: "resources_apply", Input: json.RawMessage(`{"manifests":["kind: Wor`)}}
	text := agentcore.StreamPart{Kind: agentcore.StreamPartTextDelta, Text: "Applying it now."}
	record := notRunText([]string{"resources_apply"})
	params := Params{UserText: "apply it", ProjectName: "demo-project", ContextID: "ctx-1"}

	for _, reason := range []agentcore.FinishReason{agentcore.FinishLength, agentcore.FinishContextLength, agentcore.FinishUnknown} {
		for name, c := range map[string]struct {
			parts  []agentcore.StreamPart
			stored string
		}{
			"after text": {[]agentcore.StreamPart{text, call}, text.Text + "\n\n" + record},
			"alone":      {[]agentcore.StreamPart{call}, record},
		} {
			t.Run(string(reason)+" "+name, func(t *testing.T) {
				reply := append(append([]agentcore.StreamPart{}, c.parts...),
					agentcore.StreamPart{Kind: agentcore.StreamPartStepFinish, FinishReason: reason})
				model := &scriptedModel{script: []scriptedReply{{parts: reply}, textReply("ok")}}
				conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter(), History: history.NewMemoryStore()})

				res := runTurn(t, conv, params)
				if res.State != StateCompleted || res.Notice != noticeNotRun || strings.Contains(res.Text, record) {
					t.Fatalf("result = %+v", res)
				}
				next := params
				next.UserText = "continue"
				runTurn(t, conv, next)
				if len(model.requests) != 2 {
					t.Fatalf("got %d model calls, want 2", len(model.requests))
				}
				if got := model.requests[1].Messages[1].Content[0].Text; got != c.stored {
					t.Fatalf("the model saw %q, want %q", got, c.stored)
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
			want := 1
			if reason == agentcore.FinishLength {
				want = 2
			}
			if len(model.summarizeCalls()) != want || store.compactCalls != 0 {
				t.Fatalf("got %d summary calls and %d writes, want %d and 0", len(model.summarizeCalls()), store.compactCalls, want)
			}
			if err := conv.Compact(context.Background(), params); err == nil {
				t.Fatal("Compact reported success for a partial digest")
			}
		})
	}
}

func TestLongSummaryIsAskedForOnceMore(t *testing.T) {
	params := Params{ProjectName: "demo-project", ContextID: "ctx-1"}
	for name, c := range map[string]struct {
		longDigests, writes int
		logged              bool
	}{
		"shorter one fits":        {1, 1, false},
		"shorter one is too long": {2, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			model, store := &compactModel{longDigests: c.longDigests}, newSpyStore()
			conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter(), History: store, HistoryTokenBudget: 200,
				Logger: slog.New(slog.NewJSONHandler(&logs, nil))})
			fillTurns(t, conv, params, 9)

			calls := model.summarizeCalls()
			if len(calls) != 2 || store.compactCalls != c.writes {
				t.Fatalf("got %d summary calls and %d writes, want 2 and %d", len(calls), store.compactCalls, c.writes)
			}
			prompt := func(r agentcore.Request) string { return r.Messages[len(r.Messages)-1].Content[0].Text }
			if prompt(calls[0]) != summarizeUserPrompt || prompt(calls[1]) != summarizeShorterPrompt {
				t.Fatalf("asked %q, then %q", prompt(calls[0]), prompt(calls[1]))
			}
			if got := strings.Contains(logs.String(), "agent.history.summary_too_long"); got != c.logged {
				t.Fatalf("logged = %v, want %v: %s", got, c.logged, logs.String())
			}
			if strings.Contains(logs.String(), "agent.history.summarize_failed") {
				t.Fatalf("logged as another failure: %s", logs.String())
			}
			if c.writes == 1 && store.lastSummary.AssistantText != "digest" {
				t.Fatalf("stored %q", store.lastSummary.AssistantText)
			}
		})
	}
}

func TestBothSummaryCallsAreCounted(t *testing.T) {
	model := &compactModel{longDigests: 1, summaryUsage: agentcore.Usage{Input: 100, Output: 40}}
	_, used, err := summarize(context.Background(), model, []history.Turn{{UserText: "q", AssistantText: "a"}}, nil)
	if err != nil || used.Input != 200 || used.Output != 80 {
		t.Fatalf("used = %+v, err = %v", used, err)
	}
}
