package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/milo-os/assistant/internal/capability"
)

// failingSource is a capability source that could not read the project's
// documents and had nothing cached to fall back on.
type failingSource struct{}

func (failingSource) Documents(context.Context, string) ([]capability.CapabilityDocument, error) {
	return nil, errors.Join(capability.ErrUnavailable, errors.New("LIST returned status 429"))
}

// When the services couldn't be loaded the turn still goes ahead, but the
// assistant is told, so it says "try again" rather than "that isn't possible"
// (assistant#235).
func TestTurnIsToldWhenServicesDidNotLoad(t *testing.T) {
	model := &recordingModel{}
	conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter(), Source: failingSource{}})
	runTurn(t, conv, Params{UserText: "send some feedback", ProjectName: "demo-project", ContextID: "conv-1"})

	if len(model.requests) == 0 {
		t.Fatal("the turn did not reach the model")
	}
	if !strings.Contains(model.requests[0].SystemText(), servicesUnavailableNote) {
		t.Fatalf("system prompt does not say the services didn't load:\n%s", model.requests[0].SystemText())
	}
}

// A project that loaded fine, with or without services, gets no such note.
func TestTurnIsNotToldWhenServicesLoaded(t *testing.T) {
	for name, src := range map[string]capability.Source{
		"no source":   nil,
		"no services": fakeSource{},
	} {
		t.Run(name, func(t *testing.T) {
			model := &recordingModel{}
			conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter(), Source: src})
			runTurn(t, conv, Params{UserText: "hi", ProjectName: "demo-project", ContextID: "conv-1"})

			if strings.Contains(model.requests[0].SystemText(), servicesUnavailableNote) {
				t.Fatalf("system prompt says the services didn't load:\n%s", model.requests[0].SystemText())
			}
		})
	}
}
