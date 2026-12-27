package agent

import (
	"context"
	"errors"
	"testing"

	"go.opentelemetry.io/otel/codes"

	"github.com/milo-os/assistant/agentcore"
	appmetrics "github.com/milo-os/assistant/internal/metrics"
)

func TestFailureInsideTheStreamCountsAsAnError(t *testing.T) {
	for name, c := range map[string]struct {
		err     error
		outcome string
		status  codes.Code
	}{
		"rejected":  {errors.New("the provider is overloaded"), "error", codes.Error},
		"too long":  {agentcore.NewModelError(agentcore.ErrClassContextLength, 0, errors.New("too long")), "context-length", codes.Error},
		"invalid":   {agentcore.NewModelError(agentcore.ErrClassInvalidRequest, 0, errors.New("invalid")), "error", codes.Error},
		"no cause":  {nil, "error", codes.Error},
		"timed out": {context.DeadlineExceeded, "error", codes.Error},
		"stopped":   {context.Canceled, "success", codes.Unset},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(globalRecorder.Ended())
			m := appmetrics.New()
			model := tracedModel(&scriptedModel{script: []scriptedReply{{parts: []agentcore.StreamPart{
				{Kind: agentcore.StreamPartTextDelta, Text: "par"},
				{Kind: agentcore.StreamPartError, FinishReason: agentcore.FinishError, Err: c.err},
			}}}}, m)
			stream, err := model.Stream(context.Background(), agentcore.Request{})
			if err != nil {
				t.Fatal(err)
			}
			for {
				if _, err := stream.Recv(); err != nil {
					break
				}
			}
			_ = stream.Close()

			if got := histogramSampleCount(t, m.ModelCallDuration, "assistant_model_call_duration_seconds", "outcome", c.outcome); got != 1 {
				t.Fatalf("%s samples = %d, want 1", c.outcome, got)
			}
			spans := globalRecorder.Ended()[before:]
			if len(spans) != 1 || spans[0].Status().Code != c.status {
				t.Fatalf("spans = %v, want one with status %v", spans, c.status)
			}
		})
	}
}
