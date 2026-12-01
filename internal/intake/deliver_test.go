package intake

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/comms"
	"github.com/asheshgoplani/agent-deck/internal/send"
	"github.com/asheshgoplani/agent-deck/internal/session"
)

type deliverFunc func(ctx context.Context) (Receipt, error)

func (f deliverFunc) Ready(context.Context, *session.Instance) error { return nil }

func (f deliverFunc) Deliver(ctx context.Context, _ *session.Instance, _ string) (Receipt, error) {
	return f(ctx)
}

func TestDeliverTimeoutIsFifteenSeconds(t *testing.T) {
	if DeliverTimeout != 15*time.Second {
		t.Fatalf("DeliverTimeout = %s, want 15s", DeliverTimeout)
	}
}

func TestDeliverWithin_EndsAHungDeliveryAtTheDeadline(t *testing.T) {
	hung := deliverFunc(func(ctx context.Context) (Receipt, error) {
		<-ctx.Done()
		return Receipt{}, ctx.Err()
	})
	start := time.Now()
	r, err := deliverWithin(context.Background(), hung, &session.Instance{ID: "s-1"}, "hi", 50*time.Millisecond)
	if waited := time.Since(start); waited < 50*time.Millisecond || waited > time.Second {
		t.Fatalf("waited %s for a 50ms deadline", waited)
	}
	if !errors.Is(err, context.DeadlineExceeded) || r.State != comms.ReceiptFailed || r.Detail == "" {
		t.Fatalf("deliverWithin = %+v, %v; want a failed Receipt wrapping the deadline", r, err)
	}
}

func TestDeliverWithin_PassesTheDeadlineAndTheReceipt(t *testing.T) {
	var deadline time.Time
	ok := deliverFunc(func(ctx context.Context) (Receipt, error) {
		deadline, _ = ctx.Deadline()
		return accepted(), nil
	})
	start := time.Now()
	r, err := deliverWithin(context.Background(), ok, &session.Instance{ID: "s-1"}, "hi", time.Minute)
	if err != nil || r != accepted() {
		t.Fatalf("deliverWithin = %+v, %v; want accepted", r, err)
	}
	if d := deadline.Sub(start); d < 59*time.Second || d > time.Minute+time.Second {
		t.Fatalf("Deliver deadline %s after the call, want 1m", d)
	}
}

func TestDeliverWithin_KeepsAnAdapterFailure(t *testing.T) {
	cause := errors.New("socket gone")
	broken := deliverFunc(func(context.Context) (Receipt, error) { return failed(cause), cause })
	r, err := deliverWithin(context.Background(), broken, &session.Instance{ID: "s-1"}, "hi", time.Minute)
	if !errors.Is(err, cause) || r != failed(cause) {
		t.Fatalf("deliverWithin = %+v, %v; want the adapter's failed Receipt", r, err)
	}
}

func TestDeliver_NoAdapterIsAFailedReceipt(t *testing.T) {
	r, err := Deliver(context.Background(), &session.Instance{ID: "s-1", Tool: "shell"}, "hi")
	if !errors.Is(err, ErrNoAdapter) || r.State != comms.ReceiptFailed {
		t.Fatalf("Deliver on a shell session = %+v, %v; want ErrNoAdapter", r, err)
	}
}

// A send lock held past the deadline must not stretch a delivery past its claim lease.
func TestDeliverWithin_LockWaitEndsAtTheDeadline(t *testing.T) {
	held, err := session.AcquireSendLock("claude-held", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	a := &claudeAdapter{
		lockWait: session.SendTargetLockWait,
		resolve: func(*session.Instance) (send.ClaudeSocketTarget, error) {
			t.Fatal("resolved a target another send holds")
			return send.ClaudeSocketTarget{}, nil
		},
		write: send.SendOverClaudeSocket,
	}
	start := time.Now()
	r, err := deliverWithin(context.Background(), a, &session.Instance{ID: "claude-held", Tool: "claude"}, "hi", 200*time.Millisecond)
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("waited %s on the send lock for a 200ms deadline", waited)
	}
	if err == nil || r.State != comms.ReceiptFailed {
		t.Fatalf("deliverWithin = %+v, %v; want a failed Receipt", r, err)
	}
}

func TestDeliver_NoWriteAfterTheDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	claude := &claudeAdapter{
		lockWait: 10 * time.Millisecond,
		resolve:  func(*session.Instance) (send.ClaudeSocketTarget, error) { return send.ClaudeSocketTarget{}, nil },
		write: func(send.ClaudeSocketTarget, string) (string, error) {
			t.Fatal("wrote after the context ended")
			return "", nil
		},
	}
	openCode := &openCodeAdapter{
		lockWait: 10 * time.Millisecond,
		queue: func(*session.Instance, context.Context, string) error {
			t.Fatal("queued after the context ended")
			return nil
		},
	}
	for name, a := range map[string]Adapter{"claude": claude, "opencode": openCode} {
		r, err := a.Deliver(ctx, &session.Instance{ID: "s-" + name, Tool: name}, "hi")
		if !errors.Is(err, context.Canceled) || r.State != comms.ReceiptFailed {
			t.Fatalf("%s Deliver on an ended context = %+v, %v; want a failed Receipt wrapping it", name, r, err)
		}
	}
}
