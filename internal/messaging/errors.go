package messaging

import (
	"errors"
	"fmt"
)

// Error codes of contracts/cli.md; TASK_CONTENDED and ARTIFACTS_TOO_LARGE are typed errors instead.
const (
	CodeInvalidInput       = "INVALID_INPUT"
	CodeNotFound           = "NOT_FOUND"
	CodeAmbiguous          = "AMBIGUOUS"
	CodeMessageTooLarge    = "MESSAGE_TOO_LARGE"
	CodeNotAnAgentSession  = "NOT_AN_AGENT_SESSION"
	CodeSessionStopped     = "SESSION_STOPPED"
	CodeCoreDaemonRequired = "CORE_DAEMON_REQUIRED"
	CodeTaskTerminal       = "TASK_TERMINAL"
	CodeContextUnknown     = "CONTEXT_UNKNOWN"
	CodeIntakeFailed       = "INTAKE_FAILED"
)

// Error is a refusal with a stable code. Data carries what the caller prints
// with it, such as the *SendResult of an INTAKE_FAILED.
type Error struct {
	Code    string
	Message string
	Data    any
}

func (e *Error) Error() string { return e.Message }

func errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// CodeOf returns the code of err's *Error, or "" when it has none.
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// TransitionContendedError means every retry of a move lost the compare-and-set.
type TransitionContendedError struct {
	TaskID string
}

func (e *TransitionContendedError) Error() string {
	return fmt.Sprintf("task %s changed on every retry of the move", e.TaskID)
}
