package intake

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/comms"
	"github.com/asheshgoplani/agent-deck/internal/session"
)

// codexStub writes a `codex` stand-in that records its argv and environment, then runs body.
func codexStub(t *testing.T, body string) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin = filepath.Join(dir, "codex")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done > \"" + dir + "/argv\"\nenv > \"" + dir + "/env\"\n" + body + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func stubCodexAdapter(t *testing.T, bin string, extraEnv ...string) *codexAdapter {
	t.Helper()
	return &codexAdapter{
		liveThread: func(*session.Instance) string { return "019a-thread" },
		command: func(inst *session.Instance) (string, []string, error) {
			if _, err := session.AcquireSendLock(inst.ID, time.Nanosecond); !errors.Is(err, session.ErrConfigLockBusy) {
				t.Errorf("send lock free while building the codex queue call: %v", err)
			}
			return bin, extraEnv, nil
		},
		lockWait: 10 * time.Millisecond,
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

func codexInst() *session.Instance {
	return &session.Instance{ID: "cx-1", Tool: "codex", CodexSessionID: "019a-thread"}
}

func TestCodexDeliver_QueuesOnTheThread(t *testing.T) {
	bin, dir := codexStub(t, "exit 0")
	r, err := stubCodexAdapter(t, bin).Deliver(context.Background(), codexInst(), "--resume and run tests")
	if err != nil || r.State != comms.ReceiptTransportAccepted {
		t.Fatalf("Deliver = %+v, %v; want transport_accepted", r, err)
	}
	want := []string{"queue", "--thread=019a-thread", "--message=--resume and run tests"}
	if got := readLines(t, filepath.Join(dir, "argv")); !slices.Equal(got, want) {
		t.Fatalf("codex argv = %q, want %q", got, want)
	}
}

func TestCodexDeliver_NonZeroExitFails(t *testing.T) {
	bin, _ := codexStub(t, "echo 'thread not found' >&2\nexit 3")
	r, err := stubCodexAdapter(t, bin).Deliver(context.Background(), codexInst(), "hi")
	if err == nil || r.State != comms.ReceiptFailed || !strings.Contains(r.Detail, "thread not found") {
		t.Fatalf("Deliver = %+v, %v; want a failed Receipt naming the stderr", r, err)
	}
}

func TestCodexDeliver_RunsNothingUnlessTheLiveTUIOwnsTheStoredThread(t *testing.T) {
	for _, tc := range []struct{ name, stored, live string }{
		{"no-stored-thread", "", "019a-thread"},
		{"no-live-tui", "019a-thread", ""},
		{"thread-moved", "019a-thread", "019b-after-new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, dir := codexStub(t, "exit 0")
			inst := codexInst()
			inst.CodexSessionID = tc.stored
			a := stubCodexAdapter(t, bin)
			a.liveThread = func(*session.Instance) string { return tc.live }
			r, err := a.Deliver(context.Background(), inst, "hi")
			if err == nil || r.State != comms.ReceiptFailed {
				t.Fatalf("Deliver = %+v, %v; want failed", r, err)
			}
			if _, statErr := os.Stat(filepath.Join(dir, "argv")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("codex queue ran: %v", statErr)
			}
		})
	}
}

func TestCodexDeliver_DetailIsTheLastStderrLineWithoutTheMessage(t *testing.T) {
	text := "deploy key is in vault/prod please rotate"
	bin, _ := codexStub(t, "i=0; while [ $i -lt 500 ]; do echo \"backtrace frame $i\" >&2; i=$((i+1)); done\n"+
		"echo \"error: invalid value '$3' for '--message <TEXT>'\" >&2\nexit 2")
	r, err := stubCodexAdapter(t, bin).Deliver(context.Background(), codexInst(), text)
	if err == nil || r.State != comms.ReceiptFailed {
		t.Fatalf("Deliver = %+v, %v; want failed", r, err)
	}
	if strings.Contains(r.Detail, "vault/prod") || strings.Contains(r.Detail, "backtrace frame") {
		t.Fatalf("Detail keeps the message text or earlier stderr: %q", r.Detail)
	}
	if !strings.Contains(r.Detail, "error: invalid value") || len(r.Detail) > 512 {
		t.Fatalf("Detail = %q (%d bytes); want the last stderr line, bounded", r.Detail, len(r.Detail))
	}
}

func TestCodexDeliver_BuildsTheChildEnvThroughChildenv(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "leak")
	t.Setenv("CLAUDE_JOB_DIR", "/jobs/1")
	bin, dir := codexStub(t, "exit 0")
	if _, err := stubCodexAdapter(t, bin, "CODEX_HOME=/acct").Deliver(context.Background(), codexInst(), "hi"); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	env := readLines(t, filepath.Join(dir, "env"))
	if !slices.Contains(env, "CODEX_HOME=/acct") {
		t.Fatalf("child env lacks the session's CODEX_HOME: %q", env)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "TELEGRAM_") || strings.HasPrefix(kv, "CLAUDE_JOB_DIR=") {
			t.Fatalf("child env kept %q, which childenv strips", kv)
		}
	}
}

func TestCodexDeliver_ExitZeroWithAChildHoldingStdoutIsAccepted(t *testing.T) {
	bin, dir := codexStub(t, "sleep 30 &\necho $! > \"$(dirname \"$0\")/child.pid\"\nexit 0")
	start := time.Now()
	r, err := stubCodexAdapter(t, bin).Deliver(context.Background(), codexInst(), "hi")
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("returned after %s; a child holding stdout kept the call open", waited)
	}
	if err != nil || r.State != comms.ReceiptTransportAccepted {
		t.Fatalf("Deliver = %+v, %v; want transport_accepted for exit 0", r, err)
	}
	requireChildGone(t, filepath.Join(dir, "child.pid"))
}

func TestCodexDeliver_DeadlineKillsTheWholeGroup(t *testing.T) {
	bin, dir := codexStub(t, "sleep 30 &\necho $! > \"$(dirname \"$0\")/child.pid\"\nsleep 30")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	r, err := stubCodexAdapter(t, bin).Deliver(ctx, codexInst(), "hi")
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("returned after %s for a 300ms deadline", waited)
	}
	if err == nil || r.State != comms.ReceiptFailed {
		t.Fatalf("Deliver = %+v, %v; want failed at the deadline", r, err)
	}
	requireChildGone(t, filepath.Join(dir, "child.pid"))
}

func TestCodexReady_FollowsTheLiveTUI(t *testing.T) {
	a := stubCodexAdapter(t, "codex")
	a.command = func(*session.Instance) (string, []string, error) { return "codex", nil, nil }
	live := ""
	a.liveThread = func(*session.Instance) string { return live }
	if err := a.Ready(context.Background(), codexInst()); err == nil {
		t.Fatal("Ready before the TUI owns the thread = nil")
	}
	live = "019a-thread"
	if err := a.Ready(context.Background(), codexInst()); err != nil {
		t.Fatalf("Ready once the TUI owns the thread = %v", err)
	}
	cause := errors.New("remote session")
	a.command = func(*session.Instance) (string, []string, error) { return "", nil, cause }
	if err := a.Ready(context.Background(), codexInst()); !errors.Is(err, cause) {
		t.Fatalf("Ready with no reachable codex = %v, want %v", err, cause)
	}
}

// requireChildGone treats a zombie as gone: an orphan's reaper may never wait on it.
func requireChildGone(t *testing.T, pidFile string) {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("reading the child pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("child pid %q: %v", data, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
			fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
			if len(fields) > 0 && fields[0] == "Z" {
				return
			}
		} else if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
	}
	t.Fatalf("child %d still runs after Deliver returned", pid)
}
