package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/milo-os/assistant/agentcore"
	"github.com/milo-os/assistant/internal/auth"
	"github.com/milo-os/assistant/internal/basetools"
	"github.com/milo-os/assistant/internal/capability"
	"github.com/milo-os/assistant/internal/execapproval"
	"github.com/milo-os/assistant/internal/gapreport"
	"github.com/milo-os/assistant/internal/history"
	"github.com/milo-os/assistant/internal/memory"
	appmetrics "github.com/milo-os/assistant/internal/metrics"
	"github.com/milo-os/assistant/internal/projectapi"
	"github.com/milo-os/assistant/internal/usage"
)

// AgentAttributionName is the fixed agent identity sent in the x-datum-agent
// attribution header (gateway mode only).
const AgentAttributionName = "patch"

// DefaultMaxOutputTokens is the per-request output-token cap applied when
// [Deps].MaxOutputTokens is unset. It matches the TypeScript service, which
// always sent 4096; agentcore itself imposes no default (0 defers to the
// provider), so this service-level policy lives here.
const DefaultMaxOutputTokens = 4096

// DefaultHistoryTokenBudget caps the estimated tokens of replayed history per
// turn when [Deps].HistoryTokenBudget is unset. Replayed turns are billed
// input tokens on every subsequent request, so an unbounded conversation
// would grow cost quadratically; oldest turns are dropped first.
const DefaultHistoryTokenBudget = 6000

// DefaultTurnTimeout is the overall wall-clock bound on a single conversation
// turn when [Deps].TurnTimeout is unset. It covers every model call, tool
// call, and retry backoff in the turn together, so a stuck real model or tool
// cannot pin a request forever. Expiry ends the turn canceled (StateCanceled),
// distinct from a normal completion.
const DefaultTurnTimeout = 120 * time.Second

// DefaultCompactionTimeout bounds one history compaction — the summarize
// model call plus the store rewrite — when [Deps].CompactionTimeout is unset.
// The automatic path runs before the turn's own deadline starts (the summary
// shapes the turn's prompt) and the /compact path has no turn at all, so
// compaction carries its own bound rather than borrowing the turn's. A
// compaction that runs out of time changes nothing: the summary is never
// stored, or the store transaction rolls back.
const DefaultCompactionTimeout = 60 * time.Second

// SummaryBatchTurns is how many of a conversation's oldest turns one
// compaction pass folds into a summary (a small fixed batch, not "everything
// Truncate would otherwise drop" — see docs/conversation-summarization-design.md
// #3). If the stored turns already begin with a summary turn (a conversation
// being compacted for the second-plus time), that summary is included as the
// first thing folded into the new one — "anchored iterative summarization" —
// simply because it's turns[0] and this batch always starts from turns[0].
const SummaryBatchTurns = 15

// CompactionThresholdRatio is the fraction of the history token budget at
// which [Conversation.loadHistory] triggers compaction — before Truncate
// would actually have to drop anything, so a turn is never caught needing to
// both compact and still overflow (docs/conversation-summarization-design.md
// #1).
const CompactionThresholdRatio = 0.8

// summarizeSystemPrompt instructs the plain, non-tool completion
// internal/agent's summarize helper issues to compact aging history.
const summarizeSystemPrompt = "You compact conversation history for an AI assistant. " +
	"Read the exchange below (it may itself begin with a prior compaction digest) and write " +
	"one compact, third-person digest of what was discussed, what was decided, and any open " +
	"threads. Write a summary, not a transcript: omit pleasantries and restate only what a " +
	"later turn would need to answer a follow-up correctly. Be concise."

// summarizeUserPrompt is appended as the final message of a summarize request,
// after the turns being compacted (rendered via history.Messages).
const summarizeUserPrompt = "Summarize the conversation above into a compact digest."

// summarizeShorterPrompt replaces summarizeUserPrompt after a digest that
// reached the output limit.
const summarizeShorterPrompt = "Summarize the conversation above into a digest of at most 150 words. " +
	"Keep only decisions, open threads and the names a later turn needs."

var errSummaryTooLong = errors.New("the digest reached the output limit")

// summarizeMaxOutputTokens bounds the summarize model call's output. It is
// sized comfortably above history.MaxSummaryTurnLen (in tokens, roughly
// MaxSummaryTurnLen/4) so the model is never cut off before the digest is
// truncated for storage.
const summarizeMaxOutputTokens = 1536

// State is the terminal state of a conversation task.
type State string

const (
	StateCompleted State = "completed"
	StateFailed    State = "failed"
	StateCanceled  State = "canceled"

	// stateRunning is a turn that has not reached a terminal part yet. It is
	// never reported: finalize settles it to failed or canceled.
	stateRunning State = "running"
)

// Deps are the injected collaborators a [Conversation] needs. They are set
// once from configuration; none is read from the environment here.
type Deps struct {
	// Model is the resolved language model (mock, anthropic, or gateway).
	Model agentcore.Model
	// ModelMode is "mock", "anthropic", or "gateway". It gates the gateway
	// attribution headers; those are never sent in other modes.
	ModelMode string
	// Source supplies a project's capability documents. Nil means the
	// assistant runs with no provider capabilities.
	Source capability.Source
	// Persona overrides the identity/voice section of the system prompt
	// (empty uses [DefaultPersona]). The fixed operating rules always follow
	// it — see [BuildSystemPrompt].
	Persona string
	// Emitter delivers usage events. Required (a no-op emitter is fine).
	Emitter *usage.Emitter
	// HTTPClient fetches provider knowledge. Nil uses the default client.
	HTTPClient *http.Client
	// History replays and records conversation turns per (project, contextId),
	// making follow-up messages in the same A2A context conversational. Nil
	// disables memory: every turn is answered standalone.
	History history.Store
	// SummarizationDisabled skips compaction entirely: loadHistory behaves
	// exactly as it did before summarization existed — plain Truncate, no
	// extra summarize model call, no History.Compact call ever issued. False
	// (the default) compacts aging history once replay crosses
	// CompactionThresholdRatio of the token budget. An escape hatch for
	// load-testing or a customer that wants zero synthetic model calls
	// injected into their history (see
	// docs/conversation-summarization-design.md "Still open").
	SummarizationDisabled bool
	// CompactionTimeout bounds one history compaction (summarize call plus
	// store rewrite) when > 0; otherwise DefaultCompactionTimeout applies.
	CompactionTimeout time.Duration
	// Memory backs the memory_remember / memory_forget tools: durable,
	// project-scoped facts that persist across conversations and users (unlike
	// History, which is per-conversation and windowed). Nil disables the
	// feature — no tools are composed.
	Memory memory.Store
	// PlatformAPI backs the base platform tools (resources_list,
	// resources_get, schema_get, locations_list, quota_get and, when a plan
	// token key is configured, the write path). Unlike a provider's tools
	// these are not entitled per project and not namespaced under a service:
	// every project has them. They act as the CALLER — composition binds the
	// client to the caller's own bearer token and the turn's project — so the
	// service reads nothing of its own. Nil disables them entirely.
	PlatformAPI *projectapi.Client
	// PlanTokenKey enables the base tools' change path (resources_validate,
	// resources_plan, resources_apply). Empty leaves it out: a service that
	// cannot check a token must not issue one. Ignored when PlatformAPI is
	// nil. See internal/plantoken.
	PlanTokenKey []byte
	// ExecApprovalKey signs compute exec assertions after a human approval.
	// It must be shared only with the compute exec provider.
	ExecApprovalKey []byte
	// ExecApprovals atomically consumes human-approved compute exec plans.
	// Nil removes the execution tool from the model's available tools.
	ExecApprovals execapproval.Store
	// PlanApprovals consumes each person's approval of a resources plan once,
	// so a replayed approval applies nothing. It must be durable and shared by
	// every replica, or a restart or a sibling would accept a spent approval
	// again. Nil removes resources_apply from the model's tools; planning
	// stays available.
	PlanApprovals execapproval.Store
	// GapReports backs the report_capability_gap__<service> tools: lets
	// the model flag that a provider service is missing a tool or lookup
	// a user needed, written to THAT PROVIDER's own project (see
	// internal/gapreport), never to params.ProjectName. Nil disables the
	// feature entirely.
	GapReports gapreport.Store
	// CapabilityIdentityForwardHosts is the operator-sanctioned set of MCP
	// endpoint hosts that may receive the caller's own bearer token and the
	// turn's project. Empty (the default) forwards to nobody; a capability
	// document naming an endpoint never sanctions it. See internal/capability.
	CapabilityIdentityForwardHosts []string
	// CapabilityMCPEndpointHosts is the operator-sanctioned set of hosts an MCP
	// endpoint may be DIALED at — in this platform, the AI gateway, because that
	// is where the reviewed tool allow-list is enforced a second time and where
	// provider tool calls are metered. Empty (the default) disables the check.
	// Separate from CapabilityIdentityForwardHosts on purpose: "may be dialed"
	// and "may receive the user's credential" are different predicates.
	CapabilityMCPEndpointHosts []string
	// ObserveComposedBinding, when non-nil, receives one verdict per capability
	// document composed on a turn, keyed by (project, binding name): nil error
	// when that binding's declared capabilities came up, non-nil naming what did
	// not. Production wires it to the CRD status writer
	// (crdsource.StatusWriter.ObserveComposed), which turns it into the binding's
	// Composed condition — the feedback loop that tells a provider their MCP
	// endpoint is unreachable instead of burying it in this service's logs.
	//
	// Set ONLY under CAPABILITY_SOURCE=crd: the
	// fixture and HTTP sources have no object to write a status onto, and a
	// document from them has no binding name to key by. Nil (the default)
	// disables the reporting entirely — composition is byte-for-byte unchanged.
	//
	// It must not block: it is called on the turn's own goroutine.
	ObserveComposedBinding func(projectName, bindingName string, composeErr error)
	// AllowPrivateCapabilityNetworks relaxes the capability SSRF guard's
	// loopback/RFC1918 block (link-local/metadata stay blocked either way). The
	// platform's capability endpoints are in-cluster private ClusterIPs, so real
	// deployments set this true; it is threaded into capability.Compose.
	AllowPrivateCapabilityNetworks bool
	// AllowInsecureCredentialForwarding is the dev-only escape hatch for
	// plaintext credential forwarding, threaded into capability.Compose. False
	// (the default) refuses to attach the caller's token to an http MCP
	// endpoint.
	AllowInsecureCredentialForwarding bool
	// StepLimit and MaxOutputTokens override the loop defaults when > 0.
	// HistoryTokenBudget overrides DefaultHistoryTokenBudget when > 0.
	StepLimit          int
	MaxOutputTokens    int
	HistoryTokenBudget int
	// TurnTimeout bounds the total wall-clock time of one turn when > 0;
	// otherwise DefaultTurnTimeout applies. A negative value disables the
	// per-turn deadline (the turn is bounded only by the caller's context).
	TurnTimeout time.Duration
	// MaxRetries, RetryBaseDelay, and RetryMaxDelay tune the loop's transient-
	// failure retry (rate limit / overload / transient transport). Zero values
	// use the agentcore defaults; a negative MaxRetries disables retries.
	MaxRetries     int
	RetryBaseDelay time.Duration
	RetryMaxDelay  time.Duration
	// Logger receives orchestration logs. Nil discards them.
	Logger *slog.Logger
	// Metrics records assistant_conversation_turn_duration_seconds,
	// assistant_tool_call_total, assistant_model_call_duration_seconds,
	// assistant_history_compaction_total, and (via capability.ComposeOptions)
	// assistant_gap_report_total — see internal/metrics. Unlike Memory or
	// GapReports this is never optional: [New] backs a nil value with a
	// fresh, unshared instance (mirroring the Logger fallback just above) so
	// metrics always record. Production boot shares one instance between
	// this and server.Deps.Metrics so both land on the same /metrics
	// endpoint.
	Metrics *appmetrics.Metrics
}

// Conversation runs conversational tasks against a fixed set of dependencies.
// It is safe for concurrent use: each [Conversation.Run] is independent.
type Conversation struct {
	deps   Deps
	logger *slog.Logger
	pauses compactionPauses
}

// New constructs a [Conversation].
func New(deps Deps) *Conversation {
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if deps.Metrics == nil {
		deps.Metrics = appmetrics.New()
	}
	return &Conversation{deps: deps, logger: logger}
}

// Params identifies one task to run.
type Params struct {
	// UserText is the user's message.
	UserText string
	// ApprovalText is eligible for exact exec approval, and as a yes to
	// sending a draft (see gateConfirmedSends), only when it came unchanged
	// from one authenticated user text field or A2A text part.
	ApprovalText string
	// ProjectName scopes capabilities and metering. Empty disables metering.
	ProjectName string
	// ContextID is the A2A contextId == conversation id == metering resource.
	ContextID string
	// TaskID is the A2A task id, used for logging.
	TaskID string
	// MessageID is the transport's identity for this message (A2A's
	// messageId), empty where the transport has none. Plan approvals do not
	// depend on it: they are spent per conversation (see
	// planApprovalKey).
	MessageID string
	// Mentions are the resources the user referenced with "@kind/name"; they
	// add one system note to this turn (see mentionNote).
	Mentions []Mention
	// Surface says where the conversation is happening; a known surface adds
	// one section to this turn's system prompt (see surfaceSection).
	Surface *Surface
	// ApprovePlan, when set, is the person clicking Approve on a plan card:
	// the turn starts by applying exactly that plan (see approvedPlanModel).
	ApprovePlan *PlanApproval
}

// EventKind discriminates streamed [Event]s.
type EventKind string

const (
	// EventText is an incremental fragment of the assistant's answer.
	EventText EventKind = "text-delta"
	// EventToolCall announces that the model invoked a provider tool.
	EventToolCall EventKind = "tool-call"
	// EventToolResult reports that a tool call finished, successfully or not.
	EventToolResult EventKind = "tool-result"
	// EventChoices puts a pick-one question to the person (see
	// [AskChoiceToolName]). The turn ends after it.
	EventChoices EventKind = "choices"
	// EventPlan is a plan the person can approve as a card. It follows the
	// [EventToolResult] of the resources_plan call that settled it.
	EventPlan EventKind = "plan"
	// EventPlanResult is how applying a plan went. It follows the
	// [EventToolResult] of the resources_apply call.
	EventPlanResult EventKind = "plan-result"
)

// Event is one streamed happening during a run. The A2A layer translates these
// into SSE status updates.
type Event struct {
	Kind     EventKind
	Text     string
	ToolName string
	// ToolCallID correlates an [EventToolCall] with its [EventToolResult];
	// providers that omit an id leave it empty.
	ToolCallID string
	// ToolInput is the call's raw JSON arguments ([EventToolCall] only). It is
	// caller-summarized before leaving the service — see internal/a2a.
	ToolInput json.RawMessage
	// ToolFailed marks an [EventToolResult] the tool reported as an error.
	ToolFailed bool
	// Choices is the question an [EventChoices] puts to the person.
	Choices *Choices
	// Plan is the plan of an [EventPlan].
	Plan *Plan
	// PlanResult is the outcome of an [EventPlanResult].
	PlanResult *PlanResult
}

// UsageSummary is the run's aggregated token usage and metering outcome.
type UsageSummary struct {
	InputTokens              int64
	OutputTokens             int64
	CacheReadTokens          int64
	CacheWriteTokens         int64
	TokenEventCount          int
	ToolInvocationEventCount int
	// Emitted is true when a collector was configured and accepted the batch.
	Emitted bool
}

// Result is the terminal outcome of a run, available from [Stream.Result]
// after the stream reaches io.EOF.
type Result struct {
	State State
	Text  string
	Error string
	// Notice is a note for the person about a completed turn whose reply was
	// cut off. It is not part of Text and is never stored, so the model does
	// not read it back as its own words. What is stored, when a tool call was
	// dropped, is a record that it did not run (see [Stream.answer]).
	Notice      string
	Usage       UsageSummary
	UsageEvents []usage.Event
}

// composeObserver adapts Deps.ObserveComposedBinding to the per-document hook
// capability.Compose offers, or returns nil to leave the hook off entirely.
//
// The writer keys on (project, binding name), and the two halves come from two
// different places on purpose:
//
//   - The PROJECT is the turn's own params.ProjectName — the project the Source
//     LISTed against, which is the control plane the object lives in. It is
//     never read off the document: CapabilityBinding is cluster-scoped inside
//     its project's plane, so doc.Metadata.Namespace is ALWAYS empty. Deriving
//     the project from it would address every status PATCH at a control-plane
//     path for no project, and the only symptom would be conditions that never
//     appear.
//   - The NAME is the document's own metadata.name, the only identifier of the
//     specific binding. Metadata is a POINTER and the schema makes it optional,
//     so a document can carry none at all; a nameless one would otherwise
//     produce a PATCH against .../capabilitybindings//status — a request for an
//     object that cannot exist, once per turn, forever.
//
// A turn with no project is refused for the same reason, rather than passed on
// as an empty key.
func (c *Conversation) composeObserver(params Params) func(capability.CapabilityDocument, error) {
	observe := c.deps.ObserveComposedBinding
	if observe == nil {
		return nil
	}
	return func(doc capability.CapabilityDocument, composeErr error) {
		if params.ProjectName == "" || doc.Metadata == nil || doc.Metadata.Name == "" {
			c.logger.Warn("agent.capability.compose_status_skipped",
				"taskId", params.TaskID, "projectName", params.ProjectName,
				"service", doc.Spec.ServiceName,
				"reason", "no (project, binding name) key to write status onto")
			return
		}
		observe(params.ProjectName, doc.Metadata.Name, composeErr)
	}
}

// Run starts a conversation task and returns a [Stream] of its events. The
// caller drains the stream with Recv until io.EOF, then reads [Stream.Result].
// Composition always happens; the MCP sessions are always closed and usage is
// always metered (best-effort) when the stream finalizes.
func (c *Conversation) Run(ctx context.Context, params Params) *Stream {
	docs, loaded := c.loadDocuments(ctx, params)

	var (
		mu          sync.Mutex
		invocations []capability.ProviderToolInvocation
	)
	// The caller's own credential, off the context the HTTP layer
	// authenticated. Composition decides which endpoints, if any, may see it.
	caller := capability.CallerIdentity{BearerToken: auth.BearerTokenFromContext(ctx)}

	composed, err := capability.Compose(ctx, docs, capability.ComposeOptions{
		HTTPClient:                        c.deps.HTTPClient,
		AllowPrivateNetworks:              c.deps.AllowPrivateCapabilityNetworks,
		AllowInsecureCredentialForwarding: c.deps.AllowInsecureCredentialForwarding,
		Caller:                            caller,
		IdentityForwardHosts:              c.deps.CapabilityIdentityForwardHosts,
		Memory:                            c.deps.Memory,
		PlatformAPI:                       c.deps.PlatformAPI,
		PlanTokenKey:                      c.deps.PlanTokenKey,
		ExpectedProject:                   params.ProjectName,
		GapReports:                        c.deps.GapReports,
		Metrics:                           c.deps.Metrics,
		ContextID:                         params.ContextID,

		AllowedMCPEndpointHosts: c.deps.CapabilityMCPEndpointHosts,
		OnDocumentComposed:      c.composeObserver(params),
		OnToolInvocation: func(inv capability.ProviderToolInvocation) {
			mu.Lock()
			invocations = append(invocations, inv)
			mu.Unlock()
			c.logger.Info("agent.tool.invoked",
				"taskId", params.TaskID, "projectName", params.ProjectName,
				"service", inv.ServiceName, "tool", inv.NamespacedToolName)
		},
		Logger: c.logger,
	})
	if err != nil {
		// Compose only fails on a malformed operator allow-list. Nothing was
		// connected, so there is nothing to close: the turn fails up front
		// with a message the caller sees, and the cause goes to the log.
		c.logger.Error("agent.capability.compose_failed",
			"taskId", params.TaskID, "projectName", params.ProjectName, "error", err.Error())
		return c.failedStream(ctx, params, errComposeFailed)
	}

	maxOutputTokens := c.deps.MaxOutputTokens
	if maxOutputTokens <= 0 {
		maxOutputTokens = DefaultMaxOutputTokens
	}
	messages := append(history.Messages(c.loadHistory(ctx, params)),
		agentcore.UserMessage(params.UserText))

	// Bound the whole turn (every model call, tool call, and retry backoff)
	// with one wall-clock deadline so a stuck real model or tool cannot pin
	// the request forever. Expiry surfaces as a context deadline the loop maps
	// to FinishCanceled. The cancel is released when the run finalizes.
	turnCtx, cancelTurn := turnContext(ctx, c.deps.TurnTimeout)

	// The top-level span for this turn. Every model call and tool execution
	// below nests under it because they all derive their context from
	// turnCtx (agentcore.Run threads it through the whole loop, including
	// into each tool's Execute). It carries no user content — see
	// endTurnSpan and the tracer doc comment in tracing.go.
	turnCtx, turnSpan := tracer.Start(turnCtx, "conversation.turn")
	turnStart := time.Now()

	// The mention note and surface section are per-turn, so they are appended
	// after the (stable) system prompt rather than composed into it.
	system := BuildSystemPrompt(c.deps.Persona, composed.SystemPromptAddendum)
	if !loaded {
		system += "\n\n" + servicesUnavailableNote
	}
	if note := mentionNote(params.ProjectName, params.Mentions); note != "" {
		system += "\n\n" + note
	}
	if section := surfaceSection(params.Surface); section != "" {
		system += "\n\n" + section
	}

	gatedTools := gateExecTools(composed.Tools, params.ApprovalText, params.ProjectName,
		caller.BearerToken, c.deps.ExecApprovals, c.deps.ExecApprovalKey)
	model := agentcore.Model(tracedModel(c.deps.Model, c.deps.Metrics))
	if token, ok := approvedExecToken(params.ApprovalText, params.UserText); ok {
		if _, available := gatedTools[computeExecRunTool]; available {
			model = &approvedExecModel{inner: model, planToken: token}
		}
	}
	if a := params.ApprovePlan; a != nil && a.Token != "" && len(a.Manifests) > 0 && c.deps.PlanApprovals != nil {
		model = &approvedPlanModel{inner: model, approval: *a}
	}
	gatedTools = gateApplyTool(gatedTools, params, c.deps.PlanApprovals)
	gatedTools = gateConfirmedSends(gatedTools, params, c.deps.History, c.deps.PlanApprovals)
	gatedTools = withChoiceTool(gatedTools, params.Surface)
	inner := agentcore.Run(turnCtx, agentcore.LoopOptions{
		Model:           model,
		System:          system,
		Messages:        messages,
		Tools:           tracedTools(gatedTools, composed.Mutating, c.deps.Metrics),
		EndsTurn:        endsTurnOn(params.Surface),
		StepLimit:       c.deps.StepLimit,
		MaxOutputTokens: maxOutputTokens,
		Headers:         attributionHeaders(c.deps.ModelMode, params.ProjectName, params.ContextID),
		MaxRetries:      c.deps.MaxRetries,
		RetryBaseDelay:  c.deps.RetryBaseDelay,
		RetryMaxDelay:   c.deps.RetryMaxDelay,
		OnAttemptError: func(err error, retrying bool) {
			c.logModelFailure(params, err, retrying)
		},
	})

	return &Stream{
		ctx:         ctx,
		cancelTurn:  cancelTurn,
		turnSpan:    turnSpan,
		turnStart:   turnStart,
		conv:        c,
		params:      params,
		inner:       inner,
		composed:    composed,
		invocations: &invocations,
		invMu:       &mu,
		state:       stateRunning,
	}
}

// errComposeFailed is the message a turn ends with when its capabilities
// could not be composed. It names no configuration detail; the log has that.
const errComposeFailed = "the assistant's capability configuration is invalid, so this turn could not run"

// errStreamTruncated and errClosedEarly are the messages a turn ends with
// when its stream stops before the run reached a terminal part.
const (
	errStreamTruncated = "the run ended before the turn finished"
	errClosedEarly     = "the turn was closed before it finished"
)

// errEmptyAnswer is the message a turn ends with when the run finished
// without producing any answer: no text, no plan and no question. Reporting
// it as completed would show the user a blank reply with no way to tell it
// went wrong.
const errEmptyAnswer = "the assistant finished without an answer"

// noticeContextFull and noticeOutputLimit are the notes a completed turn
// carries when the model ran out of room after part of a reply (see
// [Result.Notice]). errContextFull and errOutputLimit are the messages a turn
// ends with when there was no reply at all. A provider can report a full
// context window as its output limit, so the output limit messages fit both.
// noticeNotRun replaces either note when a tool call was dropped.
const (
	noticeContextFull = "This reply was cut off because the conversation is too long for the model. Start a new chat to go on."
	noticeOutputLimit = "This reply was cut off because it reached a length limit. Send \"continue\" to get the rest. If that does not help, start a new chat."
	noticeNotRun      = "This reply was cut off before an action was complete, so that action did not run. Ask for it in smaller parts. If that does not help, start a new chat."
	errContextFull    = "the conversation is too long for the model, so there was no room for an answer; start a new chat"
	errOutputLimit    = "a length limit was reached before there was an answer; ask for a shorter answer, or for one part at a time, and if that does not help, start a new chat"
)

// failedStream returns a Stream that yields no events and finalizes as
// [StateFailed] with msg, for a turn that cannot start at all. It still
// records the turn metric and meters nothing, like any other failed turn.
func (c *Conversation) failedStream(ctx context.Context, params Params, msg string) *Stream {
	return &Stream{
		ctx:         ctx,
		turnStart:   time.Now(),
		conv:        c,
		params:      params,
		inner:       endedReader{},
		composed:    &capability.Composed{},
		invocations: &[]capability.ProviderToolInvocation{},
		invMu:       &sync.Mutex{},
		state:       StateFailed,
		errMsg:      msg,
	}
}

// endedReader is a StreamReader with nothing to read.
type endedReader struct{}

func (endedReader) Recv() (agentcore.StreamPart, error) { return agentcore.StreamPart{}, io.EOF }
func (endedReader) Close() error                        { return nil }

// turnContext derives the per-turn context. A positive timeout applies a
// wall-clock deadline; a negative one disables the bound (caller context only);
// zero uses [DefaultTurnTimeout]. It always returns a cancel to release.
func turnContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout < 0 {
		return context.WithCancel(ctx)
	}
	if timeout == 0 {
		timeout = DefaultTurnTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

// loadHistory returns the conversation's prior turns, truncated to the token
// budget. Any store failure degrades to an empty memory (the turn is still
// answered) rather than failing the chat. Before truncating, and unless
// SummarizationDisabled, it compacts aging history once the stored turns'
// estimated cost crosses CompactionThresholdRatio of the budget — see
// [Conversation.maybeCompact] and docs/conversation-summarization-design.md.
func (c *Conversation) loadHistory(ctx context.Context, params Params) []history.Turn {
	if c.deps.History == nil || params.ContextID == "" {
		return nil
	}
	window, err := c.deps.History.Window(ctx, params.ProjectName, params.ContextID)
	if err != nil {
		c.logger.Warn("agent.history.load_failed",
			"projectName", params.ProjectName, "contextId", params.ContextID, "error", err.Error())
		return nil
	}
	budget := c.deps.HistoryTokenBudget
	if budget <= 0 {
		budget = DefaultHistoryTokenBudget
	}
	turns := window.Turns
	if !c.deps.SummarizationDisabled {
		turns = c.maybeCompact(ctx, params, window, budget)
	}
	return history.Truncate(turns, budget)
}

// maybeCompact triggers compactNow once the stored turns' estimated token
// cost crosses CompactionThresholdRatio of budget; below the threshold it
// returns turns unchanged. This is the automatic path — see [Conversation.Compact]
// for the manual, threshold-free entry point used by the /compact command.
func (c *Conversation) maybeCompact(ctx context.Context, params Params, window history.Window, budget int) []history.Turn {
	turns := window.Turns
	if len(turns) == 0 || budget <= 0 {
		return turns
	}
	threshold := int(float64(budget) * CompactionThresholdRatio)
	if history.EstimateTokens(turns) <= threshold {
		return turns
	}
	if c.pauses.active(params) {
		return turns
	}
	// Fail open: compactNow already logged and counted the failure, and
	// returns turns unchanged, so the turn proceeds on plain Truncate.
	compacted, err := c.compactNow(ctx, params, window)
	if err != nil && ctx.Err() == nil {
		c.pauses.start(params)
	}
	return compacted
}

// compactNow synchronously summarizes the oldest SummaryBatchTurns turns into
// one digest and persists [summary]+keep via History.Compact, unconditionally
// (no threshold check — callers gate that themselves). On any failure
// (summarize errors, or Compact errors) it returns turns unchanged plus the
// error, having already logged and counted it; the automatic caller drops
// that error and falls open to plain Truncate exactly as before this feature
// existed (docs/enhancements/conversation-summarization.md #4), while the
// manual caller reports it. A nil error means the rewrite was persisted —
// the only trustworthy signal of that, since a digest of a short
// conversation can legitimately be no smaller than what it replaced.
//
// Because the batch is always turns[:batchLen] starting at index 0, a summary
// turn already at the head of turns (a conversation compacted before) is
// folded into the new digest alongside the newly-aging raw turns — anchored
// iterative summarization, not a one-shot summary that never updates again.
//
// The summarize call and the store rewrite run under one deadline
// (Deps.CompactionTimeout), with the turn's attribution headers, and the
// call's tokens are metered like a turn's (see meterSummary). Running out of
// time is a failure like any other and leaves history as it was.
//
// The store is told which turns the summary replaces by position (the last
// of them sits just before the first kept turn), not handed a new list of
// turns to store, so a turn another request appends while the summary is
// being generated stays in history after keep. If another compaction of the
// same conversation (another replica, a racing /compact) committed first, the
// store refuses this one ([history.ErrCompactStale]) and nothing is written:
// that is not a failure, the history is already compacted, so compactNow
// reports success and carries on with the history as it now stands.
func (c *Conversation) compactNow(ctx context.Context, params Params, window history.Window) ([]history.Turn, error) {
	turns := window.Turns
	if len(turns) == 0 {
		return turns, nil
	}

	batchLen := SummaryBatchTurns
	if batchLen > len(turns) {
		batchLen = len(turns)
	}
	toSummarize := turns[:batchLen]
	keep := turns[batchLen:]

	timeout := c.deps.CompactionTimeout
	if timeout <= 0 {
		timeout = DefaultCompactionTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	summary, used, err := summarize(ctx, tracedModel(c.deps.Model, c.deps.Metrics), toSummarize,
		attributionHeaders(c.deps.ModelMode, params.ProjectName, params.ContextID))
	c.meterSummary(ctx, params, used)
	if err != nil {
		c.logModelFailure(params, err, false)
		event := "agent.history.summarize_failed"
		if errors.Is(err, errSummaryTooLong) {
			event = "agent.history.summary_too_long"
		}
		c.logger.Warn(event,
			"projectName", params.ProjectName, "contextId", params.ContextID, "error", err.Error())
		c.deps.Metrics.RecordCompaction("failed_open")
		return turns, fmt.Errorf("agent: compact: summarize: %w", err)
	}
	through := compactThrough(window, batchLen)
	err = c.deps.History.Compact(ctx, params.ProjectName, params.ContextID, summary, through, window.Compactions)
	if errors.Is(err, history.ErrCompactStale) {
		return c.afterStaleCompaction(ctx, params, turns), nil
	}
	if err != nil {
		c.logger.Warn("agent.history.compact_failed",
			"projectName", params.ProjectName, "contextId", params.ContextID, "error", err.Error())
		c.deps.Metrics.RecordCompaction("failed_open")
		return turns, fmt.Errorf("agent: compact: persist history: %w", err)
	}
	c.deps.Metrics.RecordCompaction("success")

	compacted := make([]history.Turn, 0, 1+len(keep))
	compacted = append(compacted, summary)
	compacted = append(compacted, keep...)
	return compacted, nil
}

// compactThrough is the position of the last turn a summary of
// window.Turns[:batchLen] replaces: the turn just before the first kept one,
// or the window's head when nothing is kept. It goes by the positions the
// store returned rather than counting back from the head, since a window can
// skip a turn and so cover a wider span of positions than it has turns.
func compactThrough(window history.Window, batchLen int) int64 {
	if batchLen < len(window.Positions) {
		return window.Positions[batchLen] - 1
	}
	return window.Head
}

// afterStaleCompaction handles a Compact refused because another compaction
// of the conversation committed after window was read: it counts the outcome
// and re-reads the history that compaction left, falling back to the turns it
// was given if that read fails (the automatic caller truncates them as it
// would have without compaction).
func (c *Conversation) afterStaleCompaction(ctx context.Context, params Params, turns []history.Turn) []history.Turn {
	c.logger.Info("agent.history.compact_superseded",
		"projectName", params.ProjectName, "contextId", params.ContextID)
	c.deps.Metrics.RecordCompaction("superseded")
	window, err := c.deps.History.Window(ctx, params.ProjectName, params.ContextID)
	if err != nil {
		c.logger.Warn("agent.history.load_failed",
			"projectName", params.ProjectName, "contextId", params.ContextID, "error", err.Error())
		return turns
	}
	return window.Turns
}

// ErrNothingToCompact is returned by [Conversation.Compact] when the
// conversation has no stored history to summarize (new conversation, or
// already a single summary turn with nothing else to fold in).
var ErrNothingToCompact = errors.New("agent: no conversation history to compact")

// Compact is the manual, user-triggered entry point for history compaction
// (the /compact command) — it summarizes unconditionally, skipping
// CompactionThresholdRatio's automatic-trigger check, so a user can collapse
// history at any point rather than waiting for it to near the budget. It
// requires History to be configured and at least one stored turn; unlike the
// automatic path it reports failure to the caller instead of silently falling
// open, since a user who explicitly asked to compact should know if it
// didn't happen.
func (c *Conversation) Compact(ctx context.Context, params Params) error {
	if c.deps.History == nil || params.ContextID == "" {
		return ErrNothingToCompact
	}
	window, err := c.deps.History.Window(ctx, params.ProjectName, params.ContextID)
	if err != nil {
		return fmt.Errorf("agent: compact: load history: %w", err)
	}
	turns := window.Turns
	if len(turns) == 0 {
		return ErrNothingToCompact
	}
	if len(turns) == 1 && history.IsSummaryTurn(turns[0]) {
		return ErrNothingToCompact
	}

	// Report what compactNow actually did, not whether the digest came out
	// smaller: a persisted rewrite that failed to shrink is still a success,
	// and calling it a failure would misreport the state of the store.
	_, err = c.compactNow(ctx, params, window)
	return err
}

// summarize issues one plain, non-tool model completion over turns and
// returns a summary turn holding the digest — not a full [agentcore.Run] turn
// (no capability composition, no tool loop, nothing user-facing). turns is
// rendered the same way history.Messages already renders replay context, plus
// a fixed instruction to produce a compact digest rather than a transcript.
// headers are the gateway attribution headers the turn's own model calls
// carry. It also returns the tokens the call used, including when it fails
// after the model has already done (and billed) the work.
//
// A digest that reaches the output limit is asked for once more, shorter.
// When that one is cut off too, the error is [errSummaryTooLong].
func summarize(ctx context.Context, model agentcore.Model, turns []history.Turn, headers map[string]string) (history.Turn, agentcore.Usage, error) {
	summary, used, err := summarizeOnce(ctx, model, turns, headers, summarizeUserPrompt)
	if !errors.Is(err, errSummaryTooLong) {
		return summary, used, err
	}
	summary, again, err := summarizeOnce(ctx, model, turns, headers, summarizeShorterPrompt)
	return summary, used.Add(again), err
}

func summarizeOnce(ctx context.Context, model agentcore.Model, turns []history.Turn, headers map[string]string, prompt string) (history.Turn, agentcore.Usage, error) {
	messages := append(history.Messages(turns), agentcore.UserMessage(prompt))
	stream, err := model.Stream(ctx, agentcore.Request{
		System:          summarizeSystemPrompt,
		Messages:        messages,
		MaxOutputTokens: summarizeMaxOutputTokens,
		Headers:         headers,
	})
	if err != nil {
		return history.Turn{}, agentcore.Usage{}, fmt.Errorf("agent: summarize: %w", err)
	}
	defer func() { _ = stream.Close() }()

	var (
		text     strings.Builder
		used     agentcore.Usage
		finished bool
		reason   agentcore.FinishReason
	)
	for {
		part, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return history.Turn{}, used, fmt.Errorf("agent: summarize: %w", err)
		}
		switch part.Kind {
		case agentcore.StreamPartTextDelta:
			text.WriteString(part.Text)
		case agentcore.StreamPartStepFinish:
			used = used.Add(part.Usage)
			finished = true
			reason = part.FinishReason
		case agentcore.StreamPartError:
			err := part.Err
			if err == nil {
				err = errors.New("model call failed")
			}
			return history.Turn{}, used, fmt.Errorf("agent: summarize: %w", err)
		}
	}
	if !finished {
		return history.Turn{}, used, errors.New("agent: summarize: the model stream ended early")
	}
	if reason == agentcore.FinishLength {
		return history.Turn{}, used, fmt.Errorf("agent: summarize: %w", errSummaryTooLong)
	}
	if reason != agentcore.FinishStop {
		return history.Turn{}, used, fmt.Errorf("agent: summarize: the model stopped before the digest was done (%s)", reason)
	}

	digest := strings.TrimSpace(text.String())
	if digest == "" {
		return history.Turn{}, used, errors.New("agent: summarize: model produced an empty digest")
	}
	return history.NewSummaryTurn(digest), used, nil
}

// meterSummary emits the summarize call's token usage on the same meters and
// emitter a turn uses, attributed to the conversation the summary is for.
// The usage events carry no reason field to mark a summary apart from a
// turn, so the one difference is the messages meter: a summary is not a
// message the user exchanged, so it bills none. Like the turn's own
// emission it runs uncanceled, so a summary cut off by its deadline still
// bills the tokens the model already spent.
func (c *Conversation) meterSummary(ctx context.Context, params Params, used agentcore.Usage) {
	if params.ProjectName == "" || c.deps.Emitter == nil {
		return
	}
	noMessages := int64(0)
	events := usage.BuildUsageEvents(usage.BuildUsageInput{
		ProjectName:    params.ProjectName,
		ConversationID: params.ContextID,
		Model:          c.deps.Model.ModelID(),
		Tokens: usage.UsageTokens{
			InputTokens:              used.Input,
			OutputTokens:             used.Output,
			CachedInputTokens:        used.CacheRead,
			CacheCreationInputTokens: used.CacheWrite,
			Messages:                 &noMessages,
		},
	})
	if len(events) == 0 {
		return
	}
	if res := c.deps.Emitter.Emit(context.WithoutCancel(ctx), events); !res.OK {
		c.logger.Warn("agent.history.summary_usage_emit_failed",
			"projectName", params.ProjectName, "contextId", params.ContextID, "error", res.Error)
	}
}

// loadDocuments fetches the project's capability documents, degrading to none
// (the built-in-only assistant) on any source failure rather than failing the
// chat. loaded is false when the source failed, so the turn can tell the
// assistant its services didn't load; a project that simply has none is
// loaded with no documents.
func (c *Conversation) loadDocuments(ctx context.Context, params Params) (docs []capability.CapabilityDocument, loaded bool) {
	if c.deps.Source == nil {
		return nil, true
	}
	docs, err := c.deps.Source.Documents(ctx, params.ProjectName)
	if err != nil {
		c.logger.Warn("agent.documents.load_failed",
			"projectName", params.ProjectName, "error", err.Error())
		return nil, false
	}
	return docs, true
}

// Entitlements returns the provider services projectName is entitled to,
// through the SAME Source fetch and [capability.ScopeDocuments] gate a turn's
// Compose runs, so the agent card can never promise a service the next turn
// would not compose. It performs no MCP connect: a card claims entitlement,
// not health.
func (c *Conversation) Entitlements(ctx context.Context, projectName string) []capability.ServiceEntitlement {
	docs, _ := c.loadDocuments(ctx, Params{ProjectName: projectName})
	// This is the one path that reaches ScopeDocuments without going through
	// Compose, so the scope options Compose would have built are rebuilt here.
	// They must match: the card is precisely the surface that enumerates a
	// project's services, and a card scoped more loosely than the turn would
	// advertise a service the next turn refuses to compose — the mismatch this
	// method's contract exists to prevent.
	return capability.Entitlements(capability.ScopeDocuments(docs, projectName, c.logger,
		capability.ScopeMetrics(c.deps.Metrics)))
}

// attributionHeaders returns the gateway attribution headers, or nil in any
// non-gateway mode (we never leak project/conversation ids to a real provider).
func attributionHeaders(mode, projectName, contextID string) map[string]string {
	if mode != "gateway" {
		return nil
	}
	return map[string]string{
		"x-datum-project":      projectName,
		"x-datum-conversation": contextID,
		"x-datum-agent":        AgentAttributionName,
	}
}

// Stream is the event stream of one running conversation. It also accumulates
// the terminal [Result], available after Recv reports io.EOF.
type Stream struct {
	ctx         context.Context
	cancelTurn  context.CancelFunc
	turnSpan    trace.Span
	turnStart   time.Time
	conv        *Conversation
	params      Params
	inner       agentcore.StreamReader
	composed    *capability.Composed
	invocations *[]capability.ProviderToolInvocation
	invMu       *sync.Mutex

	text strings.Builder
	// choices is the question this turn ended on, if any, and plans the
	// plans it showed. Both are kept so the stored answer carries them (see
	// recordHistory).
	choices *Choices
	plans   []Plan
	// applyCalls maps a resources_apply call id to the plan it applies, so
	// its result can be reported against that plan.
	applyCalls map[string]string
	// pending holds events produced alongside the one Recv just returned
	// (a plan after its tool result), returned by the next Recv calls.
	pending   []Event
	total     agentcore.Usage
	state     State
	errMsg    string
	finish    agentcore.FinishReason
	notRun    []string
	result    *Result
	finalized bool
}

// Recv returns the next user-facing [Event], or io.EOF once the run is
// complete. On io.EOF the run has been finalized (sessions closed, usage
// metered) and [Stream.Result] is ready.
func (s *Stream) Recv() (Event, error) {
	if len(s.pending) > 0 {
		ev := s.pending[0]
		s.pending = s.pending[1:]
		return ev, nil
	}
	for {
		part, err := s.inner.Recv()
		if err == io.EOF {
			if s.state == stateRunning {
				// The loop always ends on a finish or error part, so an
				// EOF without one is a broken run, not a finished answer.
				s.state = StateFailed
				s.errMsg = errStreamTruncated
			}
			s.finalize()
			return Event{}, io.EOF
		}
		if err != nil {
			s.state = StateFailed
			s.errMsg = err.Error()
			s.finalize()
			return Event{}, io.EOF
		}

		switch part.Kind {
		case agentcore.StreamPartTextDelta:
			s.text.WriteString(part.Text)
			return Event{Kind: EventText, Text: part.Text}, nil
		case agentcore.StreamPartToolCall:
			if part.ToolCall != nil && part.ToolCall.Name == AskChoiceToolName {
				// Shown as buttons, not as a tool step. A call that fails the
				// check shows nothing: the tool reports the same error to the
				// model, which asks again.
				c, err := parseChoices(part.ToolCall.ID, part.ToolCall.Input)
				if err != nil {
					continue
				}
				s.choices = &c
				return Event{Kind: EventChoices, Choices: &c}, nil
			}
			if part.ToolCall != nil && part.ToolCall.Name == basetools.ResourcesApplyToolName && s.showsPlans() {
				if token := applyTokenOf(part.ToolCall.Input); token != "" {
					if s.applyCalls == nil {
						s.applyCalls = map[string]string{}
					}
					s.applyCalls[part.ToolCall.ID] = planID(token)
				}
			}
			if part.ToolCall != nil {
				return Event{
					Kind:       EventToolCall,
					ToolName:   part.ToolCall.Name,
					ToolCallID: part.ToolCall.ID,
					ToolInput:  part.ToolCall.Input,
				}, nil
			}
		case agentcore.StreamPartToolResult:
			// Surfaced so callers can close out the activity they showed for
			// the matching tool call; the content itself stays internal.
			// ask_choice showed no activity, so there is nothing to close.
			if part.ToolResult != nil && part.ToolResult.Name != AskChoiceToolName {
				if part.ToolResult.NotRun {
					s.notRun = append(s.notRun, part.ToolResult.Name)
				}
				s.queuePlanEvents(*part.ToolResult)
				return Event{
					Kind:       EventToolResult,
					ToolName:   part.ToolResult.Name,
					ToolCallID: part.ToolResult.ToolCallID,
					ToolFailed: part.ToolResult.IsError,
				}, nil
			}
		case agentcore.StreamPartFinish:
			s.total = part.TotalUsage
			s.state = stateFromReason(part.FinishReason)
			s.finish = part.FinishReason
		case agentcore.StreamPartError:
			// A failed or canceled run still carries the usage of the steps
			// that completed before it broke, so those inferences are metered
			// (the provider billed them). Keep a cancellation distinct from a
			// genuine failure end to end.
			s.total = part.TotalUsage
			if part.FinishReason == agentcore.FinishCanceled {
				s.state = StateCanceled
			} else {
				s.state = StateFailed
			}
			if part.Err != nil {
				s.errMsg = part.Err.Error()
			}
		default:
			// step-finish is internal to the run.
		}
	}
}

// Result returns the terminal outcome. It is only valid after Recv has
// returned io.EOF.
func (s *Stream) Result() Result {
	if s.result == nil {
		return Result{State: s.state, Text: s.text.String(), Error: s.errMsg}
	}
	return *s.result
}

// Close releases the stream's resources. It is safe to call more than once and
// finalizes the run (metering + session close) if that has not happened yet.
//
// A Close before the run reached its terminal part ends the turn canceled, so
// a partial answer is not reported as completed, and is stored as interrupted
// rather than replayed to the model.
func (s *Stream) Close() error {
	_ = s.inner.Close()
	if !s.finalized && s.state == stateRunning {
		s.state = StateCanceled
		s.errMsg = errClosedEarly
	}
	s.finalize()
	return nil
}

// finalize closes the MCP sessions and meters usage exactly once. It runs
// after the loop has fully drained, so the invocation list is complete.
func (s *Stream) finalize() {
	if s.finalized {
		return
	}
	s.finalized = true

	// A run that finished with nothing to show did not answer the user, and
	// a reply of only whitespace (a lone newline delta) shows nothing either.
	// Settle that before anything reports the state, so the metric, the span,
	// the stored turn and the result all say failed. Only the classification
	// trims: the stored answer keeps the text as streamed.
	notice, empty := cutOffMessages(s.finish)
	if len(s.notRun) > 0 {
		notice = noticeNotRun
	}
	if s.state == StateCompleted && strings.TrimSpace(s.answer()) == "" {
		s.state = StateFailed
		s.errMsg = empty
	}
	if notice != "" {
		s.conv.logger.Info("agent.turn.cut_off",
			"reason", string(s.finish), "outcome", string(s.state), "toolCallsNotRun", len(s.notRun), "taskId", s.params.TaskID,
			"projectName", s.params.ProjectName, "contextId", s.params.ContextID)
	}
	if s.state != StateCompleted {
		notice = ""
	}

	// Release the per-turn deadline timer now that the run is done. Metering
	// below runs on a cancel-immune context, so this cannot cut it short.
	if s.cancelTurn != nil {
		s.cancelTurn()
	}
	duration := time.Since(s.turnStart)
	if s.turnSpan != nil {
		endTurnSpan(s.turnSpan, s.state, s.errMsg)
	}
	s.conv.deps.Metrics.RecordTurn(string(s.state), duration)
	s.conv.logger.Info("agent.turn.completed",
		"outcome", string(s.state), "durationMs", duration.Milliseconds(),
		"projectName", s.params.ProjectName, "contextId", s.params.ContextID)

	_ = s.composed.Close()

	events := s.buildUsageEvents()

	// Emit even if the task context was canceled — metering is terminal and
	// best-effort, and must not be skipped just because the run was aborted.
	res := s.conv.deps.Emitter.Emit(context.WithoutCancel(s.ctx), events)

	s.recordHistory()

	s.result = &Result{
		State:       s.state,
		Text:        s.text.String(),
		Error:       s.errMsg,
		Notice:      notice,
		UsageEvents: events,
		Usage: UsageSummary{
			InputTokens:              s.total.Input,
			OutputTokens:             s.total.Output,
			CacheReadTokens:          s.total.CacheRead,
			CacheWriteTokens:         s.total.CacheWrite,
			TokenEventCount:          countTokenEvents(events),
			ToolInvocationEventCount: len(*s.invocations),
			Emitted:                  res.OK && !res.Noop,
		},
	}
}

// answer is what the turn showed the user as its reply: the streamed text,
// then any plans, the question it ended on, and a record of the tool calls
// that were cut off, in the form they are stored.
func (s *Stream) answer() string {
	answer := s.text.String()
	for _, p := range s.plans {
		answer = strings.TrimSpace(answer + "\n\n" + planText(p))
	}
	if s.choices != nil {
		answer = strings.TrimSpace(answer + "\n\n" + choicesText(*s.choices))
	}
	if len(s.notRun) > 0 {
		answer = strings.TrimSpace(answer + "\n\n" + notRunText(s.notRun))
	}
	return answer
}

func notRunText(tools []string) string {
	return "[Record of this turn: the reply was cut off here, and these tool calls did not run: " + strings.Join(tools, ", ") + ".]"
}

// turnStatus maps a settled turn state to the status it is stored with. A
// canceled turn (stopped, disconnected, or out of time) is interrupted.
func turnStatus(state State) history.TurnStatus {
	switch state {
	case StateCompleted:
		return history.TurnCompleted
	case StateCanceled:
		return history.TurnInterrupted
	default:
		return history.TurnFailed
	}
}

// recordHistory appends the finished exchange to conversation history,
// whatever its outcome, so the user's question and any partial answer survive
// a reload. The stored status keeps an interrupted or failed turn out of the
// model's replay (see [history.Turn.Replayable]): a half-exchange would make
// every later answer worse. Only a turn with nothing at all to show, no
// question and no answer, is skipped.
func (s *Stream) recordHistory() {
	store := s.conv.deps.History
	if store == nil || s.params.ContextID == "" {
		return
	}
	answer := s.answer()
	if answer == "" && s.params.UserText == "" {
		return
	}
	err := store.Append(context.WithoutCancel(s.ctx), s.params.ProjectName, s.params.ContextID,
		history.Turn{UserText: s.params.UserText, AssistantText: answer, Status: turnStatus(s.state)})
	if err != nil {
		s.conv.logger.Warn("agent.history.append_failed",
			"projectName", s.params.ProjectName, "contextId", s.params.ContextID, "error", err.Error())
	}
}

// buildUsageEvents builds the token meters plus one tool-invocation event per
// provider tool call. Nothing is billed without a project.
func (s *Stream) buildUsageEvents() []usage.Event {
	if s.params.ProjectName == "" {
		return nil
	}
	events := usage.BuildUsageEvents(usage.BuildUsageInput{
		ProjectName:    s.params.ProjectName,
		ConversationID: s.params.ContextID,
		Model:          s.conv.deps.Model.ModelID(),
		Tokens: usage.UsageTokens{
			InputTokens:              s.total.Input,
			OutputTokens:             s.total.Output,
			CachedInputTokens:        s.total.CacheRead,
			CacheCreationInputTokens: s.total.CacheWrite,
		},
	})
	s.invMu.Lock()
	invocations := append([]capability.ProviderToolInvocation(nil), *s.invocations...)
	s.invMu.Unlock()
	for _, inv := range invocations {
		events = append(events, usage.BuildToolInvocationEvent(usage.BuildToolInvocationInput{
			ProjectName:    s.params.ProjectName,
			ConversationID: s.params.ContextID,
			ServiceName:    inv.ServiceName,
		}))
	}
	return events
}

func countTokenEvents(events []usage.Event) int {
	n := 0
	for _, e := range events {
		if !strings.HasSuffix(e.MeterName, "tool-invocations") {
			n++
		}
	}
	return n
}

func stateFromReason(reason agentcore.FinishReason) State {
	if reason == agentcore.FinishCanceled {
		return StateCanceled
	}
	return StateCompleted
}

func cutOffMessages(reason agentcore.FinishReason) (notice, empty string) {
	switch reason {
	case agentcore.FinishContextLength:
		return noticeContextFull, errContextFull
	case agentcore.FinishLength:
		return noticeOutputLimit, errOutputLimit
	default:
		return "", errEmptyAnswer
	}
}
