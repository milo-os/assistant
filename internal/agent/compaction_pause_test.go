package agent

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestFailedSummaryPausesThatConversationOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		model, store := &compactModel{failSummarize: true}, newSpyStore()
		conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter(), History: store, HistoryTokenBudget: 200})
		first := Params{ProjectName: "demo-project", ContextID: "ctx-1"}
		second := Params{ProjectName: "demo-project", ContextID: "ctx-2"}
		expect := func(when string, want int) {
			t.Helper()
			if got := len(model.summarizeCalls()); got != want {
				t.Fatalf("%s: %d summary calls, want %d", when, got, want)
			}
		}

		fillTurns(t, conv, first, 9)
		expect("three turns over the threshold", 1)
		fillTurns(t, conv, second, 7)
		expect("another conversation", 2)
		if err := conv.Compact(context.Background(), first); err == nil {
			t.Fatal("Compact reported success")
		}
		expect("asked for by hand", 3)

		time.Sleep(compactionRetryDelay)
		model.failSummarize = false
		fillTurns(t, conv, first, 1)
		expect("after the pause", 4)
		if store.compactCalls != 1 {
			t.Fatalf("got %d writes, want 1", store.compactCalls)
		}
		conv.pauses.start(first)
		if len(conv.pauses.until) != 1 {
			t.Fatalf("%d pauses kept, want the expired ones gone", len(conv.pauses.until))
		}
	})
}

func TestStoppedTurnDoesNotPauseSummaries(t *testing.T) {
	conv := New(Deps{Model: &compactModel{failSummarize: true}, ModelMode: "mock", Emitter: noopEmitter(),
		History: newSpyStore(), HistoryTokenBudget: 200})
	params := Params{ProjectName: "demo-project", ContextID: "ctx-1"}
	fillTurns(t, conv, params, 6)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	conv.loadHistory(ctx, params)
	if conv.pauses.active(params) {
		t.Fatal("a turn the person stopped paused summaries")
	}
}
