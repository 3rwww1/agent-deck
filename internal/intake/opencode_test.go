package intake

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/comms"
	"github.com/asheshgoplani/agent-deck/internal/session"
)

func TestOpenCodeDeliver_QueuesOnceUnderTheSendLock(t *testing.T) {
	inst := &session.Instance{ID: "oc-1", Tool: "opencode"}
	var queued []string
	a := &openCodeAdapter{
		lockWait: 10 * time.Millisecond,
		queue: func(_ *session.Instance, _ context.Context, text string) error {
			if _, err := session.AcquireSendLock(inst.ID, time.Nanosecond); !errors.Is(err, session.ErrConfigLockBusy) {
				t.Fatalf("send lock free during the queue call: %v", err)
			}
			queued = append(queued, text)
			return nil
		},
	}
	r, err := a.Deliver(context.Background(), inst, "run tests")
	if err != nil || r.State != comms.ReceiptTransportAccepted {
		t.Fatalf("Deliver = %+v, %v", r, err)
	}
	if len(queued) != 1 || queued[0] != "run tests" {
		t.Fatalf("queued = %q", queued)
	}
}

func TestOpenCodeDeliver_UnconfirmedQueueFails(t *testing.T) {
	cause := errors.New("queue acceptance unconfirmed (not retried)")
	a := &openCodeAdapter{
		lockWait: 10 * time.Millisecond,
		queue:    func(*session.Instance, context.Context, string) error { return cause },
	}
	r, err := a.Deliver(context.Background(), &session.Instance{ID: "oc-1", Tool: "opencode"}, "hi")
	if r.State != comms.ReceiptFailed || r.Detail == "" || !errors.Is(err, cause) {
		t.Fatalf("Deliver = %+v, %v", r, err)
	}
}

func TestOpenCodeReady_AsksTheSessionAPI(t *testing.T) {
	cause := errors.New("opencode api did not answer")
	for _, tc := range []struct {
		name string
		err  error
	}{{"answers", nil}, {"silent", cause}} {
		t.Run(tc.name, func(t *testing.T) {
			a := &openCodeAdapter{ready: func(*session.Instance, context.Context) error { return tc.err }}
			if err := a.Ready(context.Background(), &session.Instance{ID: "oc-1", Tool: "opencode"}); !errors.Is(err, tc.err) || (err == nil) != (tc.err == nil) {
				t.Fatalf("Ready = %v", err)
			}
		})
	}
}
