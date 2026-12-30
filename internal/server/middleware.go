package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"

	assistanta2a "github.com/milo-os/assistant/internal/a2a"
	"github.com/milo-os/assistant/internal/auth"
	"github.com/milo-os/assistant/internal/ratelimit"
)

// A2A JSON-RPC method names as implemented by a2a-go v2 (real A2A v1.0). NOTE:
// these are PascalCase (SendMessage, …), NOT the v0.3-era message/send strings
// the TS service used — a deliberate wire change that this port adopts.
const (
	methodSendMessage          = "SendMessage"
	methodSendStreamingMessage = "SendStreamingMessage"
	methodGetTask              = "GetTask"
	methodCancelTask           = "CancelTask"
	// GetExtendedAgentCard carries its project in the spec's only field,
	// "tenant" — see tenantFromExtendedCardParams.
	methodGetExtendedAgentCard = "GetExtendedAgentCard"
)

// maxRequestBodyBytes caps the JSON-RPC body the middleware buffers before
// peeking the method/params. A2A requests are small (a message plus a little
// metadata), so a few MiB is generous headroom; the cap stops an authenticated
// caller from streaming a multi-GB body into the unbounded io.ReadAll below and
// OOM-killing the pod.
const maxRequestBodyBytes = 4 << 20 // 4 MiB

// authMiddleware enforces authentication (401) and project authorization (403)
// in front of the a2a-go JSON-RPC handler. Authentication is transport-level
// (bearer token → principal). Authorization needs the target project: for
// message methods it is read from the request body's projectName extension; for
// task methods it is read from the owning task's metadata via the shared store.
// Both stay HTTP-status responses, matching the TS service's auth semantics.
type authMiddleware struct {
	authenticator auth.Authenticator
	authorizer    auth.Authorizer
	taskStore     taskstore.Store
	limiter       *ratelimit.Limiter
	logger        *slog.Logger
	next          http.Handler
}

func (m *authMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// ── AuthN ─────────────────────────────────────────────────
	principal, err := authenticateBearer(ctx, m.authenticator, r)
	if err != nil {
		m.writeAuthErr(w, err, "Authentication failed")
		return
	}

	// Read the whole body so we can peek the method/params for authorization,
	// then restore it for the downstream JSON-RPC handler. Cap the read: an
	// over-limit body trips http.MaxBytesReader before it is fully buffered, so
	// we answer 413 instead of OOMing on an unbounded io.ReadAll.
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeAuthError(w, http.StatusRequestEntityTooLarge, "Request body too large")
			return
		}
		writeAuthError(w, http.StatusBadRequest, "Failed to read request body")
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))

	// ── AuthZ ─────────────────────────────────────────────────
	// A body we cannot peek is rejected here rather than passed down: the
	// handler would still dispatch it, and dispatching something we failed to
	// authorize is exactly the hole peekEnvelope exists to close.
	if err := m.authorize(ctx, principal, body); err != nil {
		m.writeAuthErr(w, err, "Authorization failed")
		return
	}
	if startsTurn(body) && !admitTurn(w, r, m.limiter, principal, "a2a") {
		return
	}

	// Only now that the request is both authenticated and authorized for its
	// project does the caller's own credential go downstream; internal/capability
	// decides the far narrower question of which endpoints may ever receive it.
	ctx = auth.ContextWithBearerToken(ctx, auth.ExtractBearerToken(r.Header.Get("Authorization")))
	m.next.ServeHTTP(w, r.WithContext(ctx))
}

// authenticateBearer resolves the bearer token on r to a [auth.Principal], or
// an [*auth.Error] (401) on a missing/invalid token. It is the exact authn
// step authMiddleware applies in front of POST /a2a, pulled out so other
// routes needing the identical bearer-token scheme (POST /v1alpha1/compact) don't
// duplicate it.
func authenticateBearer(ctx context.Context, authenticator auth.Authenticator, r *http.Request) (auth.Principal, error) {
	token := auth.ExtractBearerToken(r.Header.Get("Authorization"))
	if token == "" {
		return auth.Principal{}, auth.Unauthenticated("Missing bearer token")
	}
	return authenticator.Authenticate(ctx, token)
}

// rpcEnvelope is the slice of a JSON-RPC request the middleware authorizes on:
// which method is being called, and the raw params to pull the project out of.
type rpcEnvelope struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// peekEnvelope reads the method and params that a2a-go will actually dispatch,
// and FAILS CLOSED when it cannot.
//
// The handler decodes with json.Decoder (a2asrv/jsonrpc.go), which stops at the
// first JSON value and ignores any trailing bytes, whereas json.Unmarshal
// rejects the same body outright. Peeking with Unmarshal and shrugging off the
// error therefore let a caller append one junk byte to skip authorization
// completely while the request still ran. Decode the first value exactly as the
// handler does, then refuse trailing data so no parser disagreement can reopen
// that gap.
func peekEnvelope(body []byte) (rpcEnvelope, error) {
	var peek rpcEnvelope
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&peek); err != nil {
		return peek, malformedBody("Malformed JSON-RPC request body")
	}
	if dec.More() {
		return peek, malformedBody("Unexpected trailing data after JSON-RPC request")
	}
	return peek, nil
}

// malformedBody is a 400, not a 401/403: the request never got far enough to
// reach a project decision, so reporting it as an auth denial would mislead.
func malformedBody(message string) *auth.Error {
	return &auth.Error{Status: http.StatusBadRequest, Message: message}
}

// authorize resolves the target project from the JSON-RPC request and checks it
// against the principal. It is DENY-BY-DEFAULT: only the five project-scoped
// methods (SendMessage/SendStreamingMessage/GetTask/CancelTask/
// GetExtendedAgentCard) can be allowed, and only when their project check
// passes. Every other method a2a-go v2 dispatches is rejected outright — see
// the default case for why.
//
// For an allowed method it still returns nil (defer to the handler) when it
// cannot resolve the project (missing project, unknown task); those surface
// downstream as InvalidParams / TaskNotFound, matching the TS flow. A stored
// task with no recorded owner is refused, not deferred.
func (m *authMiddleware) authorize(ctx context.Context, principal auth.Principal, body []byte) error {
	peek, err := peekEnvelope(body)
	if err != nil {
		return err
	}

	switch peek.Method {
	case methodSendMessage, methodSendStreamingMessage:
		project, taskID := sendTarget(peek.Params)
		if project != "" {
			if err := m.authorizer.AuthorizeProject(ctx, principal, project); err != nil {
				return err
			}
		}
		if taskID != "" {
			// Continuing a task: a2a-go loads it from the unscoped store and
			// appends this message to its history before the executor runs, so
			// the owner check has to happen here, not downstream.
			if err := m.checkContinuation(ctx, a2a.TaskID(taskID), project); err != nil {
				return err
			}
		}
		return nil // with no project, the executor rejects with InvalidParams

	case methodGetTask, methodCancelTask:
		id := taskIDFromParams(peek.Params)
		if id == "" {
			return nil
		}
		stored, err := m.taskStore.Get(ctx, a2a.TaskID(id))
		if errors.Is(err, a2a.ErrTaskNotFound) {
			return nil // library reports TaskNotFound
		}
		if err != nil {
			return m.storeUnavailable(err)
		}
		if err := m.checkTaskAccess(ctx, principal, stored.Task, m.authorizer.AuthorizeProject); err != nil {
			return err
		}
		if !isPortalTurn(stored.Task) {
			return nil
		}
		if peek.Method == methodCancelTask {
			// a2a-go isn't running the turn, so it would only mark the task
			// canceled. The turn would keep going while every other replica
			// took it for ended: a reconnect would report it canceled, and its
			// real cancel would be a 409.
			return auth.Unauthorized("A portal turn can't be canceled over A2A")
		}
		// A portal turn's task holds its answer, which its own reconnect
		// endpoint gives only to a caller who may read messages.
		return m.checkTaskAccess(ctx, principal, stored.Task, m.authorizer.AuthorizeConversationRead)

	case methodGetExtendedAgentCard:
		project := tenantFromExtendedCardParams(peek.Params)
		if project == "" {
			return nil // producer answers with the generic public card
		}
		return m.authorizer.AuthorizeProject(ctx, principal, project)

	default:
		// DENY-BY-DEFAULT. a2a-go v2 also dispatches ListTasks, SubscribeToTask
		// and the push-config methods (CreateTaskPushNotificationConfig,
		// GetTaskPushNotificationConfig, ListTaskPushNotificationConfigs,
		// DeleteTaskPushNotificationConfig), none of which are project-scoped
		// here.
		//
		// ListTasks stays DENIED even though the durable store now carries the
		// owning project on every row (internal/taskstore): a2a-go's ListTasks
		// RPC — and the a2astore.Store.List signature it dispatches to — carry NO
		// caller identity, so the handler cannot pass the caller's granted
		// projects into the store. Scoping ListTasks safely therefore needs a
		// dedicated endpoint that threads the principal's grants into
		// PostgresStore.ListForProjects; until that endpoint exists, an exposed
		// ListTasks would hand every project's tasks — with their message
		// History — to any valid token, even a zero-grant one, so we reject it
		// here. (The store's interface-level List is itself tenant-safe by
		// default: with no scope on the context it returns an empty page.)
		//
		// The same reasoning denies SubscribeToTask and the push-config methods.
		// This also covers truly-unknown methods, which a2a-go would otherwise
		// pass straight to the handler.
		return auth.Unauthorized("Method not permitted")
	}
}

// checkContinuation refuses a message that continues a task owned by a
// project other than the one the request was authorized for. An unknown task
// passes (the library answers TaskNotFound); a task with no recorded owner is
// refused, since nothing proves it belongs to the caller. The error never names
// the owning project. A portal turn is refused too: it has its own run, a
// second one would write into the same task, and the answer to the message
// could be the turn's, which the caller may not be allowed to read.
func (m *authMiddleware) checkContinuation(ctx context.Context, taskID a2a.TaskID, project string) error {
	stored, err := m.taskStore.Get(ctx, taskID)
	if errors.Is(err, a2a.ErrTaskNotFound) {
		return nil
	}
	if err != nil {
		return m.storeUnavailable(err)
	}
	owner := assistanta2a.ProjectName(nil, stored.Task.Metadata)
	if owner == "" || owner != project {
		return errTaskNotYours()
	}
	if isPortalTurn(stored.Task) {
		return auth.Unauthorized("A portal turn can't be continued")
	}
	return nil
}

// isPortalTurn reports whether task records a turn of the chat stream
// endpoint, which holds the turn's answer.
func isPortalTurn(task *a2a.Task) bool {
	origin, _ := task.Metadata[chatTaskOriginKey].(string)
	return origin == chatTaskOrigin
}

// errTaskNotYours is the one refusal for a stored task the caller may not
// touch. A task with no recorded owner and a task owned by an ungranted project
// get the same response, so a caller cannot tell the two apart or learn the
// owner.
func errTaskNotYours() *auth.Error {
	return auth.Unauthorized("Task does not belong to the requested project")
}

// checkTaskAccess decides a GetTask or CancelTask on a stored task, by asking
// allowed about the project that owns it. A task with
// no recorded owner is refused, as checkContinuation does: nothing proves it
// belongs to the caller. An authorizer denial is replaced by errTaskNotYours;
// any other authorizer failure (a 401, an unavailable control plane) passes
// through unchanged.
func (m *authMiddleware) checkTaskAccess(ctx context.Context, principal auth.Principal, task *a2a.Task,
	allowed func(context.Context, auth.Principal, string) error,
) error {
	owner := assistanta2a.ProjectName(nil, task.Metadata)
	if owner == "" {
		return errTaskNotYours()
	}
	err := allowed(ctx, principal, owner)
	var authErr *auth.Error
	if errors.As(err, &authErr) && authErr.Status == http.StatusForbidden {
		return errTaskNotYours()
	}
	return err
}

// storeUnavailable fails closed when the task store cannot say who owns a
// task: passing the request down would let it run without a project check.
func (m *authMiddleware) storeUnavailable(err error) *auth.Error {
	m.logger.Error("a2a.authz.task_lookup_failed", "error", err.Error())
	return &auth.Error{Status: http.StatusServiceUnavailable, Message: "Task store unavailable"}
}

// sendTarget reads the projectName extension and the continued task id from a
// SendMessage / SendStreamingMessage params object. The project comes from
// message.metadata first, then params.metadata. Any "tenant" on these params is
// deliberately IGNORED: a2a-go's client transport auto-stamps a tenant onto
// every request, so honoring it here would let a stray client default decide
// the authorized project — and it is not the field the executor reads for the
// turn.
func sendTarget(raw json.RawMessage) (project, taskID string) {
	var p struct {
		Message  *a2a.Message   `json:"message"`
		Metadata map[string]any `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", ""
	}
	if p.Message != nil {
		taskID = string(p.Message.TaskID)
	}
	return assistanta2a.ProjectName(p.Message, p.Metadata), taskID
}

// tenantFromExtendedCardParams reads the project off a GetExtendedAgentCard
// params object. GetExtendedAgentCardRequest carries only "tenant", so that is
// the project field for this method — and it is the SAME field the card
// producer reads, so authorization and card content can never diverge.
// (SendMessage keeps using message.metadata.projectName: a2a-go's client stamps
// a tenant onto every request, and we deliberately ignore it there.)
func tenantFromExtendedCardParams(raw json.RawMessage) string {
	var p a2a.GetExtendedAgentCardRequest
	if err := json.Unmarshal(raw, &p); err != nil {
		return ""
	}
	return p.Tenant
}

func taskIDFromParams(raw json.RawMessage) string {
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return ""
	}
	return p.ID
}

// writeAuthErr maps an [*auth.Error] to its HTTP status, or falls back to 401.
func (m *authMiddleware) writeAuthErr(w http.ResponseWriter, err error, fallbackMsg string) {
	writeAuthErrWith(w, m.logger, err, fallbackMsg)
}

// writeAuthErrWith is [authMiddleware.writeAuthErr] without needing an
// authMiddleware receiver, for other handlers (POST /v1alpha1/compact) sharing the
// same authn/authz error mapping.
func writeAuthErrWith(w http.ResponseWriter, logger *slog.Logger, err error, fallbackMsg string) {
	var authErr *auth.Error
	if errors.As(err, &authErr) {
		writeAuthError(w, authErr.Status, authErr.Message)
		return
	}
	logger.Error("http.auth.error", "error", err.Error())
	writeAuthError(w, http.StatusUnauthorized, fallbackMsg)
}

func writeAuthError(w http.ResponseWriter, status int, message string) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
