package intake

import (
	"context"
	"fmt"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/send"
	"github.com/asheshgoplani/agent-deck/internal/session"
)

type claudeAdapter struct {
	resolve  func(*session.Instance) (send.ClaudeSocketTarget, error)
	write    func(send.ClaudeSocketTarget, string) (string, error)
	lockWait time.Duration
}

func newClaudeAdapter() *claudeAdapter {
	return &claudeAdapter{
		resolve:  session.ResolveClaudeSocketTarget,
		write:    send.SendOverClaudeSocket,
		lockWait: session.SendTargetLockWait,
	}
}

func (a *claudeAdapter) Ready(_ context.Context, inst *session.Instance) error {
	if _, err := a.resolve(inst); err != nil {
		return fmt.Errorf("resolving the Claude socket of session %s: %w", inst.ID, err)
	}
	return nil
}

// Deliver writes once; a write that fails after commit is failed, never retried.
func (a *claudeAdapter) Deliver(_ context.Context, inst *session.Instance, text string) (Receipt, error) {
	return withSendLock(inst, a.lockWait, func() error {
		target, err := a.resolve(inst)
		if err != nil {
			return fmt.Errorf("resolving the Claude socket of session %s: %w", inst.ID, err)
		}
		if _, err := a.write(target, text); err != nil {
			return fmt.Errorf("writing to the Claude socket of session %s: %w", inst.ID, err)
		}
		return nil
	})
}
