package agent

import (
	"errors"
	"fmt"
	"testing"

	"github.com/milo-os/assistant/agentcore"
)

func TestReasonOf(t *testing.T) {
	model := func(c agentcore.ErrorClass) error {
		// Wrapped, the way the loop and adapters hand it on.
		return fmt.Errorf("step 1: %w", agentcore.NewModelError(c, 0, errors.New("boom")))
	}
	for _, tc := range []struct {
		name string
		err  error
		want Reason
	}{
		{"rate limited", model(agentcore.ErrClassRateLimited), ReasonLimitExceeded},
		{"context too long", model(agentcore.ErrClassContextLength), ReasonLimitExceeded},
		{"overloaded", model(agentcore.ErrClassOverloaded), ReasonModelUnavailable},
		{"transient", model(agentcore.ErrClassTransient), ReasonModelUnavailable},
		{"upstream", model(agentcore.ErrClassUpstream), ReasonModelUnavailable},
		{"model refused our credential", model(agentcore.ErrClassAuth), ReasonModelUnavailable},
		{"invalid request", model(agentcore.ErrClassInvalidRequest), ReasonInternal},
		{"not a model error", errors.New("nil pointer"), ReasonInternal},
	} {
		if got := reasonOf(tc.err); got != tc.want {
			t.Errorf("%s: reasonOf = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The reason reaches the turn's result for each way a turn can fail, and
// stays empty for one that completes or is canceled.
func TestResultReason(t *testing.T) {
	rateLimited := agentcore.NewModelError(agentcore.ErrClassRateLimited, 0, errors.New("429"))
	for _, tc := range []struct {
		name      string
		reply     scriptedReply
		maxRetry  int
		wantState State
		want      Reason
	}{
		{"completed", textReply("hi"), 0, StateCompleted, ""},
		{"model error mid-stream", scriptedReply{
			parts: []agentcore.StreamPart{{Kind: agentcore.StreamPartTextDelta, Text: "par"}},
			err:   rateLimited,
		}, -1, StateFailed, ReasonLimitExceeded},
		{"empty answer", emptyReply(), 0, StateFailed, ReasonInternal},
		{"empty answer at the step limit", scriptedReply{parts: []agentcore.StreamPart{
			{Kind: agentcore.StreamPartToolCall, ToolCall: &agentcore.ToolCall{ID: "c1", Name: "lookup", Input: []byte(`{}`)}},
			{Kind: agentcore.StreamPartStepFinish, FinishReason: agentcore.FinishToolCalls},
		}}, 0, StateFailed, ReasonLimitExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &scriptedModel{script: []scriptedReply{tc.reply}}
			conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter(), MaxRetries: tc.maxRetry, StepLimit: 1})
			r := runTurn(t, conv, Params{UserText: "q", ProjectName: "demo-project", ContextID: "conv-reason"})
			if r.State != tc.wantState || r.Reason != tc.want {
				t.Fatalf("result = %s %q (%s), want %s %q", r.State, r.Reason, r.Error, tc.wantState, tc.want)
			}
		})
	}
}

// A turn that cannot start (its capabilities would not compose) fails as
// internal.
func TestFailedStreamReasonIsInternal(t *testing.T) {
	conv := New(Deps{Model: &scriptedModel{script: []scriptedReply{textReply("x")}}, ModelMode: "mock", Emitter: noopEmitter()})
	stream := conv.failedStream(t.Context(), Params{UserText: "q"}, errComposeFailed)
	drainEvents(t, stream)
	if r := stream.Result(); r.State != StateFailed || r.Reason != ReasonInternal {
		t.Fatalf("result = %s %q, want failed internal", r.State, r.Reason)
	}
}
