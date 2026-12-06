package intake

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/comms"
	"github.com/asheshgoplani/agent-deck/internal/session"
)

func pinOpenCodeQueue(t *testing.T, supported bool) {
	t.Helper()
	prev := openCodeQueueSupported
	openCodeQueueSupported = func(*session.Instance) bool { return supported }
	t.Cleanup(func() { openCodeQueueSupported = prev })
}

func pinCodexQueue(t *testing.T, supported bool) {
	t.Helper()
	prev := codexQueueSupported
	codexQueueSupported = func(*session.Instance) bool { return supported }
	t.Cleanup(func() { codexQueueSupported = prev })
}

func TestFor(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		queue      bool
		want       string
	}{
		{"claude", "claude", false, "claude"},
		{"opencode-2", "opencode", true, "opencode"},
		{"opencode-1", "opencode", false, ""},
		{"codex", "codex", true, "codex"},
		{"codex-without-queue", "codex", false, ""},
		{"shell", "shell", true, ""},
		{"pi", "pi", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pinOpenCodeQueue(t, tc.queue)
			pinCodexQueue(t, tc.queue)
			a, ok := For(&session.Instance{ID: "s-1", Tool: tc.tool})
			got := ""
			switch a.(type) {
			case *claudeAdapter:
				got = "claude"
			case *openCodeAdapter:
				got = "opencode"
			case *codexAdapter:
				got = "codex"
			}
			if ok != (tc.want != "") || got != tc.want {
				t.Fatalf("For(%s) = %T, %v; want %q", tc.tool, a, ok, tc.want)
			}
		})
	}
	if a, ok := For(&session.Instance{ID: "s-2", Tool: "codex", SSHHost: "build-host"}); ok || a != nil {
		t.Fatalf("For(remote codex) = %T, %v; want no adapter", a, ok)
	}
	if a, ok := For(nil); ok || a != nil {
		t.Fatalf("For(nil) = %T, %v", a, ok)
	}
}

type fakeAdapter struct {
	readyAfter int
	calls      int
	err        error
}

func (f *fakeAdapter) Ready(context.Context, *session.Instance) error {
	f.calls++
	if f.readyAfter > 0 && f.calls >= f.readyAfter {
		return nil
	}
	return f.err
}

func (f *fakeAdapter) Deliver(context.Context, *session.Instance, string) (Receipt, error) {
	return Receipt{}, errors.New("not used")
}

func TestWaitReady_PollsUntilReady(t *testing.T) {
	f := &fakeAdapter{readyAfter: 3, err: errors.New("no socket yet")}
	if err := waitReady(context.Background(), f, &session.Instance{}, time.Millisecond, time.Second); err != nil {
		t.Fatalf("waitReady = %v", err)
	}
	if f.calls != 3 {
		t.Fatalf("Ready calls = %d, want 3", f.calls)
	}
}

func TestWaitReady_TimesOutWithTheLastReason(t *testing.T) {
	cause := errors.New("no socket yet")
	f := &fakeAdapter{err: cause}
	start := time.Now()
	err := waitReady(context.Background(), f, &session.Instance{}, time.Millisecond, 30*time.Millisecond)
	if !errors.Is(err, ErrNotReady) || !errors.Is(err, cause) {
		t.Fatalf("waitReady = %v; want ErrNotReady wrapping the last reason", err)
	}
	if waited := time.Since(start); waited < 30*time.Millisecond || waited > time.Second {
		t.Fatalf("waited %s for a 30ms limit", waited)
	}
}

func TestWaitReady_StopsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := waitReady(ctx, &fakeAdapter{err: errors.New("no socket yet")}, &session.Instance{}, time.Millisecond, time.Minute)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("waitReady = %v; want context.Canceled", err)
	}
}

func TestWaitReady_NoAdapterIsNotReady(t *testing.T) {
	if err := WaitReady(context.Background(), &session.Instance{ID: "s-1", Tool: "shell"}); !errors.Is(err, ErrNoAdapter) {
		t.Fatalf("WaitReady on a shell session = %v; want ErrNoAdapter", err)
	}
}

func TestReceipt_StateNames(t *testing.T) {
	if r := accepted(); r.State != comms.ReceiptTransportAccepted || r.Detail != "" {
		t.Fatalf("accepted() = %+v", r)
	}
	if r := failed(errors.New("socket gone")); r.State != comms.ReceiptFailed || r.Detail != "socket gone" {
		t.Fatalf("failed() = %+v", r)
	}
}
