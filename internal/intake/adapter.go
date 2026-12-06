package intake

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/comms"
	"github.com/asheshgoplani/agent-deck/internal/session"
)

// Receipt is what one delivery attempt reached. State is a comms receipt
// name; Detail carries the reason when State is failed.
type Receipt struct {
	State  string
	Detail string
}

func accepted() Receipt { return Receipt{State: comms.ReceiptTransportAccepted} }

func failed(err error) Receipt { return Receipt{State: comms.ReceiptFailed, Detail: err.Error()} }

// Adapter is one tool's native intake. Deliver hands text over once and never
// falls back to typing into the pane; on failure it returns a failed Receipt
// and the cause.
type Adapter interface {
	Ready(ctx context.Context, inst *session.Instance) error
	Deliver(ctx context.Context, inst *session.Instance, text string) (Receipt, error)
}

var (
	// ErrNoAdapter means the session's tool has no native intake.
	ErrNoAdapter = errors.New("session tool has no native intake")
	// ErrNotReady means the intake did not get ready within the wait.
	ErrNotReady = errors.New("native intake not ready")
)

var (
	openCodeQueueSupported = (*session.Instance).SupportsOpenCodeQueue
	codexQueueSupported    = session.SupportsCodexQueue
)

// For returns the native intake of inst's tool, or false when it has none.
func For(inst *session.Instance) (Adapter, bool) {
	switch {
	case inst == nil:
		return nil, false
	case session.IsClaudeCompatible(inst.Tool):
		return newClaudeAdapter(), true
	case inst.Tool == "opencode" && openCodeQueueSupported(inst):
		return newOpenCodeAdapter(), true
	case session.IsCodexCompatible(inst.Tool) && codexQueueSupported(inst):
		return newCodexAdapter(), true
	}
	return nil, false
}

const (
	readyPollInterval = 500 * time.Millisecond
	readyWaitLimit    = 60 * time.Second
)

// WaitReady polls inst's intake until it is ready, for at most 60 seconds.
func WaitReady(ctx context.Context, inst *session.Instance) error {
	a, ok := For(inst)
	if !ok {
		return ErrNoAdapter
	}
	return waitReady(ctx, a, inst, readyPollInterval, readyWaitLimit)
}

func waitReady(ctx context.Context, a Adapter, inst *session.Instance, interval, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		last := a.Ready(ctx, inst)
		if last == nil {
			return nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("%w after %s: %w", ErrNotReady, limit, last)
		}
		timer := time.NewTimer(min(interval, remaining))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// withSendLock runs prepare then write under inst's send lock, the one `session send` takes.
func withSendLock(ctx context.Context, inst *session.Instance, wait time.Duration, prepare, write func() error) (Receipt, error) {
	if inst == nil {
		err := errors.New("no target session")
		return failed(err), err
	}
	if err := ctx.Err(); err != nil {
		return failed(err), err
	}
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline))
	}
	if wait <= 0 {
		err := context.DeadlineExceeded
		return failed(err), err
	}
	lock, err := session.AcquireSendLock(inst.ID, wait)
	if err != nil {
		err = fmt.Errorf("taking the send lock of session %s: %w", inst.ID, err)
		return failed(err), err
	}
	defer lock.Release()
	// The lock wait can outlast a context that has no deadline but gets canceled.
	if err := ctx.Err(); err != nil {
		return failed(err), err
	}
	if prepare != nil {
		if err := prepare(); err != nil {
			return failed(err), err
		}
		// prepare can outlast the deadline, and a write that starts late breaks the claim lease.
		if err := ctx.Err(); err != nil {
			return failed(err), err
		}
	}
	if err := write(); err != nil {
		return failed(err), err
	}
	return accepted(), nil
}
