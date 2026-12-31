package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	a2astore "github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"

	assistanta2a "github.com/milo-os/assistant/internal/a2a"
	"github.com/milo-os/assistant/internal/auth"
	"github.com/milo-os/assistant/internal/config"
	"github.com/milo-os/assistant/internal/logger"
)

// fakeRunner is a scriptable [assistanta2a.AgentRunner] standing in for the
// model/tool loop: it streams its reply as two text deltas and echoes a
// findings marker when asked to diagnose, mirroring the e2e mock model. The
// diagnose branch also reports one tool call, so the activity events have a
// path through the real server stack.
type fakeRunner struct{}

// diagnoseTool is the tool fakeRunner reports running on the diagnose branch.
const diagnoseTool = "streamco__pipeline_diagnose"

func (fakeRunner) Run(_ context.Context, req assistanta2a.RunRequest, sink assistanta2a.RunSink) assistanta2a.RunResult {
	var text string
	if strings.Contains(strings.ToLower(req.UserText), "diagnose") {
		text = "Pipeline p-1 findings: CONSUMER_LAG detected."
		sink.OnToolStart(assistanta2a.ToolActivity{ID: "call-1", Name: diagnoseTool, Summary: "pipeline=p-1"})
		sink.OnToolFinish(assistanta2a.ToolActivity{
			ID: "call-1", Name: diagnoseTool, OK: true, Elapsed: 1200 * time.Millisecond,
		})
	} else {
		text = "Patch here — how can I help with this project?"
	}
	// Stream in two chunks to exercise artifact create + append.
	mid := len(text) / 2
	sink.OnTextDelta(text[:mid])
	sink.OnTextDelta(text[mid:])
	return assistanta2a.RunResult{State: assistanta2a.RunCompleted, Text: text}
}

const (
	goodToken  = "good"
	wrongToken = "wrong"
	project    = "demo-project"
)

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	return newTestServerWithCompactor(t, nil)
}

// newTestServerWithCompactor is [newTestServer] plus an injectable
// [assistanta2a.Compactor], for the POST /v1alpha1/compact tests — every other
// caller passes nil (matching production before a Runner implementing
// Compactor exists) and gets identical behavior to newTestServer.
func newTestServerWithCompactor(t *testing.T, compactor assistanta2a.Compactor) *httptest.Server {
	t.Helper()
	cfg := testConfig(t)
	log := logger.Silent()
	authn, authz := testAuth()
	app := New(Deps{
		Config:        cfg,
		Logger:        log,
		Authenticator: authn,
		Authorizer:    authz,
		Runner:        fakeRunner{},
		Compactor:     compactor,
	})
	srv := httptest.NewServer(app)
	t.Cleanup(srv.Close)
	return srv
}

// testConfig is the config every server test boots with.
func testConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load(config.MapGetenv(map[string]string{
		"MODEL_MODE":                "mock",
		"AUTHN_TOKENREVIEW_API_URL": "https://control-plane.test",
		"AUTHZ_SAR_API_URL":         "https://control-plane.test",
		"PUBLIC_BASE_URL":           "http://assistant.test",
	}))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// stubAuthenticator resolves a fixed token→subject map. The server tests
// exercise the middleware's use of the [auth.Authenticator] seam — that a
// missing or unknown token is a 401, and that the resolved subject reaches the
// authorizer — none of which depends on how identity is really established.
// The live TokenReview path is covered in internal/auth against a fake
// reviewer, so nothing here needs a control plane.
type stubAuthenticator map[string]string

func (s stubAuthenticator) Authenticate(_ context.Context, token string) (auth.Principal, error) {
	subject, ok := s[token]
	if !ok {
		return auth.Principal{}, auth.Unauthenticated("Unknown or invalid bearer token")
	}
	return auth.Principal{Subject: subject}, nil
}

// stubAuthorizer allows a fixed subject→projects map, mirroring the decisions a
// SubjectAccessReview would return, so the middleware's 403 paths stay covered
// without a control plane.
type stubAuthorizer map[string][]string

func (s stubAuthorizer) AuthorizeProject(_ context.Context, p auth.Principal, projectName string) error {
	if slices.Contains(s[p.Subject], projectName) {
		return nil
	}
	return auth.Unauthorized("Subject may not act on project " + projectName)
}

func (s stubAuthorizer) AuthorizeConversationRead(ctx context.Context, p auth.Principal, projectName string) error {
	return s.AuthorizeProject(ctx, p, projectName)
}

// createOnlyAuthorizer lets a subject start turns but never read messages,
// like a caller holding only the conversation-creator role.
type createOnlyAuthorizer struct{ stubAuthorizer }

func (createOnlyAuthorizer) AuthorizeConversationRead(_ context.Context, _ auth.Principal, projectName string) error {
	return auth.Unauthorized("Subject may not read project " + projectName)
}

// testAuth returns the identity and access decisions the server tests assume:
// alice may act on the test project, bob only on another one.
func testAuth() (stubAuthenticator, stubAuthorizer) {
	return stubAuthenticator{goodToken: "alice", wrongToken: "bob"},
		stubAuthorizer{"alice": {project}, "bob": {"other-project"}}
}

// ── request helpers ───────────────────────────────────────────

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// task decodes the result as an [a2a.Task]. SendMessage wraps its result in a
// StreamResponse oneOf ({"task": …}); GetTask and CancelTask return a bare Task.
func (r rpcResponse) task(t *testing.T) *a2a.Task {
	t.Helper()
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(r.Result, &probe); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if _, wrapped := probe["task"]; wrapped {
		var sr a2a.StreamResponse
		if err := json.Unmarshal(r.Result, &sr); err != nil {
			t.Fatalf("decode StreamResponse: %v", err)
		}
		task, ok := sr.Event.(*a2a.Task)
		if !ok {
			t.Fatalf("wrapped result is %T, want *a2a.Task", sr.Event)
		}
		return task
	}
	var task a2a.Task
	if err := json.Unmarshal(r.Result, &task); err != nil {
		t.Fatalf("decode bare Task: %v", err)
	}
	return &task
}

func sendMessageParams(project, text string) map[string]any {
	msg := map[string]any{
		"messageId": "m-1",
		"role":      "ROLE_USER",
		"parts":     []any{map[string]any{"text": text}},
	}
	if project != "" {
		msg["metadata"] = map[string]any{"projectName": project}
	}
	return map[string]any{"message": msg}
}

func rpc(t *testing.T, srv *httptest.Server, token, method string, params any, id any) *http.Response {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/a2a", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func decodeRPC(t *testing.T, res *http.Response) rpcResponse {
	t.Helper()
	defer res.Body.Close()
	var r rpcResponse
	if err := json.NewDecoder(res.Body).Decode(&r); err != nil {
		t.Fatalf("decode rpc response: %v", err)
	}
	return r
}

// ── health + card ─────────────────────────────────────────────

func TestHealthz(t *testing.T) {
	srv := newTestServer(t)
	res, err := srv.Client().Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("status = %d", res.StatusCode)
	}
	var body map[string]string
	_ = json.NewDecoder(res.Body).Decode(&body)
	if body["status"] != "ok" {
		t.Errorf("body = %v", body)
	}
}

func TestAgentCard(t *testing.T) {
	srv := newTestServer(t)
	for _, path := range []string{"/.well-known/agent-card.json", "/.well-known/agent.json"} {
		res, err := srv.Client().Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		var card a2a.AgentCard
		if err := json.NewDecoder(res.Body).Decode(&card); err != nil {
			t.Fatalf("%s: decode card: %v", path, err)
		}
		res.Body.Close()
		if card.Name != "Patch" {
			t.Errorf("%s: name = %q", path, card.Name)
		}
		if len(card.SupportedInterfaces) != 1 || card.SupportedInterfaces[0].URL != "http://assistant.test/a2a" {
			t.Errorf("%s: interfaces = %+v", path, card.SupportedInterfaces)
		}
		if card.SupportedInterfaces[0].ProtocolVersion != a2a.Version {
			t.Errorf("%s: protocol version = %q", path, card.SupportedInterfaces[0].ProtocolVersion)
		}
		if !card.Capabilities.Streaming {
			t.Errorf("%s: streaming capability should be true", path)
		}
		// The flag is a prerequisite, not a nicety: a2aclient short-circuits
		// GetExtendedAgentCard unless the PUBLIC card advertises it.
		if !card.Capabilities.ExtendedAgentCard {
			t.Errorf("%s: extendedAgentCard capability should be true", path)
		}
		if _, ok := card.SecuritySchemes["bearer"]; !ok {
			t.Errorf("%s: bearer security scheme missing", path)
		}
		// The public card stays generic: exactly the one skill, no provider
		// service names, tool names or endpoints.
		if len(card.Skills) != 1 || card.Skills[0].ID != "project-assistant" {
			t.Errorf("%s: skills = %+v, want only project-assistant", path, card.Skills)
		}
	}
}

// ── auth ──────────────────────────────────────────────────────

func TestAuth(t *testing.T) {
	srv := newTestServer(t)

	t.Run("401 without token", func(t *testing.T) {
		res := rpc(t, srv, "", "SendMessage", sendMessageParams(project, "hi"), 1)
		defer res.Body.Close()
		if res.StatusCode != 401 {
			t.Fatalf("status = %d", res.StatusCode)
		}
		if res.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("missing WWW-Authenticate header")
		}
	})

	t.Run("401 unknown token", func(t *testing.T) {
		res := rpc(t, srv, "nope", "SendMessage", sendMessageParams(project, "hi"), 1)
		defer res.Body.Close()
		if res.StatusCode != 401 {
			t.Fatalf("status = %d", res.StatusCode)
		}
	})

	t.Run("403 ungranted project", func(t *testing.T) {
		res := rpc(t, srv, wrongToken, "SendMessage", sendMessageParams(project, "hi"), 1)
		defer res.Body.Close()
		if res.StatusCode != 403 {
			t.Fatalf("status = %d", res.StatusCode)
		}
	})

	t.Run("200 good token granted project", func(t *testing.T) {
		res := rpc(t, srv, goodToken, "SendMessage", sendMessageParams(project, "hi"), 1)
		defer res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("status = %d", res.StatusCode)
		}
	})
}

// ── SendMessage ───────────────────────────────────────────────

func TestSendMessage(t *testing.T) {
	srv := newTestServer(t)
	res := rpc(t, srv, goodToken, "SendMessage", sendMessageParams(project, "Diagnose pipeline p-1"), "send-1")
	r := decodeRPC(t, res)
	if r.Error != nil {
		t.Fatalf("unexpected error: %+v", r.Error)
	}
	task := r.task(t)
	if task.Status.State != a2a.TaskStateCompleted {
		t.Errorf("state = %q, want completed", task.Status.State)
	}
	// The streamed answer folded into the response artifact.
	if got := artifactText(task); !strings.Contains(got, "CONSUMER_LAG") {
		t.Errorf("artifact text = %q, want it to contain CONSUMER_LAG", got)
	}
	// And into the final status message.
	if task.Status.Message == nil || !strings.Contains(partsText(task.Status.Message.Parts), "CONSUMER_LAG") {
		t.Errorf("status message = %+v", task.Status.Message)
	}
}

func TestSendMessage_ServesAnyRequestedVersion(t *testing.T) {
	srv := newTestServer(t)
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": "v", "method": "SendMessage",
		"params": sendMessageParams(project, "hi"),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"", "0.3", "1.0"} {
		t.Run("version "+version, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/a2a", bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+goodToken)
			if version != "" {
				req.Header.Set(a2a.SvcParamVersion, version)
			}
			res, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			r := decodeRPC(t, res)
			if r.Error != nil {
				t.Fatalf("unexpected error: %+v", r.Error)
			}
			if state := r.task(t).Status.State; state != a2a.TaskStateCompleted {
				t.Errorf("state = %q, want completed", state)
			}
		})
	}
}

func TestSendMessage_MissingProjectNameIsInvalidParams(t *testing.T) {
	srv := newTestServer(t)
	res := rpc(t, srv, goodToken, "SendMessage", sendMessageParams("", "hi"), "x")
	r := decodeRPC(t, res)
	if r.Error == nil || r.Error.Code != -32602 {
		t.Fatalf("want -32602 invalid params, got %+v", r.Error)
	}
}

// ── GetTask ───────────────────────────────────────────────────

func TestGetTask(t *testing.T) {
	srv := newTestServer(t)
	sent := decodeRPC(t, rpc(t, srv, goodToken, "SendMessage", sendMessageParams(project, "hi"), "s"))
	taskID := sent.task(t).ID

	got := decodeRPC(t, rpc(t, srv, goodToken, "GetTask", map[string]any{"id": string(taskID)}, "g"))
	if got.Error != nil {
		t.Fatalf("GetTask error: %+v", got.Error)
	}
	if got.task(t).ID != taskID {
		t.Errorf("task id mismatch")
	}
}

func TestGetTask_403ForUngrantedProject(t *testing.T) {
	srv := newTestServer(t)
	sent := decodeRPC(t, rpc(t, srv, goodToken, "SendMessage", sendMessageParams(project, "hi"), "s"))
	taskID := sent.task(t).ID

	res := rpc(t, srv, wrongToken, "GetTask", map[string]any{"id": string(taskID)}, "g")
	defer res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatalf("status = %d, want 403", res.StatusCode)
	}
}

// TestTaskReads_RefuseTaskWithNoOwner pins that GetTask and CancelTask refuse a
// stored task with no projectName (written before owner stamping existed, or
// by a non-executor path), even for a caller with grants, and that the refusal
// is byte-identical to the one for another project's task.
func TestTaskReads_RefuseTaskWithNoOwner(t *testing.T) {
	for _, method := range []string{"GetTask", "CancelTask"} {
		t.Run(method, func(t *testing.T) {
			store := a2astore.NewInMemory(&a2astore.InMemoryStoreConfig{
				Authenticator: func(context.Context) (string, error) { return "assistant", nil },
			})
			srv := newTestServerWithStore(t, store)
			seedWorkingTask(t, store, "ownerless", "")
			seedWorkingTask(t, store, "owned", project)

			read := func(token string, id a2a.TaskID) (int, string) {
				res := rpc(t, srv, token, method, map[string]any{"id": string(id)}, "r")
				body, _ := io.ReadAll(res.Body)
				res.Body.Close()
				return res.StatusCode, string(body)
			}
			ownerlessStatus, ownerlessBody := read(goodToken, "ownerless")
			if ownerlessStatus != http.StatusForbidden {
				t.Fatalf("ownerless task: status = %d, want 403 (body %s)", ownerlessStatus, ownerlessBody)
			}
			foreignStatus, foreignBody := read(wrongToken, "owned")
			if foreignStatus != ownerlessStatus || foreignBody != ownerlessBody {
				t.Errorf("responses differ:\n no owner:    %d %s\n not yours:   %d %s",
					ownerlessStatus, ownerlessBody, foreignStatus, foreignBody)
			}
			if strings.Contains(foreignBody, project) {
				t.Errorf("refusal names the owning project: %s", foreignBody)
			}
			if got := storedTaskState(t, store, "ownerless"); got != a2a.TaskStateWorking {
				t.Errorf("ownerless task state = %s, want it untouched", got)
			}
		})
	}
}

func storedTaskState(t *testing.T, store a2astore.Store, id a2a.TaskID) a2a.TaskState {
	t.Helper()
	got, err := store.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	return got.Task.Status.State
}

// ── task continuation ─────────────────────────────────────────

// newTestServerWithStore is [newTestServer] over a store the test can seed and
// inspect directly.
func newTestServerWithStore(t *testing.T, store a2astore.Store) *httptest.Server {
	t.Helper()
	authn, authz := testAuth()
	srv := httptest.NewServer(New(Deps{
		Config:        testConfig(t),
		Logger:        logger.Silent(),
		Authenticator: authn,
		Authorizer:    authz,
		Runner:        fakeRunner{},
		TaskStore:     store,
	}))
	t.Cleanup(srv.Close)
	return srv
}

// seedWorkingTask stores a non-terminal task owned by owner, so a2a-go would
// accept a continuation of it if nothing else stood in the way.
func seedWorkingTask(t *testing.T, store a2astore.Store, id a2a.TaskID, owner string) {
	t.Helper()
	task := &a2a.Task{
		ID:        id,
		ContextID: "ctx-victim",
		Status:    a2a.TaskStatus{State: a2a.TaskStateWorking},
		History:   []*a2a.Message{a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("victim turn"))},
	}
	if owner != "" {
		task.SetMeta("projectName", owner)
	}
	if _, err := store.Create(context.Background(), task); err != nil {
		t.Fatalf("seed task: %v", err)
	}
}

func continueParams(taskID a2a.TaskID, project, text string) map[string]any {
	p := sendMessageParams(project, text)
	p["message"].(map[string]any)["taskId"] = string(taskID)
	return p
}

func storedHistory(t *testing.T, store a2astore.Store, id a2a.TaskID) []*a2a.Message {
	t.Helper()
	got, err := store.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	return got.Task.History
}

// TestSendMessage_RefusesAnotherProjectsTask pins project isolation on task
// continuation: a caller authorized for its own project cannot name another
// project's taskId and have its message appended to (and run against) that
// task. a2a-go appends to history before the executor runs, so the refusal
// must come at the auth boundary, and it must not name the owning project.
func TestSendMessage_RefusesAnotherProjectsTask(t *testing.T) {
	tests := []struct {
		name    string
		owner   string
		project string // project the attacker's message names
	}{
		{name: "caller's own project", owner: project, project: "other-project"},
		{name: "no project on the message", owner: project, project: ""},
		{name: "task with no recorded owner", owner: "", project: "other-project"},
	}
	for _, tc := range tests {
		for _, method := range []string{"SendMessage", "SendStreamingMessage"} {
			t.Run(tc.name+"/"+method, func(t *testing.T) {
				store := a2astore.NewInMemory(&a2astore.InMemoryStoreConfig{
					Authenticator: func(context.Context) (string, error) { return "assistant", nil },
				})
				srv := newTestServerWithStore(t, store)
				const victim a2a.TaskID = "victim-task"
				seedWorkingTask(t, store, victim, tc.owner)
				before := len(storedHistory(t, store, victim))

				res := rpc(t, srv, wrongToken, method, continueParams(victim, tc.project, "hijack"), "x")
				body, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if res.StatusCode != http.StatusForbidden {
					t.Fatalf("status = %d, want 403 (body %s)", res.StatusCode, body)
				}
				if strings.Contains(string(body), project) {
					t.Errorf("refusal names the owning project: %s", body)
				}
				if after := len(storedHistory(t, store, victim)); after != before {
					t.Fatalf("victim history grew from %d to %d messages", before, after)
				}
			})
		}
	}
}

func TestSendMessage_ContinuesOwnProjectsTask(t *testing.T) {
	store := a2astore.NewInMemory(&a2astore.InMemoryStoreConfig{
		Authenticator: func(context.Context) (string, error) { return "assistant", nil },
	})
	srv := newTestServerWithStore(t, store)
	const id a2a.TaskID = "own-task"
	seedWorkingTask(t, store, id, project)

	r := decodeRPC(t, rpc(t, srv, goodToken, "SendMessage", continueParams(id, project, "hi again"), "x"))
	if r.Error != nil {
		t.Fatalf("same-project continuation failed: %+v", r.Error)
	}
	if got := r.task(t); got.ID != id || got.Status.State != a2a.TaskStateCompleted {
		t.Fatalf("task = %s in %q, want %s completed", got.ID, got.Status.State, id)
	}
	if n := len(storedHistory(t, store, id)); n < 2 {
		t.Fatalf("history has %d messages, want the continuation appended", n)
	}
}

// failingStore fails every lookup, standing in for an unreachable database.
type failingStore struct{ a2astore.Store }

func (failingStore) Get(context.Context, a2a.TaskID) (*a2astore.StoredTask, error) {
	return nil, errors.New("connection refused")
}

// TestTaskLookupFailureFailsClosed: when the store cannot say who owns a task,
// the request is refused rather than passed down without a project check.
func TestTaskLookupFailureFailsClosed(t *testing.T) {
	srv := newTestServerWithStore(t, failingStore{})
	for _, tc := range []struct {
		method string
		params any
	}{
		{"GetTask", map[string]any{"id": "t-1"}},
		{"CancelTask", map[string]any{"id": "t-1"}},
		{"SendMessage", continueParams("t-1", project, "hi")},
	} {
		t.Run(tc.method, func(t *testing.T) {
			res := rpc(t, srv, goodToken, tc.method, tc.params, "x")
			res.Body.Close()
			if res.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", res.StatusCode)
			}
		})
	}
}

// ── CancelTask ────────────────────────────────────────────────

func TestCancelTask(t *testing.T) {
	srv := newTestServer(t)

	t.Run("terminal task not cancelable", func(t *testing.T) {
		sent := decodeRPC(t, rpc(t, srv, goodToken, "SendMessage", sendMessageParams(project, "hi"), "s"))
		taskID := sent.task(t).ID
		r := decodeRPC(t, rpc(t, srv, goodToken, "CancelTask", map[string]any{"id": string(taskID)}, "c"))
		if r.Error == nil || r.Error.Code != -32002 {
			t.Fatalf("want -32002 not-cancelable, got %+v", r.Error)
		}
	})

	t.Run("unknown task not found", func(t *testing.T) {
		r := decodeRPC(t, rpc(t, srv, goodToken, "CancelTask", map[string]any{"id": "does-not-exist"}, "c"))
		if r.Error == nil || r.Error.Code != -32001 {
			t.Fatalf("want -32001 not-found, got %+v", r.Error)
		}
	})
}

// ── JSON-RPC framing ──────────────────────────────────────────

// TestUnknownMethod pins deny-by-default: an unknown method is rejected at the
// auth boundary (403) rather than reaching the JSON-RPC handler (which would
// answer -32601). Denying here keeps a2a-go from dispatching methods this
// service has not project-scoped.
func TestUnknownMethod(t *testing.T) {
	srv := newTestServer(t)
	res := rpc(t, srv, goodToken, "does/notexist", map[string]any{}, "x")
	defer res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatalf("status = %d, want 403", res.StatusCode)
	}
}

// TestNonGatedMethodsDenied is the regression pin for the cross-project data
// disclosure: a2a-go v2 dispatches ListTasks and SubscribeToTask, but the
// shared task store has no per-project filter, so an unguarded ListTasks would
// leak every project's tasks (with message History) to any valid token. Both
// must be denied (403) at the auth boundary, together with the push-config
// methods. A valid, project-granted token must still get a denial — not data.
// Adding GetExtendedAgentCard to the allow-list widened it by exactly one
// method; these six stay denied.
func TestNonGatedMethodsDenied(t *testing.T) {
	srv := newTestServer(t)
	denied := []string{
		"ListTasks",
		"SubscribeToTask",
		"CreateTaskPushNotificationConfig",
		"GetTaskPushNotificationConfig",
		"ListTaskPushNotificationConfigs",
		"DeleteTaskPushNotificationConfig",
	}
	for _, method := range denied {
		t.Run(method, func(t *testing.T) {
			// goodToken is granted `project`; the denial is the method itself,
			// not a missing project grant.
			res := rpc(t, srv, goodToken, method, map[string]any{}, "x")
			defer res.Body.Close()
			if res.StatusCode != 403 {
				t.Fatalf("status = %d, want 403 (method must be denied, not dispatched)", res.StatusCode)
			}
		})
	}
}

// TestOversizeBodyRejected pins the body-size cap: a request whose body exceeds
// maxRequestBodyBytes is rejected with 413 before the middleware buffers it all,
// so an authenticated caller cannot OOM the pod with a giant POST.
func TestOversizeBodyRejected(t *testing.T) {
	srv := newTestServer(t)
	// A valid JSON-RPC envelope padded past the cap with filler metadata.
	huge := strings.Repeat("a", maxRequestBodyBytes+1<<20)
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": "x", "method": "SendMessage",
		"params": map[string]any{"filler": huge},
	})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/a2a", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+goodToken)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", res.StatusCode)
	}
}

// ── SendStreamingMessage (SSE, v1.0 shape) ────────────────────

func TestSendStreamingMessage(t *testing.T) {
	srv := newTestServer(t)
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": "stream-1", "method": "SendStreamingMessage",
		"params": sendMessageParams(project, "Diagnose pipeline p-1"),
	})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/a2a", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+goodToken)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content-type = %q, want text/event-stream", ct)
	}

	events := readSSE(t, res.Body)
	if len(events) == 0 {
		t.Fatal("no SSE events")
	}

	// First event is the submitted Task.
	if _, ok := events[0].Event.(*a2a.Task); !ok {
		t.Errorf("first event = %T, want *a2a.Task", events[0].Event)
	}

	var states []a2a.TaskState
	var artifactText strings.Builder
	var terminalState a2a.TaskState
	for _, e := range events {
		switch ev := e.Event.(type) {
		case *a2a.TaskStatusUpdateEvent:
			states = append(states, ev.Status.State)
			if ev.Status.State.Terminal() {
				terminalState = ev.Status.State
			}
		case *a2a.TaskArtifactUpdateEvent:
			artifactText.WriteString(partsText(ev.Artifact.Parts))
		}
	}
	if !containsState(states, a2a.TaskStateWorking) {
		t.Errorf("states %v missing working", states)
	}
	if terminalState != a2a.TaskStateCompleted {
		t.Errorf("terminal state = %q, want completed", terminalState)
	}
	if !strings.Contains(artifactText.String(), "CONSUMER_LAG") {
		t.Errorf("streamed artifact text = %q, want CONSUMER_LAG", artifactText.String())
	}
	// v1.0 wire uses TASK_STATE_* enums, not lowercase states.
	if !strings.HasPrefix(string(terminalState), "TASK_STATE_") {
		t.Errorf("state %q is not a v1.0 TASK_STATE_* enum", terminalState)
	}
}

// Tool activity must survive the whole server stack — executor, task store,
// SSE framing — as working status updates carrying a structured data part.
func TestSendStreamingMessage_ToolActivity(t *testing.T) {
	srv := newTestServer(t)
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": "stream-tools", "method": "SendStreamingMessage",
		"params": sendMessageParams(project, "Diagnose pipeline p-1"),
	})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/a2a", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+goodToken)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	var activity []map[string]any
	for _, e := range readSSE(t, res.Body) {
		ev, ok := e.Event.(*a2a.TaskStatusUpdateEvent)
		if !ok || ev.Status.Message == nil {
			continue
		}
		for _, p := range ev.Status.Message.Parts {
			data, ok := p.Data().(map[string]any)
			if !ok || data["kind"] != "tool_call" {
				continue
			}
			if ev.Status.State != a2a.TaskStateWorking {
				t.Errorf("activity event state = %q, want working", ev.Status.State)
			}
			activity = append(activity, data)
		}
	}
	if len(activity) != 2 {
		t.Fatalf("tool-activity events = %d, want 2 (started + finished): %v", len(activity), activity)
	}
	if activity[0]["phase"] != "started" || activity[0]["name"] != diagnoseTool || activity[0]["summary"] != "pipeline=p-1" {
		t.Errorf("started event = %v", activity[0])
	}
	if activity[1]["phase"] != "finished" || activity[1]["ok"] != true || activity[1]["elapsedMs"] != float64(1200) {
		t.Errorf("finished event = %v", activity[1])
	}
}

// readSSE parses `data:` frames, each carrying a JSON-RPC response whose result
// is a StreamResponse (the A2A v1.0 oneOf wrapper).
func readSSE(t *testing.T, r io.Reader) []a2a.StreamResponse {
	t.Helper()
	var out []a2a.StreamResponse
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		var resp rpcResponse
		if err := json.Unmarshal([]byte(strings.TrimSpace(data)), &resp); err != nil {
			t.Fatalf("bad SSE frame %q: %v", data, err)
		}
		if resp.Error != nil {
			t.Fatalf("SSE error frame: %+v", resp.Error)
		}
		if len(resp.Result) > 0 {
			var sr a2a.StreamResponse
			if err := json.Unmarshal(resp.Result, &sr); err != nil {
				t.Fatalf("decode SSE StreamResponse %q: %v", resp.Result, err)
			}
			out = append(out, sr)
		}
	}
	return out
}

// ── small helpers ─────────────────────────────────────────────

func artifactText(task *a2a.Task) string {
	var b strings.Builder
	for _, a := range task.Artifacts {
		b.WriteString(partsText(a.Parts))
	}
	return b.String()
}

func partsText(parts a2a.ContentParts) string {
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text())
	}
	return b.String()
}

func containsState(states []a2a.TaskState, want a2a.TaskState) bool {
	for _, s := range states {
		if s == want {
			return true
		}
	}
	return false
}
