package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/milo-os/assistant/agentcore"
	"github.com/milo-os/assistant/internal/history"
	"github.com/milo-os/assistant/internal/testdb"
)

// statusStore is what these tests need from a history store: the chat path
// plus the read view the portal and CLI reload from.
type statusStore interface {
	history.Store
	history.Reader
}

// forEachHistoryStore runs fn against the in-memory store and, when
// TEST_DATABASE_URL is set, the Postgres store, so the turn outcomes below
// are pinned on both.
func forEachHistoryStore(t *testing.T, fn func(t *testing.T, store statusStore)) {
	t.Run("memory", func(t *testing.T) { fn(t, history.NewMemoryStore()) })
	t.Run("postgres", func(t *testing.T) {
		pg, err := history.NewPostgresStore(context.Background(), testdb.URL(t), slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		t.Cleanup(pg.Close)
		fn(t, pg)
	})
}

// scriptedModel answers each call with the next script entry: the parts it
// streams, then optionally an error from Recv (a stream that breaks), or a
// block until the turn's context is canceled (a turn stopped mid-stream).
type scriptedModel struct {
	script   []scriptedReply
	requests []agentcore.Request
}

type scriptedReply struct {
	parts     []agentcore.StreamPart
	err       error
	blockTill bool
}

func (m *scriptedModel) ModelID() string { return "scripted" }
func (m *scriptedModel) Stream(ctx context.Context, req agentcore.Request) (agentcore.StreamReader, error) {
	m.requests = append(m.requests, req)
	reply := m.script[0]
	if len(m.script) > 1 {
		m.script = m.script[1:]
	}
	return &scriptedReader{ctx: ctx, reply: reply}, nil
}

type scriptedReader struct {
	ctx   context.Context
	reply scriptedReply
	i     int
}

func (r *scriptedReader) Recv() (agentcore.StreamPart, error) {
	if r.i < len(r.reply.parts) {
		p := r.reply.parts[r.i]
		r.i++
		return p, nil
	}
	if r.reply.blockTill {
		<-r.ctx.Done()
		return agentcore.StreamPart{}, r.ctx.Err()
	}
	if r.reply.err != nil {
		return agentcore.StreamPart{}, r.reply.err
	}
	return agentcore.StreamPart{}, io.EOF
}
func (r *scriptedReader) Close() error { return nil }

func textReply(text string) scriptedReply {
	return scriptedReply{parts: []agentcore.StreamPart{
		{Kind: agentcore.StreamPartTextDelta, Text: text},
		{Kind: agentcore.StreamPartStepFinish, FinishReason: agentcore.FinishStop},
	}}
}

// emptyReply finishes the step normally with no text at all: the staging
// turn #69 describes.
func emptyReply() scriptedReply {
	return scriptedReply{parts: []agentcore.StreamPart{
		{Kind: agentcore.StreamPartStepFinish, FinishReason: agentcore.FinishStop},
	}}
}

// lastPromptTexts returns the replayed conversation the model saw on its most
// recent call, as role:text pairs.
func lastPromptTexts(m *scriptedModel) []string {
	var out []string
	for _, msg := range m.requests[len(m.requests)-1].Messages {
		text := ""
		for _, part := range msg.Content {
			text += part.Text
		}
		out = append(out, fmt.Sprintf("%s:%s", msg.Role, text))
	}
	return out
}

func messageStatuses(t *testing.T, store statusStore, p Params) []string {
	t.Helper()
	msgs, err := store.Messages(context.Background(), p.ProjectName, p.ContextID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range msgs {
		out = append(out, fmt.Sprintf("%s:%s:%s", m.Role, m.Content, m.Status))
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func freshParams(t *testing.T, name string) Params {
	suffix := fmt.Sprintf("%s-%d", name, time.Now().UnixNano())
	return Params{ProjectName: "proj-" + suffix, ContextID: "ctx-" + suffix}
}

// TestInterruptedTurnIsStoredNotReplayed: a turn stopped mid-stream (the
// caller's context canceled, as Stop or a dropped connection does) keeps the
// question and the partial answer as interrupted, and the next turn's prompt
// does not replay it.
func TestInterruptedTurnIsStoredNotReplayed(t *testing.T) {
	forEachHistoryStore(t, func(t *testing.T, store statusStore) {
		model := &scriptedModel{script: []scriptedReply{
			{parts: []agentcore.StreamPart{{Kind: agentcore.StreamPartTextDelta, Text: "half an ans"}}, blockTill: true},
			textReply("full answer"),
		}}
		conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter(), History: store})
		p := freshParams(t, "interrupt")

		ctx, cancel := context.WithCancel(context.Background())
		p.UserText = "a question I spent a minute writing"
		stream := conv.Run(ctx, p)
		ev, err := stream.Recv()
		if err != nil || ev.Text != "half an ans" {
			t.Fatalf("first event = %+v, %v; want the partial text", ev, err)
		}
		cancel()
		drainEvents(t, stream)
		if r := stream.Result(); r.State != StateCanceled {
			t.Fatalf("state = %s, want canceled", r.State)
		}

		p.UserText = "next"
		if r := runTurn(t, conv, p); r.State != StateCompleted {
			t.Fatalf("follow-up state = %s (%s)", r.State, r.Error)
		}
		if got := lastPromptTexts(model); !equalStrings(got, []string{"user:next"}) {
			t.Fatalf("follow-up prompt = %v, want only the new question", got)
		}
		want := []string{
			"user:a question I spent a minute writing:interrupted",
			"assistant:half an ans:interrupted",
			"user:next:completed",
			"assistant:full answer:completed",
		}
		if got := messageStatuses(t, store, p); !equalStrings(got, want) {
			t.Fatalf("messages = %v, want %v", got, want)
		}
	})
}

// TestClosedEarlyTurnIsStoredInterrupted: a caller that closes the stream
// before it finishes ends the turn the same way as a canceled context.
func TestClosedEarlyTurnIsStoredInterrupted(t *testing.T) {
	forEachHistoryStore(t, func(t *testing.T, store statusStore) {
		model := &scriptedModel{script: []scriptedReply{
			{parts: []agentcore.StreamPart{{Kind: agentcore.StreamPartTextDelta, Text: "partial"}}, blockTill: true},
		}}
		conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter(), History: store})
		p := freshParams(t, "closed")
		p.UserText = "question"
		stream := conv.Run(context.Background(), p)
		if _, err := stream.Recv(); err != nil {
			t.Fatal(err)
		}
		_ = stream.Close()
		want := []string{"user:question:interrupted", "assistant:partial:interrupted"}
		if got := messageStatuses(t, store, p); !equalStrings(got, want) {
			t.Fatalf("messages = %v, want %v", got, want)
		}
	})
}

// TestFailedTurnIsStoredNotReplayed: a model stream that breaks after some
// text has streamed keeps the question and the partial answer as failed, and
// the next turn's prompt does not replay them.
func TestFailedTurnIsStoredNotReplayed(t *testing.T) {
	forEachHistoryStore(t, func(t *testing.T, store statusStore) {
		model := &scriptedModel{script: []scriptedReply{
			{parts: []agentcore.StreamPart{{Kind: agentcore.StreamPartTextDelta, Text: "started to"}}, err: errors.New("upstream reset")},
			textReply("fine now"),
		}}
		conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter(), History: store})
		p := freshParams(t, "fail")

		p.UserText = "breaks mid-stream"
		if r := runTurn(t, conv, p); r.State != StateFailed {
			t.Fatalf("state = %s, want failed", r.State)
		}
		p.UserText = "after"
		runTurn(t, conv, p)
		if got := lastPromptTexts(model); !equalStrings(got, []string{"user:after"}) {
			t.Fatalf("follow-up prompt = %v, want only the new question", got)
		}
		want := []string{
			"user:breaks mid-stream:failed", "assistant:started to:failed",
			"user:after:completed", "assistant:fine now:completed",
		}
		if got := messageStatuses(t, store, p); !equalStrings(got, want) {
			t.Fatalf("messages = %v, want %v", got, want)
		}
	})
}

// TestFailedModelCallIsStored: a model call that fails before any output
// still keeps the user's question, with an empty failed answer.
func TestFailedModelCallIsStored(t *testing.T) {
	forEachHistoryStore(t, func(t *testing.T, store statusStore) {
		conv := New(Deps{Model: &recordingModel{fail: true}, ModelMode: "mock", Emitter: noopEmitter(),
			History: store, MaxRetries: -1})
		p := freshParams(t, "failstart")
		p.UserText = "never reached the model"
		if r := runTurn(t, conv, p); r.State != StateFailed {
			t.Fatalf("state = %s, want failed", r.State)
		}
		want := []string{"user:never reached the model:failed", "assistant::failed"}
		if got := messageStatuses(t, store, p); !equalStrings(got, want) {
			t.Fatalf("messages = %v, want %v", got, want)
		}
	})
}

// TestEmptyAnswerFailsVisibly is #69: a run that finishes with no answer is
// reported as failed, not completed, and still shows up in history with the
// question the user asked.
func TestEmptyAnswerFailsVisibly(t *testing.T) {
	forEachHistoryStore(t, func(t *testing.T, store statusStore) {
		model := &scriptedModel{script: []scriptedReply{emptyReply(), textReply("real answer")}}
		conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter(), History: store})
		p := freshParams(t, "empty")

		p.UserText = "why is my pipeline red?"
		r := runTurn(t, conv, p)
		if r.State != StateFailed || r.Error != errEmptyAnswer {
			t.Fatalf("result = %s %q, want failed %q", r.State, r.Error, errEmptyAnswer)
		}

		p.UserText = "retry"
		runTurn(t, conv, p)
		if got := lastPromptTexts(model); !equalStrings(got, []string{"user:retry"}) {
			t.Fatalf("follow-up prompt = %v, want only the new question", got)
		}
		want := []string{
			"user:why is my pipeline red?:failed", "assistant::failed",
			"user:retry:completed", "assistant:real answer:completed",
		}
		if got := messageStatuses(t, store, p); !equalStrings(got, want) {
			t.Fatalf("messages = %v, want %v", got, want)
		}
		convo, err := store.GetConversation(context.Background(), p.ProjectName, p.ContextID)
		if err != nil {
			t.Fatal(err)
		}
		if convo.Title != "why is my pipeline red?" {
			t.Fatalf("title = %q, want the failed turn's question", convo.Title)
		}
	})
}

// TestWhitespaceOnlyAnswerFails: a reply that streams only whitespace (a
// lone newline) shows the user nothing, so it fails like an empty one. The
// stored text is kept as streamed, and the turn stays out of replay.
func TestWhitespaceOnlyAnswerFails(t *testing.T) {
	forEachHistoryStore(t, func(t *testing.T, store statusStore) {
		model := &scriptedModel{script: []scriptedReply{textReply("\n"), textReply("real answer")}}
		conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter(), History: store})
		p := freshParams(t, "whitespace")

		p.UserText = "anything there?"
		if r := runTurn(t, conv, p); r.State != StateFailed || r.Error != errEmptyAnswer {
			t.Fatalf("result = %s %q, want failed %q", r.State, r.Error, errEmptyAnswer)
		}
		p.UserText = "retry"
		runTurn(t, conv, p)
		if got := lastPromptTexts(model); !equalStrings(got, []string{"user:retry"}) {
			t.Fatalf("follow-up prompt = %v, want only the new question", got)
		}
		want := []string{
			"user:anything there?:failed", "assistant:\n:failed",
			"user:retry:completed", "assistant:real answer:completed",
		}
		if got := messageStatuses(t, store, p); !equalStrings(got, want) {
			t.Fatalf("messages = %q, want %q", got, want)
		}
	})
}

// TestToolsThenNoAnswerFails is the staging turn in #69 as the user saw it:
// tool activity, then no reply. Running tools is not an answer, so the turn
// fails rather than completing blank.
func TestToolsThenNoAnswerFails(t *testing.T) {
	model := &scriptedModel{script: []scriptedReply{
		{parts: []agentcore.StreamPart{
			{Kind: agentcore.StreamPartToolCall, ToolCall: &agentcore.ToolCall{ID: "c1", Name: "lookup", Input: []byte(`{}`)}},
			{Kind: agentcore.StreamPartStepFinish, FinishReason: agentcore.FinishToolCalls},
		}},
		emptyReply(),
	}}
	conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter()})
	stream := conv.Run(context.Background(), Params{UserText: "check it", ProjectName: "demo-project", ContextID: "conv-tools"})
	events := drainEvents(t, stream)
	sawTool := false
	for _, e := range events {
		sawTool = sawTool || e.Kind == EventToolCall
	}
	if !sawTool {
		t.Fatalf("events = %+v, want the tool call shown", events)
	}
	if r := stream.Result(); r.State != StateFailed || r.Error != errEmptyAnswer {
		t.Fatalf("result = %s %q, want failed %q", r.State, r.Error, errEmptyAnswer)
	}
}

// TestEmptyAnswerWithoutHistoryStillFails pins the #69 result on its own: no
// store configured, the turn still reports failure rather than success.
func TestEmptyAnswerWithoutHistoryStillFails(t *testing.T) {
	model := &scriptedModel{script: []scriptedReply{emptyReply()}}
	conv := New(Deps{Model: model, ModelMode: "mock", Emitter: noopEmitter()})
	r := runTurn(t, conv, Params{UserText: "hi", ProjectName: "demo-project", ContextID: "conv-empty"})
	if r.State != StateFailed || r.Error != errEmptyAnswer {
		t.Fatalf("result = %s %q, want failed %q", r.State, r.Error, errEmptyAnswer)
	}
}
