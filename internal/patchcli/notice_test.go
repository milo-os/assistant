package patchcli

import (
	"context"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

func noticeEvent() *a2a.TaskArtifactUpdateEvent {
	ev := chunkEvent("\n```\n\nThis reply was cut off.")
	ev.Artifact.Parts[0].Metadata = map[string]any{"notice": "This reply was cut off."}
	return ev
}

func TestCutOffNoticeStaysOutOfStdout(t *testing.T) {
	var io capture
	code, err := renderChat(seqOf(taskEvent(), chunkEvent("half an answer"), noticeEvent(), stateEvent(a2a.TaskStateCompleted)), false, &io)
	if err != nil || code != 0 {
		t.Fatalf("code = %d, err = %v", code, err)
	}
	if io.out.String() != "half an answer\n" || !strings.HasSuffix(io.err.String(), "⚠ This reply was cut off.\n") {
		t.Fatalf("stdout = %q, stderr = %q", io.out.String(), io.err.String())
	}
}

func TestCutOffNoticeFootsTheAnswer(t *testing.T) {
	m := newTestModel()
	m.working = true
	for _, msg := range collectMsgs(context.Background(), seqOf(
		taskEvent(), chunkEvent("half an answer"), noticeEvent(), stateEvent(a2a.TaskStateCompleted))) {
		m.Update(msg)
	}
	if got := transcript(m); !containsAll(got, "half an answer", "⚠ This reply was cut off.") || strings.Contains(got, "```") {
		t.Fatalf("transcript = %q", got)
	}
}

func TestCutOffNoticeSurvivesRecovery(t *testing.T) {
	task := &a2a.Task{Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}, Artifacts: []*a2a.Artifact{{
		ID: responseArtifactID, Parts: append(a2a.ContentParts{textPart("half an answer")}, noticeEvent().Artifact.Parts...)}}}
	if text, note := answerFromTask(task), noteFromTask(task); text != "half an answer" || note != "This reply was cut off." {
		t.Fatalf("text = %q, note = %q", text, note)
	}
}
