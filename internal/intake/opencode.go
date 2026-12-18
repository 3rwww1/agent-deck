package intake

import (
	"context"
	"fmt"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/session"
)

type openCodeAdapter struct {
	queue    func(*session.Instance, context.Context, string) error
	ready    func(*session.Instance, context.Context) error
	lockWait time.Duration
}

func newOpenCodeAdapter() *openCodeAdapter {
	return &openCodeAdapter{
		queue:    (*session.Instance).QueueOpenCodePrompt,
		ready:    (*session.Instance).OpenCodeIntakeReady,
		lockWait: session.SendTargetLockWait,
	}
}

func (a *openCodeAdapter) Ready(ctx context.Context, inst *session.Instance) error {
	return a.ready(inst, ctx)
}

func (a *openCodeAdapter) Deliver(ctx context.Context, inst *session.Instance, text string) (Receipt, error) {
	return withSendLock(ctx, inst, a.lockWait, nil, func() error {
		if err := a.queue(inst, ctx, text); err != nil {
			return fmt.Errorf("queueing on the OpenCode session of %s: %w", inst.ID, err)
		}
		return nil
	})
}
