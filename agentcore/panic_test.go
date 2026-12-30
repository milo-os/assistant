package agentcore

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

type panickingTool struct{}

func (panickingTool) Definition() ToolDefinition { return ToolDefinition{Name: "boom"} }
func (panickingTool) Execute(context.Context, json.RawMessage) (string, error) {
	panic("secret input")
}

func lastPart(t *testing.T, s StreamReader) StreamPart {
	t.Helper()
	defer s.Close()
	var last StreamPart
	for {
		part, err := s.Recv()
		if errors.Is(err, io.EOF) {
			return last
		}
		if err != nil {
			t.Fatal(err)
		}
		last = part
	}
}

func assertPanicPart(t *testing.T, part StreamPart, origin string) {
	t.Helper()
	var pe *PanicError
	if part.Kind != StreamPartError || part.FinishReason != FinishError || !errors.As(part.Err, &pe) {
		t.Fatalf("last part = %+v, want a failed error part with a PanicError", part)
	}
	if strings.Contains(pe.Error(), "secret input") {
		t.Errorf("message %q repeats the panic value", pe.Error())
	}
	if pe.Value != "secret input" || !strings.Contains(pe.Stack, origin) {
		t.Errorf("value %q or stack does not say where it panicked:\n%s", pe.Value, pe.Stack)
	}
}

// A panicking tool ends the run failed, still billing the finished step.
func TestRun_ToolPanicFailsTheRun(t *testing.T) {
	model := &scriptedModel{turns: [][]StreamPart{{
		toolCallPart("1", "boom", `{}`), stepFinish(Usage{Input: 7, Output: 3}, FinishToolCalls),
	}}}
	part := lastPart(t, Run(context.Background(), LoopOptions{Model: model, Tools: ToolSet{"boom": panickingTool{}}}))
	assertPanicPart(t, part, "panickingTool")
	if part.TotalUsage.Input != 7 || part.TotalUsage.Output != 3 {
		t.Errorf("usage = %+v, want the finished step's", part.TotalUsage)
	}
}

// A model adapter streams from its own goroutine through StreamFunc.
func TestStreamFunc_PanicEndsTheStream(t *testing.T) {
	part := lastPart(t, StreamFunc(func(send SendFunc) {
		send(textDelta("partial"))
		panic("secret input")
	}, nil))
	assertPanicPart(t, part, "TestStreamFunc_PanicEndsTheStream")
}
