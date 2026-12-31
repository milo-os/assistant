package a2a

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

// RunState is the terminal outcome of an agent run.
type RunState string

const (
	// RunCompleted means the agent produced a final answer.
	RunCompleted RunState = "completed"
	// RunFailed means the run errored.
	RunFailed RunState = "failed"
	// RunCanceled means the run was canceled (via context cancellation).
	RunCanceled RunState = "canceled"
)

// RunRequest is one conversation turn to run for a task.
type RunRequest struct {
	UserText string
	// ApprovalText is the unmodified, single user-role text part eligible
	// for an exact exec approval. Empty when the message has mixed parts.
	ApprovalText string
	ProjectName  string
	// ContextID is the A2A contextId == conversation id == metering resource.
	ContextID string
	TaskID    string
	// MessageID is the sender's id for the message (A2A messageId). Empty
	// on the HTTP paths, which have none.
	MessageID string
	// Mentions are the resources the user pointed at with "@kind/name". They
	// are advisory context for the turn, already present verbatim in UserText.
	Mentions []Mention
	// Surface says where the conversation is happening. Nil when the caller
	// sent none; otherwise already passed through [ValidateSurface].
	Surface *Surface
	// ApprovePlan is set when the message is the person approving a plan
	// card; already passed through [ValidatePlanApproval].
	ApprovePlan *PlanApproval
}

// RunResult is the terminal outcome of [AgentRunner.Run].
type RunResult struct {
	State RunState
	// Text is the final assistant answer (accumulated across streamed deltas).
	Text string
	// Error is a human-readable failure message when State is [RunFailed].
	Error string
	// Reason is the failure's code when State is [RunFailed]: one of
	// unauthenticated, not_entitled, wrong_project, model_unavailable,
	// limit_exceeded or internal. Empty otherwise.
	Reason string
}

// ToolActivity is one tool invocation as the client should see it: enough to
// render an activity row, and nothing else. Summary is already redacted and
// capped by [SummarizeToolInput] — raw tool arguments never reach this struct,
// because everything in it is streamed to the client.
type ToolActivity struct {
	// ID correlates the started and finished halves of one call. Empty when
	// the provider assigned no tool-call id.
	ID string
	// Name is the model-facing tool name (a provider tool, or a built-in such
	// as load_skill).
	Name string
	// Summary is a short human-readable argument line, e.g. "project=demo".
	Summary string
	// OK reports success; meaningful on the finished half only.
	OK bool
	// Elapsed is how long the call took; meaningful on the finished half only.
	Elapsed time.Duration
}

// RunSink receives incremental output while an agent run is in progress. The
// executor's sink implementation translates each delta into an A2A artifact
// event and each tool lifecycle callback into a working status update.
type RunSink interface {
	// OnTextDelta is called for each chunk of generated assistant text.
	OnTextDelta(text string)
	// OnToolStart is called when the model asks for a tool (including the
	// built-in load_skill, which is how a skill load becomes visible).
	OnToolStart(act ToolActivity)
	// OnToolFinish is called once the call has run, with its outcome and
	// elapsed time.
	OnToolFinish(act ToolActivity)
	// OnChoices is called when the turn ends on a pick-one question for the
	// person. A sink whose client cannot draw buttons renders it as text.
	OnChoices(c Choices)
	// OnPlan is called with a plan the person can approve as a card. It is
	// only produced on a surface whose client draws cards.
	OnPlan(p Plan)
	// OnPlanResult is called with how applying a plan went.
	OnPlanResult(r PlanResult)
}

// Choices is a pick-one question put to the person. ID tells two questions
// in one conversation apart.
type Choices struct {
	ID       string
	Question string
	Options  []ChoiceOption
}

// ChoiceOption is one answer. Label is what the button says and what is sent
// back as the person's reply; Icon is an optional icon name.
type ChoiceOption struct {
	ID    string
	Label string
	Icon  string
}

// ChoicesText renders c as plain text, for a client that draws no buttons.
func ChoicesText(c Choices) string {
	var b strings.Builder
	b.WriteString(c.Question)
	for i, o := range c.Options {
		fmt.Fprintf(&b, "\n%d. %s", i+1, o.Label)
	}
	return b.String()
}

// AgentRunner drives one conversation turn: it composes capabilities, runs the
// model/tool loop, emits usage events, streams incremental text via sink, and
// returns the terminal outcome. It is the seam between this A2A surface and the
// agent-orchestration layer (internal/agent); cancellation flows through ctx.
//
// This interface is defined consumer-side so the orchestration package need not
// import this one; cmd/assistant adapts the concrete implementation to it.
type AgentRunner interface {
	Run(ctx context.Context, req RunRequest, sink RunSink) RunResult
}

// CompactRequest identifies one manual, user-triggered history compaction
// (the "/compact" command), as opposed to a [RunRequest] turn.
type CompactRequest struct {
	ProjectName string
	// ContextID is the A2A contextId == conversation id whose history is
	// being compacted.
	ContextID string
}

// ErrNothingToCompact is returned by [Compactor.Compact] when the target
// conversation has no history to fold — empty, or already reduced to a
// single summary turn by a prior compaction. It is a sentinel at this layer
// (distinct from, but mapped from, internal/agent's own ErrNothingToCompact)
// so this package and internal/server never need to import internal/agent
// just to recognize the case — the concrete AgentRunner implementation
// (cmd/assistant) does that mapping.
var ErrNothingToCompact = errors.New("a2a: nothing to compact")

// Compactor is implemented by an [AgentRunner] that also supports manual
// history compaction. It is a separate, optional interface — not folded into
// AgentRunner — because not every runner needs to support it (fakes used in
// tests of the run path have no reason to).
type Compactor interface {
	Compact(ctx context.Context, req CompactRequest) error
}

// CardRequest identifies one authenticated extended-agent-card lookup.
//
// ProjectName arrives on the A2A wire as GetExtendedAgentCardRequest.Tenant.
// NOTE the overload: A2A defines "tenant" as the ID of the agent owner, and
// internal/tenant uses "tenant" for the milo project scoping an apiserver read.
// Here it is neither — it is the milo PROJECT the caller is asking about,
// because GetExtendedAgentCardRequest carries no other field and the project is
// what scopes every capability in this service. The middleware authorizes the
// same field it is read from, so the two cannot disagree.
type CardRequest struct {
	ProjectName string
}

// SkillAdvertiser is implemented by an [AgentRunner] that can describe what a
// project is entitled to. Optional, exactly like [Compactor]: a nil advertiser
// means the extended card is simply not offered.
type SkillAdvertiser interface {
	ProjectSkills(ctx context.Context, req CardRequest) ([]a2a.AgentSkill, error)
}
