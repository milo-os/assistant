package conversation

import (
	"context"
	"testing"

	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/milo-os/assistant/internal/a2a"
)

func TestSendMessageConnect_NoticeIsStreamedAsText(t *testing.T) {
	rest := NewSendMessageREST(&fakeRunner{textDeltas: []string{"half"},
		result: a2a.RunResult{State: a2a.RunCompleted, Text: "half", Notice: "note"}}, nil)
	_, events := doConnect(t, rest, request.WithNamespace(context.Background(), "demo"), "ctx-1", `{"text":"hi"}`)
	if len(events) != 3 || events[1]["type"] != "text_delta" || events[1]["text"] != "\n\nnote" ||
		events[2]["state"] != "completed" || events[2]["text"] != "half\n\nnote" {
		t.Fatalf("events = %+v", events)
	}
}
