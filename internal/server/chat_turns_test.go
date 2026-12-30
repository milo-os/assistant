package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	a2astore "github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"

	"github.com/milo-os/assistant/agentcore"
	assistanta2a "github.com/milo-os/assistant/internal/a2a"
	"github.com/milo-os/assistant/internal/agent"
	"github.com/milo-os/assistant/internal/agentwiring"
	"github.com/milo-os/assistant/internal/auth"
	"github.com/milo-os/assistant/internal/config"
	"github.com/milo-os/assistant/internal/history"
	"github.com/milo-os/assistant/internal/logger"
	"github.com/milo-os/assistant/internal/memory"
	appmetrics "github.com/milo-os/assistant/internal/metrics"
	"github.com/milo-os/assistant/internal/ratelimit"
	"github.com/milo-os/assistant/internal/sse"
	"github.com/milo-os/assistant/internal/taskstore"
	"github.com/milo-os/assistant/internal/testdb"
	"github.com/milo-os/assistant/internal/usage"
)

// gatedRunner streams "first " at once, then waits for release (or for its
// context to end) before streaming "second" and finishing. It reports how its
// context looked when it finished, so a test can tell a turn that ran to the
// end from one that was canceled underneath it.
type gatedRunner struct {
	release chan struct{}
	started chan struct{}
	ended   chan assistanta2a.RunResult

	mu     sync.Mutex
	ctxErr error
}

func newGatedRunner() *gatedRunner {
	return &gatedRunner{
		release: make(chan struct{}), started: make(chan struct{}, 8),
		ended: make(chan assistanta2a.RunResult, 8),
	}
}

func (g *gatedRunner) Run(ctx context.Context, _ assistanta2a.RunRequest, sink assistanta2a.RunSink) assistanta2a.RunResult {
	sink.OnTextDelta("first ")
	g.started <- struct{}{}
	var res assistanta2a.RunResult
	select {
	case <-g.release:
		sink.OnTextDelta("second")
		res = assistanta2a.RunResult{State: assistanta2a.RunCompleted, Text: "first second"}
	case <-ctx.Done():
		res = assistanta2a.RunResult{State: assistanta2a.RunCanceled, Text: "first "}
	}
	g.mu.Lock()
	g.ctxErr = ctx.Err()
	g.mu.Unlock()
	g.ended <- res
	return res
}

func (g *gatedRunner) waitEnded(t *testing.T) assistanta2a.RunResult {
	t.Helper()
	select {
	case r := <-g.ended:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("turn never ended")
		return assistanta2a.RunResult{}
	}
}

func (g *gatedRunner) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-g.started:
	case <-time.After(5 * time.Second):
		t.Fatal("turn never started")
	}
}

// turnServer is one replica: a server over runner, sharing store with any
// other replica a test builds on the same store.
type turnServer struct {
	srv   *httptest.Server
	turns *ChatTurns
}

func newTurnServer(t *testing.T, runner assistanta2a.AgentRunner, store a2astore.Store) turnServer {
	t.Helper()
	_, authz := testAuth()
	return newTurnServerWithAuthz(t, runner, store, authz)
}

func newTurnServerWithAuthz(t *testing.T, runner assistanta2a.AgentRunner, store a2astore.Store, authz auth.Authorizer) turnServer {
	t.Helper()
	authn, _ := testAuth()
	turns := NewChatTurns(config.ChatTurnsConfig{}, nil)
	srv := httptest.NewServer(New(Deps{
		Config: testConfig(t), Logger: logger.Silent(),
		Authenticator: authn, Authorizer: authz, Runner: runner,
		TaskStore: store, ChatTurns: turns,
	}))
	t.Cleanup(srv.Close)
	return turnServer{srv: srv, turns: turns}
}

// newTestTaskStore is the task store a test's replicas share: in memory, or
// Postgres under TestChatTurn_OnPostgres.
var newTestTaskStore = func(t *testing.T) a2astore.Store {
	return a2astore.NewInMemory(&a2astore.InMemoryStoreConfig{
		Authenticator: func(context.Context) (string, error) { return "assistant", nil },
	})
}

// The task store is what carries a turn between replicas, so the tests that
// depend on it run again on the durable store production uses.
func TestChatTurn_OnPostgres(t *testing.T) {
	dbURL := testdb.URL(t)
	old := newTestTaskStore
	newTestTaskStore = func(t *testing.T) a2astore.Store {
		pg, err := taskstore.NewPostgresStore(context.Background(), dbURL, logger.Silent())
		if err != nil {
			t.Fatalf("connect task store: %v", err)
		}
		t.Cleanup(pg.Close)
		return pg
	}
	t.Cleanup(func() { newTestTaskStore = old })
	for _, tc := range []struct {
		name string
		fn   func(*testing.T)
	}{
		{"disconnect mid-turn still completes", TestChatTurn_DisconnectMidTurnStillCompletes},
		{"resume on another replica", TestChatTurn_ResumeOnAnotherReplica},
		{"resume of a lost turn fails", TestChatTurn_ResumeOfALostTurnFails},
		{"cancel interrupts", TestChatTurn_CancelInterrupts},
		{"cancel from another replica", TestChatTurn_CancelFromAnotherReplica},
		{"cancel of a turn that just ended", TestChatTurn_CancelOfATurnThatJustEnded},
		{"cancel of a lost turn", TestChatTurn_CancelOfALostTurn},
		{"done frame carries reason", TestChatTurn_DoneFrameCarriesReason},
		{"scoped", TestChatTurn_ResumeAndCancelAreScoped},
		{"answer needs read permission", TestChatTurn_AnswerNeedsReadPermission},
		{"a2a cancel is refused", TestChatTurn_A2ACancelIsRefused},
	} {
		t.Run(tc.name, tc.fn)
	}
}

// shortTurnTimers makes the store polling fast enough for a test.
func shortTurnTimers(t *testing.T) {
	t.Helper()
	oldCancel, oldResume := chatCancelPollInterval, chatResumePollInterval
	chatCancelPollInterval, chatResumePollInterval = 10*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { chatCancelPollInterval, chatResumePollInterval = oldCancel, oldResume })
}

// readFramesUntil reads frames off res until one of type stop arrives, then
// closes the body: the browser going away mid-turn.
func readFramesUntil(t *testing.T, res *http.Response, stop string) []chatFrame {
	t.Helper()
	defer res.Body.Close()
	var frames []chatFrame
	buf := make([]byte, 0, 4096)
	chunk := make([]byte, 1024)
	for {
		n, err := res.Body.Read(chunk)
		buf = append(buf, chunk[:n]...)
		for {
			i := strings.Index(string(buf), "\n\n")
			if i < 0 {
				break
			}
			event := string(buf[:i])
			buf = buf[i+2:]
			if payload, ok := strings.CutPrefix(event, "data: "); ok {
				f := decodeFrame(t, payload)
				frames = append(frames, f)
				if f.Type == stop {
					return frames
				}
			}
		}
		if err != nil {
			t.Fatalf("stream ended before a %s frame: %v (frames %+v)", stop, err, frames)
		}
	}
}

func decodeFrame(t *testing.T, payload string) chatFrame {
	t.Helper()
	res := &http.Response{Body: nopCloser{strings.NewReader("data: " + payload + "\n\n")}}
	frames := readChatFrames(t, res)
	if len(frames) != 1 {
		t.Fatalf("decode %q: got %d frames", payload, len(frames))
	}
	return frames[0]
}

type nopCloser struct{ *strings.Reader }

func (nopCloser) Close() error { return nil }

func turnRequest(t *testing.T, method string, srv *httptest.Server, token, contextID, taskID, suffix string, query url.Values) *http.Response {
	t.Helper()
	if query == nil {
		query = url.Values{}
	}
	if _, ok := query["projectId"]; !ok {
		query.Set("projectId", project)
	}
	u := srv.URL + "/chat/conversations/" + contextID + "/turns/" + taskID + suffix + "?" + query.Encode()
	req, _ := http.NewRequest(method, u, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func waitTaskState(t *testing.T, store a2astore.Store, taskID string, want a2a.TaskState) *a2a.Task {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := store.Get(context.Background(), a2a.TaskID(taskID))
		if err == nil && st.Task.Status.State == want {
			return st.Task
		}
		if time.Now().After(deadline) {
			t.Fatalf("task %s never reached %s (last: %+v, %v)", taskID, want, st, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A dropped connection mid-turn no longer cancels the turn: it runs to the
// end on an uncanceled context and is recorded as completed with the whole
// answer.
func TestChatTurn_DisconnectMidTurnStillCompletes(t *testing.T) {
	store := newTestTaskStore(t)
	runner := newGatedRunner()
	a := newTurnServer(t, runner, store)

	res := postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "hi"})
	frames := readFramesUntil(t, res, "text_delta") // then the browser goes away
	taskID := frames[0].TaskID
	if frames[0].Type != "turn" || taskID == "" {
		t.Fatalf("first frame = %+v, want the turn frame", frames[0])
	}
	waitTaskState(t, store, taskID, a2a.TaskStateWorking)

	close(runner.release)
	if r := runner.waitEnded(t); r.State != assistanta2a.RunCompleted {
		t.Fatalf("turn ended %s, want completed", r.State)
	}
	runner.mu.Lock()
	ctxErr := runner.ctxErr
	runner.mu.Unlock()
	if ctxErr != nil {
		t.Fatalf("turn context ended with %v after the client left, want it running to the end", ctxErr)
	}
	task := waitTaskState(t, store, taskID, a2a.TaskStateCompleted)
	if frame := doneFrameFromTask(task); frame["text"] != "first second" {
		t.Fatalf("recorded answer = %v, want the whole answer", frame)
	}
}

// End to end through the real agent and history store: a turn whose client
// went away as soon as it started is saved in conversation history as
// completed.
func TestChatTurn_DisconnectedTurnIsSavedCompleted(t *testing.T) {
	cfg, err := config.Load(config.MapGetenv(map[string]string{
		"MODEL_MODE":                "mock",
		"AUTHN_TOKENREVIEW_API_URL": "https://control-plane.test",
		"AUTHZ_SAR_API_URL":         "https://control-plane.test",
		"PUBLIC_BASE_URL":           "http://assistant.test",
	}))
	if err != nil {
		t.Fatal(err)
	}
	runner, hist, closeRunner, err := agentwiring.NewRunner(context.Background(), cfg, logger.Silent(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeRunner)
	store := newTestTaskStore(t)
	a := newTurnServer(t, runner, store)

	const contextID = "0b9e1b0e-9c4b-4a52-8f43-2f7d3d2b6a10"
	res := postChatStream(t, a.srv, goodToken, contextID, project, map[string]any{"text": "hello there"})
	frames := readFramesUntil(t, res, "turn")
	waitTaskState(t, store, frames[0].TaskID, a2a.TaskStateCompleted)

	reader, ok := hist.(history.Reader)
	if !ok {
		t.Fatalf("history store %T has no read view", hist)
	}
	msgs, err := reader.Messages(context.Background(), project, contextID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].Content != "hello there" || msgs[1].Status != history.TurnCompleted || msgs[1].Content == "" {
		t.Fatalf("history = %+v, want the question and a completed answer", msgs)
	}
}

// Reconnecting to the replica that runs the turn replays the frames the
// client missed, from the index it asks for, and follows the turn live.
func TestChatTurn_ResumeReplaysTheRest(t *testing.T) {
	runner := newGatedRunner()
	a := newTurnServer(t, runner, newTestTaskStore(t))

	res := postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "hi"})
	first := readFramesUntil(t, res, "text_delta") // turn, text_delta: 2 frames
	taskID := first[0].TaskID

	resume := turnRequest(t, http.MethodGet, a.srv, goodToken, "c1", taskID, "", url.Values{"after": {"2"}})
	if resume.StatusCode != http.StatusOK {
		t.Fatalf("resume status = %d", resume.StatusCode)
	}
	close(runner.release)
	rest := readChatFrames(t, resume)
	if len(rest) != 2 || rest[0].Type != "text_delta" || rest[0].Text != "second" ||
		rest[1].Type != "done" || rest[1].State != "completed" || rest[1].Text != "first second" {
		t.Fatalf("resumed frames = %+v, want the second delta and the done frame", rest)
	}

	// From the start, after the turn ended: the whole stream again.
	again := readChatFrames(t, turnRequest(t, http.MethodGet, a.srv, goodToken, "c1", taskID, "", nil))
	if len(again) != 4 || again[0].Type != "turn" || again[3].Type != "done" {
		t.Fatalf("full replay = %+v", again)
	}
}

// Reconnecting to another replica waits on the task store and sends the
// finished answer.
func TestChatTurn_ResumeOnAnotherReplica(t *testing.T) {
	shortTurnTimers(t)
	store := newTestTaskStore(t)
	runner := newGatedRunner()
	a := newTurnServer(t, runner, store)
	b := newTurnServer(t, nil, store)

	res := postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "hi"})
	taskID := readFramesUntil(t, res, "text_delta")[0].TaskID
	waitTaskState(t, store, taskID, a2a.TaskStateWorking)

	resume := turnRequest(t, http.MethodGet, b.srv, goodToken, "c1", taskID, "", nil)
	if resume.StatusCode != http.StatusOK {
		t.Fatalf("resume status = %d", resume.StatusCode)
	}
	close(runner.release)
	frames := readChatFrames(t, resume)
	if len(frames) != 2 || frames[0].Type != "turn" || frames[0].TaskID != taskID ||
		frames[1].Type != "done" || frames[1].State != "completed" || frames[1].Text != "first second" {
		t.Fatalf("frames from the other replica = %+v", frames)
	}
}

// A task the store still shows running long past any turn deadline belongs to
// a replica that died: the reconnect reports it failed rather than waiting
// forever.
func TestChatTurn_ResumeOfALostTurnFails(t *testing.T) {
	store := newTestTaskStore(t)
	b := newTurnServer(t, nil, store)
	old := time.Now().Add(-time.Hour).UTC()
	lostID := newRequestID()
	if _, err := store.Create(context.Background(), &a2a.Task{
		ID: a2a.TaskID(lostID), ContextID: "c1",
		Status:   a2a.TaskStatus{State: a2a.TaskStateWorking, Timestamp: &old},
		Metadata: map[string]any{chatTaskProjectKey: project},
	}); err != nil {
		t.Fatal(err)
	}
	frames := readChatFrames(t, turnRequest(t, http.MethodGet, b.srv, goodToken, "c1", lostID, "", nil))
	if len(frames) != 2 || frames[1].State != "failed" || frames[1].Reason != "internal" {
		t.Fatalf("frames = %+v, want a failed done frame with reason internal", frames)
	}
}

// Another project's turn, or the right turn under the wrong conversation, is
// not found; a project the caller cannot use is forbidden.
func TestChatTurn_ResumeAndCancelAreScoped(t *testing.T) {
	store := newTestTaskStore(t)
	runner := newGatedRunner()
	a := newTurnServer(t, runner, store)
	t.Cleanup(func() { close(runner.release) })

	res := postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "hi"})
	taskID := readFramesUntil(t, res, "text_delta")[0].TaskID

	cases := []struct {
		name, token, contextID, projectID string
		want                              int
	}{
		{"other conversation", goodToken, "c2", project, http.StatusNotFound},
		{"other project the caller can use", wrongToken, "c1", "other-project", http.StatusNotFound},
		{"project the caller cannot use", wrongToken, "c1", project, http.StatusForbidden},
		{"unknown task", goodToken, "c1", project, http.StatusNotFound},
	}
	for _, tc := range cases {
		id := taskID
		if tc.name == "unknown task" {
			id = "nope"
		}
		for _, m := range []struct{ method, suffix string }{{http.MethodGet, ""}, {http.MethodPost, "/cancel"}} {
			r := turnRequest(t, m.method, a.srv, tc.token, tc.contextID, id, m.suffix, url.Values{"projectId": {tc.projectID}})
			r.Body.Close()
			if r.StatusCode != tc.want {
				t.Errorf("%s %s%s: status = %d, want %d", tc.name, m.method, m.suffix, r.StatusCode, tc.want)
			}
		}
	}
}

// A turn's answer goes only to a caller who may read the project's messages,
// whichever replica is asked and whichever way: a reconnect, or an A2A GetTask
// on the turn's task. Permission to start turns is not enough, and the refusal
// is the same whether or not the turn exists. Cancel returns nothing that was
// said, so it stays open to a caller who can only start turns.
func TestChatTurn_AnswerNeedsReadPermission(t *testing.T) {
	store := newTestTaskStore(t)
	runner := newGatedRunner()
	_, full := testAuth()
	createOnly := createOnlyAuthorizer{full}
	a := newTurnServerWithAuthz(t, runner, store, createOnly)
	b := newTurnServerWithAuthz(t, nil, store, createOnly)
	reader := newTurnServer(t, nil, store)

	running := postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "hi"})
	runningID := readFramesUntil(t, running, "text_delta")[0].TaskID

	refusal := func(srv *httptest.Server, id string) string {
		t.Helper()
		res := turnRequest(t, http.MethodGet, srv, goodToken, "c1", id, "", nil)
		defer res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			// Not read: an allowed reconnect streams until the turn ends.
			t.Errorf("reconnect to %s: status = %d, want 403", id, res.StatusCode)
			return ""
		}
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	for name, srv := range map[string]*httptest.Server{"replica running it": a.srv, "another replica": b.srv} {
		if got, unknown := refusal(srv, runningID), refusal(srv, newRequestID()); got != unknown {
			t.Errorf("%s: refusal %q differs from the one for an unknown turn, %q", name, got, unknown)
		}
	}

	// Continuing the running turn over A2A could be answered with its answer.
	for _, method := range []string{"SendMessage", "SendStreamingMessage"} {
		res := rpc(t, b.srv, goodToken, method, continueParams(a2a.TaskID(runningID), project, "and?"), "x")
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("%s on a portal turn: status = %d, want 403", method, res.StatusCode)
		}
	}

	close(runner.release)
	waitTaskState(t, store, runningID, a2a.TaskStateCompleted)
	get := rpc(t, b.srv, goodToken, "GetTask", map[string]any{"id": runningID}, "x")
	body, _ := io.ReadAll(get.Body)
	get.Body.Close()
	if get.StatusCode != http.StatusForbidden || strings.Contains(string(body), "first second") {
		t.Errorf("GetTask without read permission: status = %d, body %s; want 403 without the answer", get.StatusCode, body)
	}

	// With both permissions, the same turn is readable both ways.
	frames := readChatFrames(t, turnRequest(t, http.MethodGet, reader.srv, goodToken, "c1", runningID, "", nil))
	if len(frames) != 2 || frames[1].Text != "first second" {
		t.Errorf("frames with read permission = %+v, want the answer", frames)
	}
	get = rpc(t, reader.srv, goodToken, "GetTask", map[string]any{"id": runningID}, "x")
	body, _ = io.ReadAll(get.Body)
	get.Body.Close()
	if get.StatusCode != http.StatusOK || !strings.Contains(string(body), "first second") {
		t.Errorf("GetTask with read permission: status = %d, body %s; want the answer", get.StatusCode, body)
	}

	cancel := turnRequest(t, http.MethodPost, b.srv, goodToken, "c1", runningID, "/cancel", nil)
	cancel.Body.Close()
	if cancel.StatusCode != http.StatusConflict {
		t.Errorf("cancel without read permission: status = %d, want the 409 of an ended turn", cancel.StatusCode)
	}
}

// CancelTask over A2A can't stop a portal turn, so it is refused on either
// replica and leaves the turn as it was. A reconnect to either one follows it
// to its real end, and its own cancel still stops it from the replica that
// doesn't run it. The end that is recorded stays.
func TestChatTurn_A2ACancelIsRefused(t *testing.T) {
	shortTurnTimers(t)
	for _, tc := range []struct {
		name  string
		stop  bool // by the turn's own cancel, or else it runs to its end
		state a2a.TaskState
		done  chatFrame
	}{
		{"then it finishes", false, a2a.TaskStateCompleted, chatFrame{Type: "done", State: "completed", Text: "first second"}},
		{"then it is stopped", true, a2a.TaskStateCanceled, chatFrame{Type: "done", State: "canceled"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestTaskStore(t)
			runner := newGatedRunner()
			a := newTurnServer(t, runner, store)
			b := newTurnServer(t, nil, store)
			replicas := map[string]*httptest.Server{"replica running it": a.srv, "another replica": b.srv}

			res := postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "hi"})
			taskID := readFramesUntil(t, res, "text_delta")[0].TaskID
			stored := func() *a2astore.StoredTask {
				t.Helper()
				got, err := store.Get(context.Background(), a2a.TaskID(taskID))
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			refused := func() {
				t.Helper()
				before := stored()
				for name, srv := range replicas {
					res := rpc(t, srv, goodToken, "CancelTask", map[string]any{"id": taskID}, "x")
					res.Body.Close()
					if res.StatusCode != http.StatusForbidden {
						t.Errorf("CancelTask, %s: status = %d, want 403", name, res.StatusCode)
					}
				}
				if after := stored(); after.Version != before.Version || after.Task.Status.State != before.Task.Status.State {
					t.Errorf("CancelTask changed the task from %s to %s", before.Task.Status.State, after.Task.Status.State)
				}
			}
			refused()

			reconnects := map[string]*http.Response{}
			for name, srv := range replicas {
				reconnects[name] = turnRequest(t, http.MethodGet, srv, goodToken, "c1", taskID, "", nil)
			}
			if tc.stop {
				cancel := turnRequest(t, http.MethodPost, b.srv, goodToken, "c1", taskID, "/cancel", nil)
				cancel.Body.Close()
				if cancel.StatusCode != http.StatusAccepted {
					t.Errorf("the turn's own cancel: status = %d, want 202", cancel.StatusCode)
					close(runner.release) // or nothing would end the turn
				}
			} else {
				close(runner.release)
			}
			for name, res := range reconnects {
				frames := readChatFrames(t, res)
				if last := frames[len(frames)-1]; last.Type != tc.done.Type || last.State != tc.done.State || last.Text != tc.done.Text {
					t.Errorf("reconnect, %s: ended on %+v, want %+v", name, last, tc.done)
				}
			}
			if r := runner.waitEnded(t); (r.State == assistanta2a.RunCanceled) != tc.stop {
				t.Errorf("the run ended %s", r.State)
			}

			// Nothing is left running that could write to the task again.
			a.turns.Drain(context.Background())
			if got := stored().Task.Status.State; got != tc.state {
				t.Errorf("the task ended %s, want %s", got, tc.state)
			}
			refused()
		})
	}
}

// Cancel stops a running turn on the replica that runs it: the stream ends
// on a canceled done frame (the agent stores that turn as interrupted) and the
// task is recorded canceled. A second cancel is a conflict.
func TestChatTurn_CancelInterrupts(t *testing.T) {
	store := newTestTaskStore(t)
	runner := newGatedRunner()
	a := newTurnServer(t, runner, store)

	res := postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "hi"})
	frames := readFramesUntil(t, res, "text_delta")
	taskID := frames[0].TaskID
	resume := turnRequest(t, http.MethodGet, a.srv, goodToken, "c1", taskID, "", url.Values{"after": {"2"}})

	cancel := turnRequest(t, http.MethodPost, a.srv, goodToken, "c1", taskID, "/cancel", nil)
	cancel.Body.Close()
	if cancel.StatusCode != http.StatusAccepted {
		t.Fatalf("cancel status = %d, want 202", cancel.StatusCode)
	}
	if r := runner.waitEnded(t); r.State != assistanta2a.RunCanceled {
		t.Fatalf("turn ended %s, want canceled", r.State)
	}
	rest := readChatFrames(t, resume)
	if len(rest) != 1 || rest[0].Type != "done" || rest[0].State != "canceled" {
		t.Fatalf("frames after cancel = %+v, want one canceled done frame", rest)
	}
	waitTaskState(t, store, taskID, a2a.TaskStateCanceled)

	again := turnRequest(t, http.MethodPost, a.srv, goodToken, "c1", taskID, "/cancel", nil)
	again.Body.Close()
	if again.StatusCode != http.StatusConflict {
		t.Fatalf("second cancel status = %d, want 409", again.StatusCode)
	}
}

// A cancel that lands on another replica reaches the turn through the task
// store.
func TestChatTurn_CancelFromAnotherReplica(t *testing.T) {
	shortTurnTimers(t)
	store := newTestTaskStore(t)
	runner := newGatedRunner()
	a := newTurnServer(t, runner, store)
	b := newTurnServer(t, nil, store)

	res := postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "hi"})
	defer res.Body.Close()
	taskID := readFramesUntil(t, res, "text_delta")[0].TaskID
	waitTaskState(t, store, taskID, a2a.TaskStateWorking)

	cancel := turnRequest(t, http.MethodPost, b.srv, goodToken, "c1", taskID, "/cancel", nil)
	cancel.Body.Close()
	if cancel.StatusCode != http.StatusAccepted {
		t.Fatalf("cancel status = %d, want 202", cancel.StatusCode)
	}
	if r := runner.waitEnded(t); r.State != assistanta2a.RunCanceled {
		t.Fatalf("turn ended %s, want canceled", r.State)
	}
	waitTaskState(t, store, taskID, a2a.TaskStateCanceled)
}

// endingStore completes a task just after its first read, or just before its
// first write, as the replica running the turn can while another replica
// handles a cancel.
type endingStore struct {
	a2astore.Store
	beforeWrite bool
	once        sync.Once
}

func (s *endingStore) end(ctx context.Context, id a2a.TaskID) (err error) {
	s.once.Do(func() {
		err = updateChatTask(ctx, s.Store, string(id), func(task *a2a.Task) bool {
			task.Status.State = a2a.TaskStateCompleted
			return true
		})
	})
	return err
}

func (s *endingStore) Get(ctx context.Context, id a2a.TaskID) (*a2astore.StoredTask, error) {
	stored, err := s.Store.Get(ctx, id)
	if err == nil && !s.beforeWrite {
		err = s.end(ctx, id)
	}
	return stored, err
}

func (s *endingStore) Update(ctx context.Context, req *a2astore.UpdateRequest) (a2astore.TaskVersion, error) {
	if s.beforeWrite {
		if err := s.end(ctx, req.Task.ID); err != nil {
			return a2astore.TaskVersionMissing, err
		}
	}
	return s.Store.Update(ctx, req)
}

// A turn that ends while its cancel is being handled is a conflict, like one
// that ended before, and its task is left as it ended.
func TestChatTurn_CancelOfATurnThatJustEnded(t *testing.T) {
	for _, tc := range []struct {
		name        string
		beforeWrite bool
	}{
		{"after the first read", false},
		{"before the write", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestTaskStore(t)
			taskID := newRequestID()
			if err := createChatTask(context.Background(), store, &chatTurn{id: taskID, project: project, contextID: "c1"}); err != nil {
				t.Fatal(err)
			}
			b := newTurnServer(t, nil, &endingStore{Store: store, beforeWrite: tc.beforeWrite})

			assertCancelConflict(t, b.srv, taskID, "completed")
			task := waitTaskState(t, store, taskID, a2a.TaskStateCompleted)
			if _, ok := task.Metadata[chatTaskCancelKey]; ok {
				t.Error("a cancel was recorded on a turn that had ended")
			}
		})
	}
}

// recordingStore holds back the write that records a turn's end.
type recordingStore struct {
	a2astore.Store
	release chan struct{}
}

func (s *recordingStore) Update(ctx context.Context, req *a2astore.UpdateRequest) (a2astore.TaskVersion, error) {
	<-s.release
	return s.Store.Update(ctx, req)
}

// assertCancelConflict cancels a turn and wants a 409 naming state.
func assertCancelConflict(t *testing.T, srv *httptest.Server, taskID, state string) {
	t.Helper()
	res := turnRequest(t, http.MethodPost, srv, goodToken, "c1", taskID, "/cancel", nil)
	defer res.Body.Close()
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("cancel status = %d, want 409", res.StatusCode)
	}
	var body map[string]string
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["state"] != state {
		t.Errorf("body = %v, want state %s", body, state)
	}
}

// On the replica that ran it, a turn is over once its run returns, not once
// its end is recorded.
func TestChatTurn_CancelWhileTheEndIsRecorded(t *testing.T) {
	store := &recordingStore{Store: newTestTaskStore(t), release: make(chan struct{})}
	runner := newGatedRunner()
	a := newTurnServer(t, runner, store)

	res := postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "hi"})
	taskID := readFramesUntil(t, res, "text_delta")[0].TaskID
	close(runner.release)
	runner.waitEnded(t)
	turn := a.turns.get(taskID)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		turn.mu.Lock()
		ended := turn.ended
		turn.mu.Unlock()
		if ended != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the run never ended")
		}
	}
	if _, _, ended, _ := turn.next(1 << 20); ended {
		t.Fatal("the end was recorded too early for this test")
	}
	assertCancelConflict(t, a.srv, taskID, "completed")
	close(store.release)
	waitTaskState(t, store, taskID, a2a.TaskStateCompleted)
}

// A turn whose replica died is refused like a reconnect reports it: failed.
// Its task is left alone, in case the replica was only slow.
func TestChatTurn_CancelOfALostTurn(t *testing.T) {
	store := newTestTaskStore(t)
	b := newTurnServer(t, nil, store)
	for _, tc := range []struct {
		name string
		age  time.Duration
		lost bool
	}{
		{"past the cutoff", chatTurnStaleAfter + time.Minute, true},
		{"as long as a turn may run", agent.DefaultTurnTimeout + agent.DefaultCompactionTimeout, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			since := time.Now().Add(-tc.age).UTC()
			taskID := newRequestID()
			if _, err := store.Create(context.Background(), &a2a.Task{
				ID: a2a.TaskID(taskID), ContextID: "c1",
				Status:   a2a.TaskStatus{State: a2a.TaskStateWorking, Timestamp: &since},
				Metadata: map[string]any{chatTaskProjectKey: project},
			}); err != nil {
				t.Fatal(err)
			}
			if tc.lost {
				assertCancelConflict(t, b.srv, taskID, "failed")
			} else {
				res := turnRequest(t, http.MethodPost, b.srv, goodToken, "c1", taskID, "/cancel", nil)
				res.Body.Close()
				if res.StatusCode != http.StatusAccepted {
					t.Fatalf("cancel status = %d, want 202", res.StatusCode)
				}
			}
			task := waitTaskState(t, store, taskID, a2a.TaskStateWorking)
			if _, requested := task.Metadata[chatTaskCancelKey]; requested == tc.lost {
				t.Errorf("cancel recorded = %v, want %v", requested, !tc.lost)
			}
		})
	}
}

// A turn still allowed to run must never be given up as lost.
func TestChatTurn_StaleCutoffOutlastsAnyTurn(t *testing.T) {
	longest := agent.DefaultTurnTimeout + agent.DefaultCompactionTimeout
	if chatTurnStaleAfter < 2*longest {
		t.Fatalf("chatTurnStaleAfter = %s, want at least twice the longest turn (%s)", chatTurnStaleAfter, longest)
	}
}

// panickingMemory is a memory store whose write panics, inside the agent's
// memory_remember tool.
type panickingMemory struct{ memory.Store }

func (panickingMemory) Upsert(context.Context, string, string, string) error {
	panic("tool exploded")
}

// toolCallingModel calls memory_remember when asked to "remember" and answers
// "hello" otherwise.
type toolCallingModel struct{}

func (toolCallingModel) ModelID() string { return "tool-calling" }

func (toolCallingModel) Stream(_ context.Context, req agentcore.Request) (agentcore.StreamReader, error) {
	last := req.Messages[len(req.Messages)-1]
	return agentcore.StreamFunc(func(send agentcore.SendFunc) {
		if len(last.Content) == 1 && last.Content[0].Text == "remember" {
			send(agentcore.StreamPart{Kind: agentcore.StreamPartToolCall, ToolCall: &agentcore.ToolCall{
				ID: "1", Name: "memory_remember", Input: json.RawMessage(`{"key":"k","value":"v"}`),
			}})
			send(agentcore.StreamPart{Kind: agentcore.StreamPartStepFinish, FinishReason: agentcore.FinishToolCalls})
			return
		}
		send(agentcore.StreamPart{Kind: agentcore.StreamPartTextDelta, Text: "hello"})
		send(agentcore.StreamPart{Kind: agentcore.StreamPartStepFinish, FinishReason: agentcore.FinishStop})
	}, nil), nil
}

// agentRunner drives the real agent the way agentwiring's runner does.
type agentRunner struct{ conv *agent.Conversation }

func (r agentRunner) Run(ctx context.Context, req assistanta2a.RunRequest, sink assistanta2a.RunSink) assistanta2a.RunResult {
	stream := r.conv.Run(ctx, agent.Params{
		UserText: req.UserText, ApprovalText: req.ApprovalText,
		ProjectName: req.ProjectName, ContextID: req.ContextID, TaskID: req.TaskID,
	})
	defer stream.Close()
	for {
		ev, err := stream.Recv()
		if err != nil {
			break
		}
		if ev.Kind == agent.EventText {
			sink.OnTextDelta(ev.Text)
		}
	}
	res := stream.Result()
	return assistanta2a.RunResult{State: assistanta2a.RunState(res.State), Text: res.Text, Error: res.Error, Reason: string(res.Reason)}
}

// A tool runs in the agent loop's own goroutine, out of reach of the turn's
// recover. Its panic still fails only that turn, and the server serves the
// next one.
func TestChatTurn_ToolPanicFailsTheTurn(t *testing.T) {
	store := newTestTaskStore(t)
	a := newTurnServer(t, agentRunner{agent.New(agent.Deps{
		Model: toolCallingModel{}, Memory: panickingMemory{memory.NewMemoryStore()},
		Emitter: usage.NewEmitter(usage.EmitterConfig{}), Logger: logger.Silent(),
	})}, store)

	frames := readChatFrames(t, postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "remember"}))
	last := frames[len(frames)-1]
	if last.Type != "done" || last.State != "failed" || last.Reason != "internal" || last.Error != "Agent run failed" {
		t.Fatalf("frames = %+v, want a failed done frame with reason internal", frames)
	}
	waitTaskState(t, store, frames[0].TaskID, a2a.TaskStateFailed)

	next := readChatFrames(t, postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "hi"}))
	if got := next[len(next)-1]; got.State != "completed" || got.Text != "hello" {
		t.Fatalf("next turn = %+v, want it completed", next)
	}
}

// A message refused by the chat rate limit starts no detached turn.
func TestChatTurn_RateLimitedStartsNoTurn(t *testing.T) {
	shortTurnTimers(t)
	authn, authz := testAuth()
	turns := NewChatTurns(config.ChatTurnsConfig{}, nil)
	srv := httptest.NewServer(New(Deps{
		Config: testConfig(t), Logger: logger.Silent(),
		Authenticator: authn, Authorizer: authz, Runner: failingRunner{},
		TaskStore: newTestTaskStore(t), ChatTurns: turns,
		ChatLimiter: ratelimit.New(ratelimit.NewMemoryStore(), 1, 24*time.Hour, logger.Silent(), appmetrics.New()),
	}))
	defer srv.Close()

	readChatFrames(t, postChatStream(t, srv, goodToken, "c1", project, map[string]any{"text": "hi"}))
	assertTooManyRequests(t, postChatStream(t, srv, goodToken, "c1", project, map[string]any{"text": "again"}))

	turns.mu.Lock()
	defer turns.mu.Unlock()
	if len(turns.turns) != 1 {
		t.Fatalf("%d turns started, want only the admitted one", len(turns.turns))
	}
}

// failingRunner fails with the given reason.
type failingRunner struct{ reason string }

func (f failingRunner) Run(context.Context, assistanta2a.RunRequest, assistanta2a.RunSink) assistanta2a.RunResult {
	return assistanta2a.RunResult{State: assistanta2a.RunFailed, Error: "it broke", Reason: f.reason}
}

// A failed turn's done frame carries its reason code, internal when the run
// gave none, and so does the done frame a reconnect reads from the task store.
func TestChatTurn_DoneFrameCarriesReason(t *testing.T) {
	shortTurnTimers(t)
	for _, tc := range []struct{ given, want string }{
		{"model_unavailable", "model_unavailable"},
		{"limit_exceeded", "limit_exceeded"},
		{"", "internal"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			store := newTestTaskStore(t)
			a := newTurnServer(t, failingRunner{reason: tc.given}, store)
			b := newTurnServer(t, nil, store)

			frames := readChatFrames(t, postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "hi"}))
			last := frames[len(frames)-1]
			if last.Type != "done" || last.State != "failed" || last.Error != "it broke" || last.Reason != tc.want {
				t.Fatalf("done frame = %+v, want failed with reason %q", last, tc.want)
			}
			waitTaskState(t, store, frames[0].TaskID, a2a.TaskStateFailed)
			stored := readChatFrames(t, turnRequest(t, http.MethodGet, b.srv, goodToken, "c1", frames[0].TaskID, "", nil))
			if got := stored[len(stored)-1]; got.State != "failed" || got.Reason != tc.want || got.Error != "it broke" {
				t.Fatalf("done frame from the store = %+v, want reason %q", got, tc.want)
			}
		})
	}
}

// panickingRunner streams a delta, then panics.
type panickingRunner struct{}

func (panickingRunner) Run(_ context.Context, _ assistanta2a.RunRequest, sink assistanta2a.RunSink) assistanta2a.RunResult {
	sink.OnTextDelta("partial")
	panic("tool exploded")
}

// A turn that panics ends as a failed turn with reason internal, is recorded
// as failed, and leaves the server serving.
func TestChatTurn_PanicFailsTheTurn(t *testing.T) {
	shortTurnTimers(t)
	store := newTestTaskStore(t)
	a := newTurnServer(t, panickingRunner{}, store)

	frames := readChatFrames(t, postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "hi"}))
	last := frames[len(frames)-1]
	if last.Type != "done" || last.State != "failed" || last.Reason != "internal" || last.Error != "Agent run failed" {
		t.Fatalf("frames = %+v, want a failed done frame with reason internal", frames)
	}
	if strings.Contains(last.Error, "tool exploded") {
		t.Fatalf("done frame leaks the panic value: %+v", last)
	}
	waitTaskState(t, store, frames[0].TaskID, a2a.TaskStateFailed)

	resume := readChatFrames(t, turnRequest(t, http.MethodGet, a.srv, goodToken, "c1", frames[0].TaskID, "", nil))
	if got := resume[len(resume)-1]; got.State != "failed" || got.Reason != "internal" {
		t.Fatalf("resumed frames = %+v, want the failed done frame", resume)
	}

	again := readChatFrames(t, postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "again"}))
	if got := again[len(again)-1]; got.Type != "done" || got.State != "failed" {
		t.Fatalf("second turn frames = %+v, want the server still serving", again)
	}
}

// unrecordableStore can't record a new turn.
type unrecordableStore struct{ a2astore.Store }

func (unrecordableStore) Create(context.Context, *a2a.Task) (a2astore.TaskVersion, error) {
	return a2astore.TaskVersionMissing, errors.New("connection lost")
}

// Other replicas can't see a turn that isn't recorded, so it doesn't run: a
// yes sent meanwhile would be taken as one to the reply before it.
func TestChatTurn_UnrecordedTurnDoesNotRun(t *testing.T) {
	runner := newGatedRunner()
	close(runner.release)
	a := newTurnServer(t, runner, unrecordableStore{newTestTaskStore(t)})

	frames := readChatFrames(t, postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "hi"}))
	if last := frames[len(frames)-1]; len(frames) != 2 || last.Type != "done" || last.State != "failed" ||
		last.Reason != "internal" || last.Error != errTurnNotRecorded {
		t.Fatalf("frames = %+v, want the turn frame and a failed done frame", frames)
	}
	if len(runner.started) != 0 {
		t.Fatal("the agent ran a turn that isn't recorded")
	}
}

// Shutdown waits for a running turn; once the grace period is gone it
// cancels the turn, which still ends and records itself.
func TestChatTurns_DrainWaitsThenCancels(t *testing.T) {
	store := newTestTaskStore(t)
	runner := newGatedRunner()
	a := newTurnServer(t, runner, store)

	res := postChatStream(t, a.srv, goodToken, "c1", project, map[string]any{"text": "hi"})
	taskID := readFramesUntil(t, res, "text_delta")[0].TaskID

	// Taken first, so the grace period can't start before the clock does.
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	a.turns.Drain(ctx)
	if waited := time.Since(start); waited < 50*time.Millisecond {
		t.Fatalf("Drain returned after %s, before the grace period", waited)
	}
	if r := runner.waitEnded(t); r.State != assistanta2a.RunCanceled {
		t.Fatalf("turn ended %s, want canceled by the drain", r.State)
	}
	waitTaskState(t, store, taskID, a2a.TaskStateCanceled)
}

// Shutting the HTTP server down with a client still watching a long turn
// returns promptly instead of waiting on that stream until the deadline, and
// the drain that follows cancels the turn so it still records its end. This
// is the order boot runs them in.
func TestChatTurns_ShutdownWithAnAttachedClient(t *testing.T) {
	store := newTestTaskStore(t)
	runner := newGatedRunner()
	authn, authz := testAuth()
	turns := NewChatTurns(config.ChatTurnsConfig{}, nil)
	ts := httptest.NewUnstartedServer(New(Deps{
		Config: testConfig(t), Logger: logger.Silent(),
		Authenticator: authn, Authorizer: authz, Runner: runner,
		TaskStore: store, ChatTurns: turns,
	}))
	turns.AttachTo(ts.Config)
	ts.Start()
	t.Cleanup(ts.Close)

	res := postChatStream(t, ts, goodToken, "c1", project, map[string]any{"text": "hi"})
	defer res.Body.Close()
	first := readFramesUntilOpen(t, res, "text_delta") // the client stays attached
	taskID := first[0].TaskID

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	if err := ts.Config.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown = %v after %s, want it to end the attached stream and return", err, time.Since(start))
	}

	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelDrain()
	turns.Drain(drainCtx)
	if r := runner.waitEnded(t); r.State != assistanta2a.RunCanceled {
		t.Fatalf("turn ended %s, want canceled by the drain", r.State)
	}
	waitTaskState(t, store, taskID, a2a.TaskStateCanceled)
}

// readFramesUntilOpen is readFramesUntil without closing the body.
func readFramesUntilOpen(t *testing.T, res *http.Response, stop string) []chatFrame {
	t.Helper()
	body := res.Body
	res.Body = nopReadCloser{body}
	return readFramesUntil(t, res, stop)
}

type nopReadCloser struct{ io.Reader }

func (nopReadCloser) Close() error { return nil }

// slowDone is a client that takes a while to read the done frame, so
// heartbeats that come due meanwhile are waiting to be written after it.
type slowDone struct{ *httptest.ResponseRecorder }

func (s slowDone) Flush() {
	if strings.Contains(s.Body.String(), `"type":"done"`) {
		time.Sleep(50 * chatStreamKeepAlive)
	}
}

// The done frame is the last thing sent, on the replica that ran the turn and
// on one that reads it back from the task store: the heartbeat stops first.
func TestChatTurn_NothingFollowsTheDoneFrame(t *testing.T) {
	old := chatStreamKeepAlive
	chatStreamKeepAlive = time.Millisecond
	t.Cleanup(func() { chatStreamKeepAlive = old })
	done := encodeFrame(doneFrame(assistanta2a.RunResult{State: assistanta2a.RunCompleted, Text: "ok"}))

	for _, tc := range []struct {
		name   string
		stream func(*sse.Writer)
	}{
		{"replica that ran it", func(out *sse.Writer) {
			turn := &chatTurn{turns: NewChatTurns(config.ChatTurnsConfig{}, nil), changed: make(chan struct{})}
			turn.append(done, true)
			streamTurn(context.Background(), nil, out, turn, 0)
		}},
		{"from the task store", func(out *sse.Writer) {
			ended := &a2astore.StoredTask{Task: &a2a.Task{ID: "t1", ContextID: "c1", Status: a2a.TaskStatus{
				State: a2a.TaskStateCompleted, Message: a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("ok")),
			}}}
			waitStoredTurn(context.Background(), nil, out, nil, ended, time.Second, time.Minute, logger.Silent())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := slowDone{httptest.NewRecorder()}
			tc.stream(sse.NewWriter(client, client))
			if body := client.Body.String(); !strings.HasSuffix(body, "data: "+string(done)+"\n\n") {
				t.Errorf("the stream did not end on the done frame: %q", body)
			}
		})
	}
}
