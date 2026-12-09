package agent

import (
	"errors"

	"github.com/milo-os/assistant/agentcore"
)

// Reason says why a turn did not complete, in a small fixed vocabulary every
// client can phrase for a person ("the model is unavailable, try again")
// instead of showing a raw error. It is empty for a completed turn and for a
// canceled one: a cancel is the user's or the connection's doing, not a
// failure to explain.
//
// The agent sets only model_unavailable, limit_exceeded and internal today.
// The other three complete the set clients handle: a caller who is signed
// out or cannot use the project is refused with a 401 or 403 before any turn
// runs, and no failure inside a turn means either yet.
type Reason string

const (
	// ReasonUnauthenticated means the caller is signed out or their
	// credential expired.
	ReasonUnauthenticated Reason = "unauthenticated"
	// ReasonNotEntitled means the caller's project is not entitled to the
	// assistant.
	ReasonNotEntitled Reason = "not_entitled"
	// ReasonWrongProject means the turn named a project the caller cannot use.
	ReasonWrongProject Reason = "wrong_project"
	// ReasonModelUnavailable means the model could not be reached or refused
	// the request: an outage, an overload, or a gateway that turned it away.
	// Trying again later may work.
	ReasonModelUnavailable Reason = "model_unavailable"
	// ReasonLimitExceeded means a limit was hit: a rate limit, a conversation
	// too long for the model, or the turn's step limit.
	ReasonLimitExceeded Reason = "limit_exceeded"
	// ReasonInternal is every other failure: a bug, a broken run, a turn that
	// finished without an answer.
	ReasonInternal Reason = "internal"
)

// Reasons lists every [Reason], in the order above.
var Reasons = []Reason{
	ReasonUnauthenticated, ReasonNotEntitled, ReasonWrongProject,
	ReasonModelUnavailable, ReasonLimitExceeded, ReasonInternal,
}

// reasonOf classifies a failed run's error. Only model errors carry enough to
// tell an outage from a limit (see [agentcore.ModelError]); anything else is
// internal. A model 401 or 403 is the service's own credential being refused
// by the model or gateway, not the caller's, so it reads as the model being
// unavailable rather than the user being signed out.
func reasonOf(err error) Reason {
	var me *agentcore.ModelError
	if !errors.As(err, &me) {
		return ReasonInternal
	}
	switch me.Class {
	case agentcore.ErrClassRateLimited, agentcore.ErrClassContextLength:
		return ReasonLimitExceeded
	case agentcore.ErrClassOverloaded, agentcore.ErrClassTransient,
		agentcore.ErrClassUpstream, agentcore.ErrClassAuth:
		return ReasonModelUnavailable
	default:
		return ReasonInternal
	}
}
