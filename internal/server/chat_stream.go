package server

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	a2astore "github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"

	assistanta2a "github.com/milo-os/assistant/internal/a2a"
	"github.com/milo-os/assistant/internal/auth"
	"github.com/milo-os/assistant/internal/ratelimit"
	"github.com/milo-os/assistant/internal/sse"
)

// chatStreamRequestBody is the POST /chat/conversations/{contextId}/sendmessage
// body: the same shape cloud-portal's assistant plugin already sends today
// against POST /a2a's SendStreamingMessage (see cloud-portal's
// app/server/routes/assistant-chat.ts), minus the A2A envelope around it.
type chatStreamRequestBody struct {
	Text     string                 `json:"text"`
	Mentions []assistanta2a.Mention `json:"mentions,omitempty"`
	// Surface says where the conversation is happening (e.g. the portal's
	// project home page during first-run setup). It is validated before it
	// goes anywhere; see [assistanta2a.ValidateSurface].
	Surface *assistanta2a.Surface `json:"surface,omitempty"`
	// ApprovePlan is the person clicking Approve on a plan card. See
	// [assistanta2a.PlanApproval].
	ApprovePlan *assistanta2a.PlanApproval `json:"approvePlan,omitempty"`
}

// chatStreamKeepAlive is the heartbeat interval for chatStreamHandler's
// stream; a var only so tests can shorten it.
var chatStreamKeepAlive = sse.KeepAliveInterval

// chatStreamHandler serves POST /chat/conversations/{contextId}/sendmessage: a
// second, REST-shaped front door onto the exact same [assistanta2a.AgentRunner]
// POST /a2a drives, for callers that want the assistant's flat SSE event
// vocabulary (turn/text_delta/tool_start/tool_finish/done) instead of A2A's
// JSON-RPC-over-SSE framing.
//
// It exists so that vocabulary — and the JSON-RPC/task-event translation that
// produces it — lives here, next to the runner that emits the events, rather
// than in a caller that has to parse A2A's wire protocol just to throw the
// framing away. cloud-portal's assistant-chat proxy route used to do exactly
// that: decode task/statusUpdate/artifactUpdate frames and re-encode them as
// text_delta/tool_start/tool_finish/done. That translation is now this
// handler's [chatStreamSink] instead, so the portal route is a plain
// bearer-token-forwarding byte proxy with no protocol awareness.
//
// Auth is the same bearer-token authn + project authz every other endpoint
// here applies (see compact.go, rename.go) — this is a sibling of those, not a
// separate scheme.
//
// The turn outlives this request (see chat_turns.go). The stream's first frame
// is {"type":"turn","taskId":...,"contextId":...}; a client that loses the
// stream reconnects with GET .../turns/{taskId} and stops the turn with POST
// .../turns/{taskId}/cancel. Closing the stream does not stop the turn.
func chatStreamHandler(runner assistanta2a.AgentRunner, turns *ChatTurns, store a2astore.Store, limiter *ratelimit.Limiter, authenticator auth.Authenticator, authorizer auth.Authorizer, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()

		principal, err := authenticateBearer(ctx, authenticator, r)
		if err != nil {
			writeAuthErrWith(w, logger, err, "Authentication failed")
			return
		}

		contextID := r.PathValue("contextId")
		if contextID == "" {
			writeAuthError(w, http.StatusBadRequest, "contextId is required")
			return
		}
		projectName := r.URL.Query().Get("projectId")
		if projectName == "" {
			writeAuthError(w, http.StatusBadRequest, "projectId query parameter is required")
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
		var body chatStreamRequestBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeAuthError(w, http.StatusRequestEntityTooLarge, "Request body too large")
				return
			}
			writeAuthError(w, http.StatusBadRequest, "Invalid JSON body")
			return
		}
		if body.Text == "" {
			writeAuthError(w, http.StatusBadRequest, "text is required")
			return
		}

		if err := assistanta2a.ValidatePlanApproval(body.ApprovePlan); err != nil {
			writeAuthError(w, http.StatusBadRequest, err.Error())
			return
		}

		surface, note := assistanta2a.ValidateSurface(body.Surface)
		if note != "" {
			logger.Debug("http.chatstream.surface_ignored", "contextId", contextID, "reason", note)
		}

		if err := authorizer.AuthorizeProject(ctx, principal, projectName); err != nil {
			writeAuthErrWith(w, logger, err, "Authorization failed")
			return
		}

		if runner == nil {
			writeAuthError(w, http.StatusServiceUnavailable, "Chat is not available")
			return
		}
		if !admitTurn(w, r, limiter, principal, "chat") {
			return
		}

		// Same step authMiddleware applies in front of POST /a2a: only past
		// this point does the caller's own credential go downstream, so
		// internal/capability can forward it to a capability provider (e.g.
		// compute's MCP tool). Without it, the executor sees no identity to
		// forward at all, indistinguishable from Milo's impersonation-header
		// path this endpoint exists to avoid. The detached turn keeps it: it
		// drops the request's cancellation, not its values.
		ctx = auth.ContextWithBearerToken(ctx, auth.ExtractBearerToken(r.Header.Get("Authorization")))

		out, ok := startSSE(w)
		if !ok {
			return
		}

		turn := turns.start(ctx, chatTurnStart{
			runner: runner,
			store:  store,
			logger: logger,
			req: assistanta2a.RunRequest{
				UserText:     body.Text,
				ApprovalText: body.Text,
				ProjectName:  projectName,
				ContextID:    contextID,
				TaskID:       newRequestID(),
				Mentions:     body.Mentions,
				Surface:      surface,
				ApprovePlan:  body.ApprovePlan,
			},
		})

		// Heartbeat through the silent stretches of a turn (model thinking,
		// slow tool calls) so an idle-closing proxy in front of us — the
		// portal's, today — doesn't cut the stream. See package sse.
		stopKeepAlive := out.KeepAlive(chatStreamKeepAlive)
		defer stopKeepAlive()
		streamTurn(ctx, turns.closing, out, turn, 0)
	}
}

// chatStreamSink implements [assistanta2a.RunSink], appending each callback
// to the turn as a frame in the flat vocabulary chat-kit parses, instead of
// accumulating an A2A artifact/status-update sequence for something
// downstream to translate later. Whoever is watching the turn, the request
// that started it or a reconnect, streams the frames from there.
type chatStreamSink struct {
	turn *chatTurn
}

func (s *chatStreamSink) OnTextDelta(text string) {
	if text == "" {
		return
	}
	s.write(map[string]any{"type": "text_delta", "text": text})
}

func (s *chatStreamSink) OnToolStart(act assistanta2a.ToolActivity) {
	if act.Name == "" {
		return
	}
	s.write(map[string]any{"type": "tool_start", "id": act.ID, "name": act.Name, "summary": act.Summary})
}

func (s *chatStreamSink) OnToolFinish(act assistanta2a.ToolActivity) {
	if act.Name == "" {
		return
	}
	s.write(map[string]any{
		"type": "tool_finish", "id": act.ID, "name": act.Name,
		"ok": act.OK, "elapsedMs": act.Elapsed.Milliseconds(),
	})
}

func (s *chatStreamSink) OnChoices(c assistanta2a.Choices) {
	s.write(map[string]any{"type": "options", "id": c.ID, "question": c.Question, "options": choiceOptionsJSON(c.Options)})
}

func (s *chatStreamSink) OnPlan(p assistanta2a.Plan) {
	s.write(planFrame(p))
}

func (s *chatStreamSink) OnPlanResult(r assistanta2a.PlanResult) {
	s.write(planResultFrame(r))
}

// planFrame is the wire shape of a plan card:
//
//	{"type":"plan","id":"...","token":"...","expiresAt":"...","resources":[
//	  {"kind":"Workload","name":"api","action":"create","summary":"...","diff":[...],"manifest":"..."}]}
func planFrame(p assistanta2a.Plan) map[string]any {
	resources := make([]map[string]any, 0, len(p.Resources))
	for _, r := range p.Resources {
		m := map[string]any{"kind": r.Kind, "name": r.Name, "action": r.Action, "manifest": r.Manifest}
		if r.Namespace != "" {
			m["namespace"] = r.Namespace
		}
		if r.Summary != "" {
			m["summary"] = r.Summary
		}
		if len(r.Diff) > 0 {
			m["diff"] = r.Diff
		}
		resources = append(resources, m)
	}
	return map[string]any{"type": "plan", "id": p.ID, "token": p.Token, "expiresAt": p.ExpiresAt, "resources": resources}
}

// planResultFrame is the wire shape of an applied plan:
//
//	{"type":"plan_result","id":"...","ok":true,"applied":[{"action":"create","kind":"Workload","name":"api"}]}
//	{"type":"plan_result","id":"...","ok":false,"error":"..."}
func planResultFrame(r assistanta2a.PlanResult) map[string]any {
	applied := make([]map[string]string, 0, len(r.Applied))
	for _, a := range r.Applied {
		m := map[string]string{"action": a.Action, "kind": a.Kind, "name": a.Name}
		if a.Namespace != "" {
			m["namespace"] = a.Namespace
		}
		applied = append(applied, m)
	}
	frame := map[string]any{"type": "plan_result", "id": r.PlanID, "ok": r.OK, "applied": applied}
	if r.Error != "" {
		frame["error"] = r.Error
	}
	return frame
}

// choiceOptionsJSON is the wire shape of a question's options, shared with
// the apiserver's stream.
func choiceOptionsJSON(opts []assistanta2a.ChoiceOption) []map[string]string {
	out := make([]map[string]string, 0, len(opts))
	for _, o := range opts {
		m := map[string]string{"id": o.ID, "label": o.Label}
		if o.Icon != "" {
			m["icon"] = o.Icon
		}
		out = append(out, m)
	}
	return out
}

func (s *chatStreamSink) write(frame map[string]any) {
	s.turn.append(encodeFrame(frame), false)
}
