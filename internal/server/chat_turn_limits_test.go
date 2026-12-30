package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/a2aproject/a2a-go/v2/a2a"
	a2astore "github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	assistanta2a "github.com/milo-os/assistant/internal/a2a"
	"github.com/milo-os/assistant/internal/config"
	"github.com/milo-os/assistant/internal/logger"
	appmetrics "github.com/milo-os/assistant/internal/metrics"
)

func newLimitedServer(t *testing.T, runner assistanta2a.AgentRunner, store a2astore.Store, limits config.ChatTurnsConfig) (turnServer, *appmetrics.Metrics) {
	t.Helper()
	authn, authz := testAuth()
	cfg := testConfig(t)
	cfg.ChatTurns = limits
	metrics := appmetrics.New()
	turns := NewChatTurns(limits, metrics)
	srv := httptest.NewServer(New(Deps{
		Config: cfg, Logger: logger.Silent(), Authenticator: authn, Authorizer: authz,
		Runner: runner, TaskStore: store, ChatTurns: turns, Metrics: metrics,
	}))
	t.Cleanup(srv.Close)
	return turnServer{srv: srv, turns: turns}, metrics
}

// waitGauge waits for a gauge the server sets just after a client could see
// what changed it.
func waitGauge(t *testing.T, g prometheus.Gauge, want float64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for testutil.ToFloat64(g) != want {
		if time.Now().After(deadline) {
			t.Fatalf("gauge = %v, want %v", testutil.ToFloat64(g), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// A user with as many turns running as they may have gets a 429 before the
// next one starts. Other users aren't affected, and a finished turn makes
// room at once.
func TestChatTurnLimits_RunningPerUser(t *testing.T) {
	runner := newGatedRunner()
	s, metrics := newLimitedServer(t, runner, newTestTaskStore(t), config.ChatTurnsConfig{MaxRunningPerUser: 2})
	finish := sync.OnceFunc(func() { close(runner.release) })
	t.Cleanup(finish) // before the server closes, which waits for open streams

	first := postChatStream(t, s.srv, goodToken, "c1", project, map[string]any{"text": "hi"})
	second := postChatStream(t, s.srv, goodToken, "c2", project, map[string]any{"text": "hi"})
	runner.waitStarted(t)
	runner.waitStarted(t)
	waitGauge(t, metrics.ChatTurnsRunning, 2)

	assertTooManyRequests(t, postChatStream(t, s.srv, goodToken, "c3", project, map[string]any{"text": "hi"}))
	s.turns.mu.Lock()
	known := len(s.turns.turns)
	s.turns.mu.Unlock()
	if known != 2 {
		t.Errorf("%d turns were started, want 2", known)
	}

	other := postChatStream(t, s.srv, wrongToken, "c1", "other-project", map[string]any{"text": "hi"})
	if other.StatusCode != http.StatusOK {
		t.Fatalf("another user's turn: status = %d, want 200", other.StatusCode)
	}

	// The done frame is the sign that the slot is free.
	finish()
	readChatFrames(t, first)
	readChatFrames(t, second)
	readChatFrames(t, other)
	for range 2 {
		next := postChatStream(t, s.srv, goodToken, "c1", project, map[string]any{"text": "again"})
		if next.StatusCode != http.StatusOK {
			t.Fatalf("after a turn finished: status = %d, want 200", next.StatusCode)
		}
		readChatFrames(t, next)
	}
	waitGauge(t, metrics.ChatTurnsRunning, 0)
	s.turns.mu.Lock()
	defer s.turns.mu.Unlock()
	if len(s.turns.slots) != 0 {
		t.Errorf("slots still taken: %v", s.turns.slots)
	}
}

// Messages sent at the same moment can't get past the limit together.
func TestChatTurnLimits_RunningPerUserAtOnce(t *testing.T) {
	runner := newGatedRunner()
	s, _ := newLimitedServer(t, runner, newTestTaskStore(t), config.ChatTurnsConfig{MaxRunningPerUser: 3})
	var wg sync.WaitGroup
	statuses := make(chan int, 20)
	for i := range 20 {
		wg.Go(func() {
			res := postChatStream(t, s.srv, goodToken, fmt.Sprint("c", i), project, map[string]any{"text": "hi"})
			statuses <- res.StatusCode
			res.Body.Close()
		})
	}
	wg.Wait()
	close(statuses)
	got := map[int]int{}
	for st := range statuses {
		got[st]++
	}
	if got[http.StatusOK] != 3 || got[http.StatusTooManyRequests] != 17 {
		t.Errorf("statuses = %v, want 3 of 200 and 17 of 429", got)
	}
	close(runner.release)
}

// wordyRunner streams words one at a time, then waits for release when there
// is one.
type wordyRunner struct {
	words   int
	release chan struct{}
}

func (r wordyRunner) text() string { return strings.Repeat("word ", r.words) }

func (r wordyRunner) Run(_ context.Context, _ assistanta2a.RunRequest, sink assistanta2a.RunSink) assistanta2a.RunResult {
	for range r.words {
		sink.OnTextDelta("word ")
	}
	if r.release != nil {
		<-r.release
	}
	return assistanta2a.RunResult{State: assistanta2a.RunCompleted, Text: r.text()}
}

func bufferedBytes(c *ChatTurns) (counted, held int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.turns {
		held += t.held()
	}
	return c.buffered, held
}

// Past the byte limit the turns that finished first lose their frames first. A
// reconnect to one of those still gets its answer, from the task store.
func TestChatTurnLimits_OldestFinishedGoFirst(t *testing.T) {
	shortTurnTimers(t)
	runner := wordyRunner{words: 200}
	const limit = 60_000 // room for about three of these turns
	s, metrics := newLimitedServer(t, runner, newTestTaskStore(t), config.ChatTurnsConfig{MaxBufferedBytes: limit})

	var ids []string
	for range 6 {
		frames := readChatFrames(t, postChatStream(t, s.srv, goodToken, "c1", project, map[string]any{"text": "hi"}))
		if len(frames) != 202 {
			t.Fatalf("the turn's own stream had %d frames, want all 202", len(frames))
		}
		ids = append(ids, frames[0].TaskID)
		s.turns.Drain(context.Background())
	}

	kept := 0
	for i, id := range ids {
		local := s.turns.get(id) != nil
		if local {
			kept++
		} else if kept > 0 {
			t.Errorf("turn %d was dropped before an older one", i)
		}
		frames := readChatFrames(t, turnRequest(t, http.MethodGet, s.srv, goodToken, "c1", id, "", nil))
		if want := map[bool]int{true: 202, false: 2}[local]; len(frames) != want {
			t.Errorf("reconnect to turn %d (kept: %v) got %d frames, want %d", i, local, len(frames), want)
		}
		if last := frames[len(frames)-1]; last.State != "completed" || last.Text != runner.text() {
			t.Errorf("reconnect to turn %d ended on %+v, want its whole answer", i, last)
		}
	}
	if kept == 0 || kept == len(ids) {
		t.Errorf("%d of %d turns kept, want the newest few", kept, len(ids))
	}
	counted, held := bufferedBytes(s.turns)
	if counted != held || counted > limit {
		t.Errorf("counted %d bytes, turns hold %d, limit %d", counted, held, limit)
	}
	waitGauge(t, metrics.ChatFramesBuffered, float64(held))
}

// Dropping a turn frees its memory, not just its share of the count.
func TestChatTurnLimits_DroppedTurnIsFreed(t *testing.T) {
	s, _ := newLimitedServer(t, wordyRunner{words: 10}, newTestTaskStore(t), config.ChatTurnsConfig{})
	id := readChatFrames(t, postChatStream(t, s.srv, goodToken, "c1", project, map[string]any{"text": "hi"}))[0].TaskID
	s.turns.Drain(context.Background())
	turn := weak.Make(s.turns.get(id))
	if turn.Value() == nil {
		t.Fatal("the turn isn't kept without a limit")
	}

	s.turns.mu.Lock()
	s.turns.limits.MaxBufferedBytes = 1
	s.turns.shrink()
	s.turns.mu.Unlock()
	if s.turns.get(id) != nil {
		t.Fatal("the turn wasn't dropped")
	}
	for deadline := time.Now().Add(5 * time.Second); turn.Value() != nil; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the dropped turn is still in memory")
		}
		runtime.GC()
	}
}

// A running turn alone over the limit loses its early frames, not its answer:
// a reconnect waits for the end and gets the whole text, and one that already
// has the dropped frames goes on without a gap.
func TestChatTurnLimits_RunningTurnKeepsItsAnswer(t *testing.T) {
	shortTurnTimers(t)
	runner := wordyRunner{words: 500, release: make(chan struct{})}
	s, metrics := newLimitedServer(t, runner, newTestTaskStore(t), config.ChatTurnsConfig{MaxBufferedBytes: 5_000})

	stream := postChatStream(t, s.srv, goodToken, "c1", project, map[string]any{"text": "hi"})
	id := readFramesUntilOpen(t, stream, "turn")[0].TaskID
	turn := s.turns.get(id)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if f, _, _, _ := turn.next(500); f != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the turn never streamed its words")
		}
		time.Sleep(time.Millisecond)
	}
	if n := testutil.ToFloat64(metrics.ChatFramesBuffered); n > 5_000 {
		t.Errorf("%v bytes buffered, limit 5000", n)
	}

	fromStart := turnRequest(t, http.MethodGet, s.srv, goodToken, "c1", id, "", nil)
	caughtUp := turnRequest(t, http.MethodGet, s.srv, goodToken, "c1", id, "", url.Values{"after": {"490"}})
	close(runner.release)

	if frames := readChatFrames(t, fromStart); len(frames) != 2 || frames[0].Type != "turn" || frames[1].Text != runner.text() {
		t.Errorf("reconnect from the start got %d frames, want the turn frame and the whole answer", len(frames))
	}
	if frames := readChatFrames(t, caughtUp); len(frames) != 12 || frames[11].Text != runner.text() {
		t.Errorf("reconnect after 490 got %d frames, want the 11 left and the whole answer", len(frames))
	}
	frames := readChatFrames(t, stream)
	if last := frames[len(frames)-1]; last.Type != "done" || last.Text != runner.text() {
		t.Errorf("the turn's own stream ended on %+v, want the whole answer", last)
	}
}

// unfinishedStore can't record how a turn ended.
type unfinishedStore struct{ a2astore.Store }

func (unfinishedStore) Update(context.Context, *a2astore.UpdateRequest) (a2astore.TaskVersion, error) {
	return a2astore.TaskVersionMissing, errors.New("store down")
}

// When the task store doesn't have a turn's end, this replica has the only
// copy a reconnect can get, so the byte limit doesn't take it.
func TestChatTurnLimits_UnstoredAnswerIsKept(t *testing.T) {
	shortTurnTimers(t)
	runner := wordyRunner{words: 200}
	s, _ := newLimitedServer(t, runner, unfinishedStore{newTestTaskStore(t)}, config.ChatTurnsConfig{MaxBufferedBytes: 1})

	id := readChatFrames(t, postChatStream(t, s.srv, goodToken, "c1", project, map[string]any{"text": "hi"}))[0].TaskID
	s.turns.Drain(context.Background())
	if s.turns.get(id) == nil {
		t.Fatal("the turn was dropped, and nothing else has its answer")
	}
	frames := readChatFrames(t, turnRequest(t, http.MethodGet, s.srv, goodToken, "c1", id, "", nil))
	if last := frames[len(frames)-1]; last.State != string(assistanta2a.RunCompleted) || last.Text != runner.text() {
		t.Errorf("reconnect ended on %+v, want the whole answer", last)
	}
	if counted, held := bufferedBytes(s.turns); counted != held {
		t.Errorf("counted %d bytes, the turn holds %d", counted, held)
	}
}

// Once a finished turn is past its retention nothing of it is counted.
func TestChatTurnLimits_NothingLeftAfterRetention(t *testing.T) {
	old := chatTurnRetain
	chatTurnRetain = 20 * time.Millisecond
	t.Cleanup(func() { chatTurnRetain = old })
	store := newTestTaskStore(t)
	s, metrics := newLimitedServer(t, wordyRunner{words: 50}, store, config.ChatTurnsConfig{})

	id := readChatFrames(t, postChatStream(t, s.srv, goodToken, "c1", project, map[string]any{"text": "hi"}))[0].TaskID
	waitTaskState(t, store, id, a2a.TaskStateCompleted)
	waitGauge(t, metrics.ChatTurnsRunning, 0)
	waitGauge(t, metrics.ChatFramesBuffered, 0)
	if s.turns.get(id) != nil {
		t.Error("the turn is still kept")
	}
}
