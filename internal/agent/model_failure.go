package agent

import (
	"errors"
	"log/slog"

	"github.com/milo-os/assistant/agentcore"
)

func (c *Conversation) logModelFailure(params Params, err error, retrying bool) {
	var me *agentcore.ModelError
	if !errors.As(err, &me) || me.Provider == nil {
		return
	}
	p := me.Provider
	c.logger.Warn("agent.model.call_failed",
		slog.String("projectName", params.ProjectName),
		slog.String("contextId", params.ContextID),
		slog.String("taskId", params.TaskID),
		slog.String("provider", p.Provider),
		slog.String("modelId", c.deps.Model.ModelID()),
		slog.Int("status", p.Status),
		slog.String("requestId", p.RequestID),
		slog.String("errorType", p.Type),
		slog.String("errorCode", p.Code),
		slog.String("param", p.Param),
		slog.Int("messageLength", p.MessageLength),
		slog.String("class", me.Class.String()),
		slog.Bool("retrying", retrying))
}

// logPanic logs where a run or model call panicked. The error itself says
// only that it failed.
func (c *Conversation) logPanic(params Params, err error) {
	var pe *agentcore.PanicError
	if !errors.As(err, &pe) {
		return
	}
	c.logger.Error("agent.run.panic",
		slog.String("projectName", params.ProjectName),
		slog.String("contextId", params.ContextID),
		slog.String("taskId", params.TaskID),
		slog.String("panic", pe.Value),
		slog.String("stack", pe.Stack))
}
