package fakeintake_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/send"
	"github.com/asheshgoplani/agent-deck/internal/testutil/fakeintake"
)

func run(t *testing.T, bin string, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	return string(out), err
}

func TestOpenCode_AnswersTheSessionAPIAndLogsEveryCall(t *testing.T) {
	fakes := fakeintake.Install(t, fakeintake.Config{})

	if out, err := run(t, fakes.OpenCode(), "", "--version"); err != nil || strings.TrimSpace(out) != "2.0.0" {
		t.Fatalf("--version = %q, %v; want 2.0.0", out, err)
	}
	if _, err := run(t, fakes.OpenCode(), "", "api", "session.get", "--param", "sessionID=ses_a"); err != nil {
		t.Fatalf("session.get: %v", err)
	}
	out, err := run(t, fakes.OpenCode(), "", "api", "session.prompt", "--param", "sessionID=ses_a", "--data", `{"text":"hi","delivery":"queue"}`)
	if err != nil {
		t.Fatalf("session.prompt: %v", err)
	}
	var res struct {
		Data struct{ ID, SessionID, Delivery string }
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || !strings.HasPrefix(res.Data.ID, "msg_") || res.Data.SessionID != "ses_a" || res.Data.Delivery != "queue" {
		t.Fatalf("session.prompt answer = %q, %v", out, err)
	}

	got := fakes.Events(t, fakeintake.OpenCodeName)
	want := []fakeintake.Event{
		{Kind: fakeintake.KindCall, Argv: []string{"--version"}},
		{Kind: fakeintake.KindCall, Argv: []string{"api", "session.get", "--param", "sessionID=ses_a"}},
		{Kind: fakeintake.KindCall, Argv: []string{"api", "session.prompt", "--param", "sessionID=ses_a", "--data", `{"text":"hi","delivery":"queue"}`}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %+v; want %+v", got, want)
	}
}

func TestOpenCode_ConfiguredFailuresAndVersion(t *testing.T) {
	fakes := fakeintake.Install(t, fakeintake.Config{OpenCodeVersion: "1.4.2", OpenCodeAPIFails: true})
	if out, err := run(t, fakes.OpenCode(), "", "--version"); err != nil || strings.TrimSpace(out) != "1.4.2" {
		t.Fatalf("--version = %q, %v; want 1.4.2", out, err)
	}
	if _, err := run(t, fakes.OpenCode(), "", "api", "session.get", "--param", "sessionID=ses_a"); err == nil {
		t.Fatal("session.get succeeded with OpenCodeAPIFails set")
	}
}

func TestCodexQueueAndPush_LogArgvAndInput(t *testing.T) {
	fakes := fakeintake.Install(t, fakeintake.Config{PushExitCode: 3})
	if _, err := run(t, fakes.Codex(), "queued text", "queue", "--session", "s-1"); err != nil {
		t.Fatalf("codex queue: %v", err)
	}
	_, err := run(t, fakes.Push(), `{"task":"t-1"}`, "--to", "hook")
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Fatalf("push = %v; want exit code 3", err)
	}
	if got, want := fakes.Events(t, fakeintake.CodexName), []fakeintake.Event{{Kind: fakeintake.KindCall, Argv: []string{"queue", "--session", "s-1"}, Input: "queued text"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("codex events = %+v; want %+v", got, want)
	}
	if got, want := fakes.Events(t, fakeintake.PushName), []fakeintake.Event{{Kind: fakeintake.KindCall, Argv: []string{"--to", "hook"}, Input: `{"task":"t-1"}`}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("push events = %+v; want %+v", got, want)
	}
}

// The fake Claude must pass the same vetting a real one does, so the send path under test is the real one.
func TestClaude_PublishesASocketTheRealSendPathAccepts(t *testing.T) {
	fakes := fakeintake.Install(t, fakeintake.Config{})
	claudeDir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, fakes.Claude(), "--session-id", "11111111-2222-3333-4444-555555555555")
	cmd.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+claudeDir)
	// SIGTERM lets the fake remove its socket directory; a kill would leak it.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	if err := cmd.Start(); err != nil {
		t.Fatalf("start fake claude: %v", err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()

	recordPath := filepath.Join(claudeDir, "sessions", strconv.Itoa(cmd.Process.Pid)+".json")
	var rec send.ClaudeSocketRecord
	deadline := time.Now().Add(10 * time.Second)
	for {
		if data, err := os.ReadFile(recordPath); err == nil {
			var raw struct {
				SessionID           string `json:"sessionId"`
				Pid                 int    `json:"pid"`
				PeerProtocol        int    `json:"peerProtocol"`
				MessagingSocketPath string `json:"messagingSocketPath"`
			}
			if json.Unmarshal(data, &raw) == nil && raw.MessagingSocketPath != "" {
				rec = send.ClaudeSocketRecord{Pid: raw.Pid, SessionID: raw.SessionID, PeerProtocol: raw.PeerProtocol, MessagingSocketPath: raw.MessagingSocketPath}
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no session record at %s", recordPath)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if rec.Pid != cmd.Process.Pid || rec.SessionID != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("record = %+v; want pid %d and the --session-id value", rec, cmd.Process.Pid)
	}

	target, err := send.ResolveClaudeSocketTarget(rec, claudeDir)
	if err != nil {
		t.Fatalf("ResolveClaudeSocketTarget: %v", err)
	}
	if _, err := send.SendOverClaudeSocket(target, "run the tests"); err != nil {
		t.Fatalf("SendOverClaudeSocket: %v", err)
	}

	var lines []fakeintake.Event
	for deadline = time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if lines = fakes.EventsOfKind(t, fakeintake.ClaudeName, fakeintake.KindLine); len(lines) > 0 {
			break
		}
	}
	if len(lines) != 1 {
		t.Fatalf("socket lines = %+v; want one user frame", lines)
	}
	var frame struct {
		Type      string `json:"type"`
		SessionID string `json:"sessionId"`
		Message   struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(lines[0].Input), &frame); err != nil || frame.Type != "user" || frame.Message.Content != "run the tests" {
		t.Fatalf("frame = %q, %v", lines[0].Input, err)
	}
	if starts := fakes.EventsOfKind(t, fakeintake.ClaudeName, fakeintake.KindStart); len(starts) != 1 || !reflect.DeepEqual(starts[0].Argv, []string{"--session-id", "11111111-2222-3333-4444-555555555555"}) {
		t.Fatalf("start events = %+v", starts)
	}
}
