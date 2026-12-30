package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	a2astore "github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"

	assistanta2a "github.com/milo-os/assistant/internal/a2a"
	"github.com/milo-os/assistant/internal/auth"
	"github.com/milo-os/assistant/internal/config"
	appmetrics "github.com/milo-os/assistant/internal/metrics"
	"github.com/milo-os/assistant/internal/sse"
	"github.com/milo-os/assistant/internal/taskstore"
)

// A portal chat turn outlives the HTTP request that started it. The request
// only watches the turn: the turn runs on a context that ignores the
// request's cancellation, so a reload, a closed laptop lid or an idle proxy
// timeout drops the stream but not the work. The turn is recorded in the task
// store as an A2A task, so any replica can tell a reconnecting client how it
// ended, and it ends early only on an explicit cancel, the agent's own turn
// deadline, or a server shutdown that outlasts its grace period.
//
// On the replica that runs it, a turn also keeps every frame it streamed, so
// a client that reconnects there gets the whole stream replayed. A client
// that reconnects to another replica waits on the task store instead and gets
// the final frame once the turn ends.
//
// Both what runs and what is kept are limited, on each replica by itself: the
// turns one user has running (see [ChatTurns.acquire]) and the memory all
// frames take (see [ChatTurns.shrink]).

// Task metadata keys the chat turn path writes. projectName is the key the
// A2A auth middleware and the Postgres task store already read.
const (
	chatTaskProjectKey    = "projectName"
	chatTaskOriginKey     = "origin"
	chatTaskOrigin        = "chat-stream"
	chatTaskReasonKey     = "reason"
	chatTaskErrorKey      = "error"
	chatTaskCancelKey     = "cancelRequested"
	chatTaskRecordTimeout = 10 * time.Second
)

const (
	// chatTurnTail is how many of its newest frames a turn keeps when the
	// rest are dropped, so a client that is keeping up misses nothing.
	chatTurnTail = 32
	// chatFrameOverhead is what holding a frame costs beyond its bytes: its
	// slice header.
	chatFrameOverhead = 24
	// chatTurnRetryAfter is the Retry-After of a turn refused because its
	// user has too many running. Any of them can end at any time.
	chatTurnRetryAfter = 5 * time.Second
)

// Tunables, as vars so tests can shorten them. [NewChatTurns] copies them, so
// a test changes them before building its server.
var (
	// chatTurnRetain is how long a finished turn's frames stay in memory for
	// a reconnect to replay. After it, a reconnect is served from the task
	// store, which keeps the final answer but not the stream.
	chatTurnRetain = 5 * time.Minute
	// chatCancelPollInterval is how often a running turn checks the task
	// store for a cancel requested on another replica.
	chatCancelPollInterval = 2 * time.Second
	// chatResumePollInterval is how often a reconnect served from the task
	// store checks whether the turn has ended.
	chatResumePollInterval = time.Second
	// chatTurnStaleAfter is when a turn still marked working is given up as
	// lost. The check for a running turn uses the same value.
	chatTurnStaleAfter = taskstore.StaleAfter
	// chatDrainCancelWait bounds how long [ChatTurns.Drain] waits for the
	// turns it canceled to record their end once the grace period is gone.
	chatDrainCancelWait = 5 * time.Second
)

// errTurnLost is the error a reconnect reports for a turn whose replica
// stopped before recording how it ended.
const errTurnLost = "the turn stopped before it finished"

// errTurnNotRecorded is the error of a turn that was not run because the task
// store could not record it.
const errTurnNotRecorded = "The assistant couldn't start this reply. Please try again."

// ChatTurns tracks the chat turns this process is running, and the recently
// finished ones still kept for replay. Boot creates one, hands it to [New]
// through [Deps], and calls [ChatTurns.Drain] on shutdown so detached turns
// get to finish; [New] makes its own when none is given.
type ChatTurns struct {
	limits  config.ChatTurnsConfig
	metrics *appmetrics.Metrics

	// mu is taken before a turn's own mu, never while holding it.
	mu    sync.Mutex
	turns map[string]*chatTurn
	// running holds the running turns, first started first, and finished the
	// ended ones still kept, first ended first.
	running, finished []*chatTurn
	// slots counts each user's running turns.
	slots map[string]int
	// buffered is the memory the frames of every turn in turns take.
	buffered int64
	wg       sync.WaitGroup
	// closing is closed when the server starts shutting down, ending every
	// stream that watches a turn (see [ChatTurns.AttachTo]).
	closing     chan struct{}
	closingOnce sync.Once

	retain, cancelPoll, resumePoll, staleAfter, drainWait time.Duration
}

// NewChatTurns returns an empty registry that keeps to limits.
func NewChatTurns(limits config.ChatTurnsConfig, metrics *appmetrics.Metrics) *ChatTurns {
	return &ChatTurns{
		limits:     limits,
		metrics:    metrics,
		turns:      map[string]*chatTurn{},
		slots:      map[string]int{},
		closing:    make(chan struct{}),
		retain:     chatTurnRetain,
		cancelPoll: chatCancelPollInterval,
		resumePoll: chatResumePollInterval,
		staleAfter: chatTurnStaleAfter,
		drainWait:  chatDrainCancelWait,
	}
}

// acquire takes one of user's slots for a running turn, or reports that all
// are taken. The caller gives it back with release.
func (c *ChatTurns) acquire(user string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.limits.MaxRunningPerUser > 0 && c.slots[user] >= c.limits.MaxRunningPerUser {
		return false
	}
	c.slots[user]++
	return true
}

func (c *ChatTurns) release(user string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.slots[user]--; c.slots[user] <= 0 {
		delete(c.slots, user)
	}
}

// add starts tracking t as running.
func (c *ChatTurns) add(t *chatTurn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.turns[t.id] = t
	c.running = append(c.running, t)
	c.metrics.SetChatTurnsRunning(len(c.running))
}

// finish moves t from the running turns to the finished ones, kept until the
// retention time is over or [ChatTurns.shrink] drops it. stored is whether the
// task store has its end.
func (c *ChatTurns) finish(t *chatTurn, stored bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t.stored = stored
	c.running = slices.DeleteFunc(c.running, func(o *chatTurn) bool { return o == t })
	c.finished = append(c.finished, t)
	// By id: a timer holding t would keep a dropped turn in memory, uncounted.
	id := t.id
	time.AfterFunc(c.retain, func() { c.forget(id) })
	c.metrics.SetChatTurnsRunning(len(c.running))
	c.shrink()
}

// forget drops a finished turn, if it is still kept.
func (c *ChatTurns) forget(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.turns[id]
	if t == nil {
		return
	}
	delete(c.turns, id)
	c.finished = slices.DeleteFunc(c.finished, func(o *chatTurn) bool { return o == t })
	c.buffered -= t.held()
	c.metrics.SetChatFramesBuffered(c.buffered)
}

// grew counts n more bytes of frames, and makes room if that is too many.
func (c *ChatTurns) grew(n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buffered += n
	c.shrink()
}

// shrink drops frames until the rest fit the limit. No answer is lost by it.
//
// Finished turns go first, first ended first: a reconnect to one is served
// from the task store. One whose end isn't stored there keeps its newest
// frames, since its done frame is the only copy a reconnect can get. If that
// isn't enough, running turns are cut to their newest frames, first started
// first. Those newest frames can add up to more than the limit; they are the
// only thing that can. The caller holds c.mu.
func (c *ChatTurns) shrink() {
	defer func() { c.metrics.SetChatFramesBuffered(c.buffered) }()
	over := func() bool {
		return c.limits.MaxBufferedBytes > 0 && c.buffered > c.limits.MaxBufferedBytes
	}
	if !over() {
		return
	}
	c.finished = slices.DeleteFunc(c.finished, func(t *chatTurn) bool {
		if !over() {
			return false
		}
		// Cut even when dropped: a slow client may still be reading it.
		c.buffered -= t.trim()
		if !t.stored {
			return false
		}
		delete(c.turns, t.id)
		c.buffered -= t.held()
		return true
	})
	for _, t := range c.running {
		if !over() {
			return
		}
		c.buffered -= t.trim()
	}
}

// chatTurn is one turn's frames, in the order they were streamed, the last
// being its done frame once it ends.
type chatTurn struct {
	id, project, contextID string
	cancel                 context.CancelFunc
	turns                  *ChatTurns
	// stored is set by [ChatTurns.finish] and guarded by its mu.
	stored bool

	mu sync.Mutex
	// frames holds the turn frame, then every later one but the first
	// dropped of them.
	frames  [][]byte
	dropped int
	size    int64 // what frames takes in memory
	done    bool
	// ended is the state the run ended in, set as soon as it returns. The
	// done frame follows once the end is recorded, which can take seconds.
	ended string
	// changed is closed and replaced on every append, waking every watcher.
	changed chan struct{}
}

func frameSize(frame []byte) int64 { return int64(cap(frame)) + chatFrameOverhead }

func (t *chatTurn) append(frame []byte, last bool) {
	if t.add(frame, last) {
		t.turns.grew(frameSize(frame))
	}
}

func (t *chatTurn) add(frame []byte, last bool) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done {
		return false
	}
	t.frames = append(t.frames, frame)
	t.size += frameSize(frame)
	t.done = last
	close(t.changed)
	t.changed = make(chan struct{})
	return true
}

// held is what t's frames take in memory.
func (t *chatTurn) held() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.size
}

// trim drops all but the turn frame and the newest frames, and returns the
// memory that freed.
func (t *chatTurn) trim() (freed int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	drop := len(t.frames) - 1 - chatTurnTail
	if drop <= 0 {
		return 0
	}
	for _, f := range t.frames[1 : 1+drop] {
		freed += frameSize(f)
	}
	// A new slice, so the old one and the frames in it can be collected.
	t.frames = append([][]byte{t.frames[0]}, t.frames[1+drop:]...)
	t.dropped += drop
	t.size -= freed
	return freed
}

// end notes that the run returned, so a cancel from here on is too late.
func (t *chatTurn) end(state string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ended = state
}

// requestCancel cancels the run, or returns the state it already ended in.
func (t *chatTurn) requestCancel() (ended string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ended == "" {
		t.cancel()
	}
	return t.ended
}

// next returns the frame at index i and the index after it, or a nil frame
// while there is none. end is set when the turn has ended and nothing follows
// that frame. changed is closed on the next append.
//
// A reader whose next frame was dropped gets nothing more until the turn ends,
// then its done frame, which carries the whole answer. That is what a
// reconnect to another replica gets.
func (t *chatTurn) next(i int) (frame []byte, after int, end bool, changed <-chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	total := t.dropped + len(t.frames)
	if i > 0 && i <= t.dropped {
		if !t.done {
			return nil, i, false, t.changed
		}
		i = total - 1
	}
	if i >= total {
		return nil, i, t.done, t.changed
	}
	at := i
	if i > 0 {
		at -= t.dropped
	}
	return t.frames[at], i + 1, t.done && i+1 == total, t.changed
}

func (c *ChatTurns) get(id string) *chatTurn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.turns[id]
}

// AttachTo makes srv's Shutdown end every stream watching a turn, instead of
// waiting for the turns to finish. Without it Shutdown would wait on those
// requests until its deadline, since a stream only ends with its turn, and the
// client would lose it at the deadline anyway. Ended early, a client
// reconnects (see chatResumeHandler) to a replica still serving, which follows
// the turn through the task store while this one drains it.
func (c *ChatTurns) AttachTo(srv *http.Server) {
	srv.RegisterOnShutdown(func() {
		c.closingOnce.Do(func() { close(c.closing) })
	})
}

// Drain waits for every running turn to finish. When ctx ends first it
// cancels the rest, so each still records its end (as interrupted) and its
// usage, and waits a few more seconds for that before giving up.
func (c *ChatTurns) Drain(ctx context.Context) {
	done := make(chan struct{})
	go func() { c.wg.Wait(); close(done) }()
	select {
	case <-done:
		return
	case <-ctx.Done():
	}
	c.mu.Lock()
	for _, t := range c.turns {
		t.cancel()
	}
	c.mu.Unlock()
	select {
	case <-done:
	case <-time.After(c.drainWait):
	}
}

// chatTurnStart is what starting a turn needs beyond the request itself.
type chatTurnStart struct {
	runner assistanta2a.AgentRunner
	store  a2astore.Store
	logger *slog.Logger
	req    assistanta2a.RunRequest
	// user is who holds the slot this turn runs in. start gives it back.
	user string
}

// start records the turn in the task store, then runs it on a context
// detached from ctx's cancellation (its values, such as the caller's bearer
// token and trace, carry over). The returned turn's first frame names the
// task, so a client can reconnect to it or cancel it. A turn that can't be
// recorded fails without running the agent.
func (c *ChatTurns) start(ctx context.Context, s chatTurnStart) *chatTurn {
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	t := &chatTurn{
		id: s.req.TaskID, project: s.req.ProjectName, contextID: s.req.ContextID,
		cancel: cancel, turns: c, changed: make(chan struct{}),
	}
	c.add(t)
	t.append(encodeFrame(map[string]any{"type": "turn", "taskId": t.id, "contextId": t.contextID}), false)

	recordErr := createChatTask(runCtx, s.store, t)
	recorded := s.store != nil && recordErr == nil

	c.wg.Add(1)

	go func() {
		defer c.wg.Done()
		defer cancel()
		if recorded {
			go watchForCancel(runCtx, s.store, t, c.cancelPoll, s.logger)
		}

		var result assistanta2a.RunResult
		if recordErr == nil {
			result = runChatTurn(runCtx, s, t)
		} else {
			// Other replicas couldn't see this turn running, and would take a
			// "yes" sent meanwhile as an answer to the reply before it.
			s.logger.Error("http.chatstream.task_create_failed", "taskId", t.id, "error", recordErr.Error())
			result = assistanta2a.RunResult{State: assistanta2a.RunFailed, Error: errTurnNotRecorded, Reason: "internal"}
		}
		done := doneFrame(result)
		t.end(done["state"].(string))
		if result.State == assistanta2a.RunFailed {
			s.logger.Error("http.chatstream.failed", "taskId", t.id, "contextId", t.contextID,
				"projectName", t.project, "error", result.Error, "reason", result.Reason)
		}
		stored := recorded && finishChatTask(s.store, t, result, s.logger)
		// Before the done frame, so a client that sees it can send again.
		c.release(s.user)
		t.append(encodeFrame(done), true)
		c.finish(t, stored)
	}()
	return t
}

// runChatTurn runs the agent for t. The turn has its own goroutine, so a
// panic in the agent or the stream sink would otherwise crash the server
// rather than one request. (The agent loop has a goroutine of its own, where
// a tool panics: see [agentcore.PanicError].) It is logged with its stack and becomes a
// failed run with reason internal, so the turn still ends, is recorded as
// failed and sends its done frame.
func runChatTurn(ctx context.Context, s chatTurnStart, t *chatTurn) (result assistanta2a.RunResult) {
	defer func() {
		if p := recover(); p != nil {
			s.logger.Error("http.chatstream.panic", "taskId", t.id, "contextId", t.contextID,
				"projectName", t.project, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			result = assistanta2a.RunResult{
				State: assistanta2a.RunFailed, Error: "Agent run failed", Reason: "internal",
			}
		}
	}()
	return s.runner.Run(ctx, s.req, &chatStreamSink{turn: t})
}

// doneFrame is the wire shape of a turn's end:
//
//	{"type":"done","state":"completed","text":"..."}
//	{"type":"done","state":"failed","error":"...","reason":"model_unavailable"}
//	{"type":"done","state":"canceled"}
//
// text is the final answer and comes only with completed. error and reason
// come only with failed; reason is one of the codes in [assistanta2a.RunResult].
func doneFrame(r assistanta2a.RunResult) map[string]any {
	frame := map[string]any{"type": "done"}
	switch r.State {
	case assistanta2a.RunCanceled:
		frame["state"] = "canceled"
	case assistanta2a.RunFailed:
		frame["state"] = "failed"
		msg := r.Error
		if msg == "" {
			msg = "Agent run failed"
		}
		frame["error"] = msg
		reason := r.Reason
		if reason == "" {
			reason = "internal"
		}
		frame["reason"] = reason
	default:
		frame["state"] = "completed"
		if r.Text != "" {
			frame["text"] = r.Text
		}
	}
	return frame
}

func encodeFrame(frame map[string]any) []byte {
	encoded, err := json.Marshal(frame)
	if err != nil {
		// Every frame is built from strings, numbers and slices of them.
		panic("chat stream: unencodable frame: " + err.Error())
	}
	return encoded
}

// streamTurn writes t's frames from index after on to out until the turn
// ends, the client goes away (a write fails or ctx ends), or the server
// starts shutting down (closing). It never affects the turn itself.
//
// It heartbeats through the silent stretches of a turn (model thinking, slow
// tool calls) so an idle-closing proxy in front of us — the portal's, today —
// doesn't cut the stream (see package sse), and stops before the done frame,
// which is always the last thing sent.
func streamTurn(ctx context.Context, closing <-chan struct{}, out *sse.Writer, t *chatTurn, after int) {
	stopKeepAlive := out.KeepAlive(chatStreamKeepAlive)
	defer stopKeepAlive()
	i := after
	for {
		frame, next, end, changed := t.next(i)
		if end {
			stopKeepAlive()
		}
		if frame != nil {
			if err := out.Data(frame); err != nil {
				return
			}
			i = next
		}
		if end {
			return
		}
		if frame != nil {
			continue
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return
		case <-closing:
			return
		}
	}
}

// ── task store record ──

// createChatTask records t as running. With no store there is nothing to
// record it in, and that is not an error.
func createChatTask(ctx context.Context, store a2astore.Store, t *chatTurn) error {
	if store == nil {
		return nil
	}
	now := time.Now().UTC()
	task := &a2a.Task{
		ID:        a2a.TaskID(t.id),
		ContextID: t.contextID,
		Status:    a2a.TaskStatus{State: a2a.TaskStateWorking, Timestamp: &now},
		Metadata:  map[string]any{chatTaskProjectKey: t.project, chatTaskOriginKey: chatTaskOrigin},
	}
	ctx, cancel := context.WithTimeout(ctx, chatTaskRecordTimeout)
	defer cancel()
	_, err := store.Create(ctx, task)
	return err
}

// updateChatTask reads the task, applies edit, and writes it back, retrying
// when another writer got there first. edit returns false to leave the task
// as it is.
func updateChatTask(ctx context.Context, store a2astore.Store, id string, edit func(*a2a.Task) bool) error {
	for attempt := 0; ; attempt++ {
		stored, err := store.Get(ctx, a2a.TaskID(id))
		if err != nil {
			return err
		}
		task := *stored.Task
		task.Metadata = maps.Clone(stored.Task.Metadata)
		if task.Metadata == nil {
			task.Metadata = map[string]any{}
		}
		if !edit(&task) {
			return nil
		}
		_, err = store.Update(ctx, &a2astore.UpdateRequest{Task: &task, PrevTask: stored.Task, PrevVersion: stored.Version})
		if errors.Is(err, a2astore.ErrConcurrentModification) && attempt < 3 {
			continue
		}
		return err
	}
}

// finishChatTask records how the turn ended. It runs after the turn, on its
// own bounded context, so a turn canceled by the user still gets its end
// written. It reports whether the end was written.
func finishChatTask(store a2astore.Store, t *chatTurn, r assistanta2a.RunResult, logger *slog.Logger) bool {
	ctx, cancel := context.WithTimeout(context.Background(), chatTaskRecordTimeout)
	defer cancel()
	now := time.Now().UTC()
	err := updateChatTask(ctx, store, t.id, func(task *a2a.Task) bool {
		task.Status = a2a.TaskStatus{Timestamp: &now}
		switch r.State {
		case assistanta2a.RunCanceled:
			task.Status.State = a2a.TaskStateCanceled
		case assistanta2a.RunFailed:
			task.Status.State = a2a.TaskStateFailed
			frame := doneFrame(r)
			task.Metadata[chatTaskReasonKey] = frame["reason"]
			task.Metadata[chatTaskErrorKey] = frame["error"]
		default:
			task.Status.State = a2a.TaskStateCompleted
			if r.Text != "" {
				task.Status.Message = a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(r.Text))
			}
		}
		return true
	})
	if err != nil {
		logger.Warn("http.chatstream.task_finish_failed", "taskId", t.id, "error", err.Error())
	}
	return err == nil
}

// watchForCancel cancels t when another replica records a cancel request on
// its task. It stops when the turn does.
func watchForCancel(ctx context.Context, store a2astore.Store, t *chatTurn, every time.Duration, logger *slog.Logger) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		stored, err := store.Get(ctx, a2a.TaskID(t.id))
		if err != nil {
			if ctx.Err() == nil {
				logger.Debug("http.chatstream.cancel_poll_failed", "taskId", t.id, "error", err.Error())
			}
			continue
		}
		if requested, _ := stored.Task.Metadata[chatTaskCancelKey].(bool); requested {
			logger.Info("http.chatstream.canceled", "taskId", t.id, "via", "task store")
			t.cancel()
			return
		}
	}
}

// doneFrameFromTask is the done frame for a turn read back from the task
// store, or nil while it is still running.
func doneFrameFromTask(task *a2a.Task) map[string]any {
	switch task.Status.State {
	case a2a.TaskStateCompleted:
		r := assistanta2a.RunResult{State: assistanta2a.RunCompleted}
		if msg := task.Status.Message; msg != nil {
			// Concatenated as stored, not through UserText, which trims and
			// space-joins: the answer must read back exactly as it streamed.
			for _, p := range msg.Parts {
				r.Text += p.Text()
			}
		}
		return doneFrame(r)
	case a2a.TaskStateFailed, a2a.TaskStateRejected:
		r := assistanta2a.RunResult{State: assistanta2a.RunFailed}
		r.Error, _ = task.Metadata[chatTaskErrorKey].(string)
		r.Reason, _ = task.Metadata[chatTaskReasonKey].(string)
		return doneFrame(r)
	case a2a.TaskStateCanceled:
		return doneFrame(assistanta2a.RunResult{State: assistanta2a.RunCanceled})
	}
	return nil
}

// storedTurnEnd is the done frame for a turn read back from the task store,
// or nil while it may still be running. A turn still marked working long
// after its deadline is lost: its replica stopped before recording the end.
// The task is left as it is, so nothing overwrites a result that does arrive.
func storedTurnEnd(task *a2a.Task, staleAfter time.Duration) map[string]any {
	if frame := doneFrameFromTask(task); frame != nil {
		return frame
	}
	if task.Status.Timestamp != nil && time.Since(*task.Status.Timestamp) > staleAfter {
		return doneFrame(assistanta2a.RunResult{State: assistanta2a.RunFailed, Error: errTurnLost, Reason: "internal"})
	}
	return nil
}

// ── resume and cancel endpoints ──

// chatTurnTarget authenticates and authorizes a request naming one turn, and
// finds it: in this process when it ran here, else in the task store. A turn
// that does not exist, or belongs to another project or conversation, is a
// 404 either way, so a caller cannot probe for other projects' task ids.
// reads is set when the response carries what was said, which takes permission
// to read the project's messages on top of permission to start turns. Both
// are decided before the lookup, so a refusal says nothing about the turn.
func chatTurnTarget(w http.ResponseWriter, r *http.Request, turns *ChatTurns, store a2astore.Store,
	authenticator auth.Authenticator, authorizer auth.Authorizer, reads bool, logger *slog.Logger,
) (local *chatTurn, stored *a2astore.StoredTask, ok bool) {
	ctx := r.Context()
	principal, err := authenticateBearer(ctx, authenticator, r)
	if err != nil {
		writeAuthErrWith(w, logger, err, "Authentication failed")
		return nil, nil, false
	}
	contextID, taskID := r.PathValue("contextId"), r.PathValue("taskId")
	projectName := r.URL.Query().Get("projectId")
	if projectName == "" {
		writeAuthError(w, http.StatusBadRequest, "projectId query parameter is required")
		return nil, nil, false
	}
	if err := authorizer.AuthorizeProject(ctx, principal, projectName); err != nil {
		writeAuthErrWith(w, logger, err, "Authorization failed")
		return nil, nil, false
	}
	if reads {
		if err := authorizer.AuthorizeConversationRead(ctx, principal, projectName); err != nil {
			writeAuthErrWith(w, logger, err, "Authorization failed")
			return nil, nil, false
		}
	}
	if t := turns.get(taskID); t != nil {
		if t.project != projectName || t.contextID != contextID {
			writeAuthError(w, http.StatusNotFound, "Turn not found")
			return nil, nil, false
		}
		return t, nil, true
	}
	if store != nil {
		st, err := store.Get(ctx, a2a.TaskID(taskID))
		switch {
		case errors.Is(err, a2a.ErrTaskNotFound):
		case err != nil:
			logger.Error("http.chatstream.task_get_failed", "taskId", taskID, "error", err.Error())
			writeAuthError(w, http.StatusInternalServerError, "Could not read the turn")
			return nil, nil, false
		case assistanta2a.ProjectName(nil, st.Task.Metadata) == projectName && st.Task.ContextID == contextID:
			return nil, st, true
		}
	}
	writeAuthError(w, http.StatusNotFound, "Turn not found")
	return nil, nil, false
}

// chatResumeHandler serves GET /chat/conversations/{contextId}/turns/{taskId}:
// the same SSE stream the turn's sendmessage returned, for a client that lost
// it. On the replica that ran the turn it replays every frame from the first,
// or from index `after` (the count of frames the client already has, the turn
// frame included), then follows the turn live. Anywhere else it sends the turn
// frame, waits for the turn to end, and sends its done frame, whose text is
// the whole answer of a completed turn. A turn the task store still shows
// running long after its deadline ends with a failed done frame. It returns
// what was said, so the caller must be allowed to read the project's messages.
func chatResumeHandler(turns *ChatTurns, store a2astore.Store, authenticator auth.Authenticator, authorizer auth.Authorizer, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		local, stored, ok := chatTurnTarget(w, r, turns, store, authenticator, authorizer, true, logger)
		if !ok {
			return
		}
		after := 0
		if v := r.URL.Query().Get("after"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				writeAuthError(w, http.StatusBadRequest, "after must be a non-negative integer")
				return
			}
			after = n
		}
		out, ok := startSSE(w)
		if !ok {
			return
		}
		if local != nil {
			streamTurn(r.Context(), turns.closing, out, local, after)
			return
		}
		waitStoredTurn(r.Context(), turns.closing, out, store, stored, turns.resumePoll, turns.staleAfter, logger)
	}
}

// waitStoredTurn serves a reconnect from the task store: the turn frame, then
// the done frame once the task ends. It heartbeats like [streamTurn].
func waitStoredTurn(ctx context.Context, closing <-chan struct{}, out *sse.Writer, store a2astore.Store, stored *a2astore.StoredTask,
	every, staleAfter time.Duration, logger *slog.Logger,
) {
	stopKeepAlive := out.KeepAlive(chatStreamKeepAlive)
	defer stopKeepAlive()
	task := stored.Task
	if err := out.Data(encodeFrame(map[string]any{"type": "turn", "taskId": string(task.ID), "contextId": task.ContextID})); err != nil {
		return
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if frame := storedTurnEnd(task, staleAfter); frame != nil {
			stopKeepAlive()
			_ = out.Data(encodeFrame(frame))
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-closing:
			return
		case <-tick.C:
		}
		st, err := store.Get(ctx, task.ID)
		if err != nil {
			if ctx.Err() == nil {
				logger.Warn("http.chatstream.resume_poll_failed", "taskId", string(task.ID), "error", err.Error())
			}
			continue
		}
		task = st.Task
	}
}

// chatCancelHandler serves POST
// /chat/conversations/{contextId}/turns/{taskId}/cancel: stop a running turn.
// It answers 202 once the cancel is requested, not once the turn stopped; the
// done frame says how it ended, normally canceled (stored in history as
// interrupted). A turn running on another replica is canceled through the task
// store within a couple of seconds. A turn that already ended, or that a
// reconnect would report as lost, is a 409 naming its state.
func chatCancelHandler(turns *ChatTurns, store a2astore.Store, authenticator auth.Authenticator, authorizer auth.Authorizer, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		local, stored, ok := chatTurnTarget(w, r, turns, store, authenticator, authorizer, false, logger)
		if !ok {
			return
		}
		if local != nil {
			if state := local.requestCancel(); state != "" {
				writeTurnEnded(w, state)
				return
			}
			logger.Info("http.chatstream.canceled", "taskId", local.id, "via", "local")
			writeJSON(w, http.StatusAccepted, map[string]string{"state": "canceling"})
			return
		}
		// The turn can end between the read above and the write below, so the
		// state that decides is the one the write is based on.
		var ended map[string]any
		err := updateChatTask(r.Context(), store, string(stored.Task.ID), func(task *a2a.Task) bool {
			if ended = storedTurnEnd(task, turns.staleAfter); ended != nil {
				return false
			}
			task.Metadata[chatTaskCancelKey] = true
			return true
		})
		if err != nil {
			logger.Error("http.chatstream.cancel_record_failed", "taskId", string(stored.Task.ID), "error", err.Error())
			writeAuthError(w, http.StatusInternalServerError, "Could not cancel the turn")
			return
		}
		if ended != nil {
			writeTurnEnded(w, ended["state"])
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"state": "canceling"})
	}
}

func writeTurnEnded(w http.ResponseWriter, state any) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": "The turn already ended", "state": state})
}

// startSSE sends the event-stream response headers.
func startSSE(w http.ResponseWriter) (*sse.Writer, bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeAuthError(w, http.StatusInternalServerError, "Streaming not supported")
		return nil, false
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	return sse.NewWriter(w, flusher), true
}
