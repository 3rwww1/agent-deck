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

func TestClaudeDeliver_WritesOnceUnderTheSendLock(t *testing.T) {
	inst := &session.Instance{ID: "claude-1", Tool: "claude"}
	var written []string
	a := &claudeAdapter{
		lockWait: 10 * time.Millisecond,
		resolve:  func(*session.Instance) (send.ClaudeSocketTarget, error) { return send.ClaudeSocketTarget{Pid: 42}, nil },
		write: func(tg send.ClaudeSocketTarget, text string) (string, error) {
			if _, err := session.AcquireSendLock(inst.ID, time.Nanosecond); !errors.Is(err, session.ErrConfigLockBusy) {
				t.Fatalf("send lock free during the write: %v", err)
			}
			written = append(written, text)
			return "msg-1", nil
		},
	}
	r, err := a.Deliver(context.Background(), inst, "run tests")
	if err != nil || r.State != comms.ReceiptTransportAccepted {
		t.Fatalf("Deliver = %+v, %v", r, err)
	}
	if len(written) != 1 || written[0] != "run tests" {
		t.Fatalf("written = %q", written)
	}
}

func TestClaudeDeliver_FailuresNeverFallBack(t *testing.T) {
	unavailable := &send.Unavailable{Reason: send.ReasonNotInPaneTree}
	committed := &send.CommittedError{Err: errors.New("broken pipe")}
	for _, tc := range []struct {
		name       string
		resolveErr error
		writeErr   error
		want       any
	}{
		{"unavailable", unavailable, nil, &unavailable},
		{"committed", nil, committed, &committed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			a := &claudeAdapter{
				lockWait: 10 * time.Millisecond,
				resolve: func(*session.Instance) (send.ClaudeSocketTarget, error) {
					return send.ClaudeSocketTarget{}, tc.resolveErr
				},
				write: func(send.ClaudeSocketTarget, string) (string, error) {
					writes++
					return "", tc.writeErr
				},
			}
			r, err := a.Deliver(context.Background(), &session.Instance{ID: "claude-1", Tool: "claude"}, "hi")
			if r.State != comms.ReceiptFailed || r.Detail == "" || !errors.As(err, tc.want) {
				t.Fatalf("Deliver = %+v, %v", r, err)
			}
			if tc.resolveErr != nil && writes != 0 {
				t.Fatalf("a refused target got %d writes", writes)
			}
		})
	}
}

func TestClaudeDeliver_BusyTargetIsRefusedBeforeResolving(t *testing.T) {
	held, err := session.AcquireSendLock("claude-busy", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	a := &claudeAdapter{
		lockWait: 10 * time.Millisecond,
		resolve: func(*session.Instance) (send.ClaudeSocketTarget, error) {
			t.Fatal("resolved a target another send holds")
			return send.ClaudeSocketTarget{}, nil
		},
		write: send.SendOverClaudeSocket,
	}
	r, err := a.Deliver(context.Background(), &session.Instance{ID: "claude-busy", Tool: "claude"}, "hi")
	if r.State != comms.ReceiptFailed || !errors.Is(err, session.ErrConfigLockBusy) {
		t.Fatalf("Deliver = %+v, %v", r, err)
	}
}

func TestClaudeDeliver_NoWriteOnceTheDeadlinePassesWhileResolving(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	writes := 0
	a := &claudeAdapter{
		lockWait: time.Second,
		resolve: func(*session.Instance) (send.ClaudeSocketTarget, error) {
			<-ctx.Done()
			return send.ClaudeSocketTarget{Pid: 42}, nil
		},
		write: func(send.ClaudeSocketTarget, string) (string, error) {
			writes++
			return "msg-1", nil
		},
	}
	r, err := a.Deliver(ctx, &session.Instance{ID: "claude-slow", Tool: "claude"}, "hi")
	if r.State != comms.ReceiptFailed || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Deliver = %+v, %v", r, err)
	}
	if writes != 0 {
		t.Fatalf("wrote %d times after the deadline", writes)
	}
}

func TestClaudeReady_IsAResolvableSocket(t *testing.T) {
	refusal := &send.Unavailable{Reason: send.ReasonNoRecord}
	for _, tc := range []struct {
		name string
		err  error
	}{{"resolves", nil}, {"no-record", refusal}} {
		t.Run(tc.name, func(t *testing.T) {
			a := &claudeAdapter{resolve: func(*session.Instance) (send.ClaudeSocketTarget, error) { return send.ClaudeSocketTarget{}, tc.err }}
			err := a.Ready(context.Background(), &session.Instance{ID: "claude-1", Tool: "claude"})
			if (err == nil) != (tc.err == nil) || (tc.err != nil && !errors.Is(err, refusal)) {
				t.Fatalf("Ready = %v", err)
			}
		})
	}
}
