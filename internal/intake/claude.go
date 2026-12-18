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
func (a *claudeAdapter) Deliver(ctx context.Context, inst *session.Instance, text string) (Receipt, error) {
	var target send.ClaudeSocketTarget
	resolve := func() error {
		var err error
		if target, err = a.resolve(inst); err != nil {
			return fmt.Errorf("resolving the Claude socket of session %s: %w", inst.ID, err)
		}
		return nil
	}
	return withSendLock(ctx, inst, a.lockWait, resolve, func() error {
		if _, err := a.write(target, text); err != nil {
			return fmt.Errorf("writing to the Claude socket of session %s: %w", inst.ID, err)
		}
		return nil
	})
}
