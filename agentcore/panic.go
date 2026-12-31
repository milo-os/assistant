package agentcore

import (
	"fmt"
	"runtime/debug"
)

// PanicError is the error a run or model stream ends with when its code
// panicked: a tool, a model adapter or the loop itself. Its message never
// holds the panic value, which can repeat a tool's input, so it is safe to
// show; Value and Stack are for the log.
type PanicError struct {
	Value string
	Stack string
}

func (e *PanicError) Error() string { return "Agent run failed" }

// newPanicError must be called from the deferred function that recovered, so
// the stack still shows where the panic came from.
func newPanicError(value any) *PanicError {
	return &PanicError{Value: fmt.Sprint(value), Stack: string(debug.Stack())}
}
