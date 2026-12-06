package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/session"
	"github.com/asheshgoplani/agent-deck/internal/testutil"
	"github.com/asheshgoplani/agent-deck/internal/testutil/fakeintake"
)

const e2eAgentClaudeSID = "11111111-2222-3333-4444-555555555555"

type messageE2E struct {
	home          string
	fakes         fakeintake.Fakes
	agent, client *session.Instance
}

// newMessageE2E runs a fake Claude Agent session and a fake OpenCode Client session in real tmux panes.
func newMessageE2E(t *testing.T) *messageE2E {
	t.Helper()
	testutil.RequireTmux(t)
	if testing.Short() {
		t.Skip("starts real tmux sessions")
	}
	home := shortTempDir(t, "adme-")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	e := &messageE2E{home: home, fakes: fakeintake.Install(t, fakeintake.Config{})}

	e.agent = session.NewInstanceWithTool("agent", t.TempDir(), "claude")
	e.agent.ClaudeSessionID = e2eAgentClaudeSID
	e.agent.Command = e.fakes.Claude()
	// The tmux server may predate this test's HOME, and the CLI looks for the Claude record under it.
	e.startPane(t, e.agent, "env HOME="+home+" "+e.fakes.Claude()+" --session-id "+e2eAgentClaudeSID)

	e.client = session.NewInstanceWithTool("client", t.TempDir(), "opencode")
	e.client.OpenCodeSessionID = "ses_client"
	e.client.Command = e.fakes.OpenCode()
	e.startPane(t, e.client, e.fakes.OpenCode())

	storage, err := session.NewStorageWithProfile("ch_support_test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storage.Close() })
	if err := storage.SaveWithGroups([]*session.Instance{e.agent, e.client}, nil); err != nil {
		t.Fatal(err)
	}
	e.waitForClaudeRecord(t)
	return e
}

func (e *messageE2E) startPane(t *testing.T, inst *session.Instance, command string) {
	t.Helper()
	pane := inst.GetTmuxSession()
	if err := pane.Start(command); err != nil {
		t.Fatalf("starting the %s pane: %v", inst.Title, err)
	}
	t.Cleanup(func() { _ = pane.Kill() })
}

func (e *messageE2E) waitForClaudeRecord(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if records, _ := filepath.Glob(filepath.Join(e.home, ".claude", "sessions", "*.json")); len(records) > 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the fake Claude published no session record")
}

func (e *messageE2E) run(t *testing.T, extraEnv []string, args ...string) map[string]any {
	t.Helper()
	out, stderr, exit := runAgentDeckEnv(t, e.home, "", extraEnv, args...)
	got := decodeCLIJSON(t, out)
	if exit != 0 || got["success"] != true {
		t.Fatalf("agent-deck %s: exit %d\n%s\n%s", strings.Join(args, " "), exit, out, stderr)
	}
	return got
}

func (e *messageE2E) openCodePrompts(t *testing.T) []fakeintake.Event {
	t.Helper()
	var prompts []fakeintake.Event
	for _, ev := range e.fakes.EventsOfKind(t, fakeintake.OpenCodeName, fakeintake.KindCall) {
		if len(ev.Argv) > 1 && ev.Argv[0] == "api" && ev.Argv[1] == "session.prompt" {
			prompts = append(prompts, ev)
		}
	}
	return prompts
}

// Quickstart check 1: a plain Message reaches the Agent session through its Native intake.
func TestMessageE2E_PlainMessageReachesTheClaudeSocket(t *testing.T) {
	e := newMessageE2E(t)
	got := e.run(t, nil, "message", "send", e.agent.ID, "hello", "--json")
	if receipt, _ := got["receipt"].(map[string]any); receipt["state"] != "transport_accepted" {
		t.Fatalf("receipt = %v; want transport_accepted", got["receipt"])
	}
	if _, ok := got["task"]; ok {
		t.Fatalf("a plain send printed a task: %v", got)
	}
	var lines []fakeintake.Event
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if lines = e.fakes.EventsOfKind(t, fakeintake.ClaudeName, fakeintake.KindLine); len(lines) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(lines) != 1 || !strings.Contains(lines[0].Input, "hello") {
		t.Fatalf("Claude socket lines = %+v; want one carrying hello", lines)
	}
	pane, err := e.agent.GetTmuxSession().CapturePaneFresh()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(pane, "hello") {
		t.Fatalf("the Message was typed into the pane:\n%s", pane)
	}
}

// Quickstart check 2: a Task runs to completion and the Client session gets exactly one push.
func TestMessageE2E_TaskRunsToCompletionAndPushesTheClientOnce(t *testing.T) {
	e := newMessageE2E(t)
	sent := e.run(t, []string{"AGENTDECK_INSTANCE_ID=" + e.client.ID},
		"message", "send", e.agent.ID, "run tests", "--expect-result", "--json")
	task, _ := sent["task"].(map[string]any)
	id, _ := task["id"].(string)
	if id == "" {
		t.Fatalf("an --expect-result send printed no task id: %v", sent)
	}

	e.run(t, nil, "task", "working", id, "--json")
	if prompts := e.openCodePrompts(t); len(prompts) != 0 {
		t.Fatalf("a move to working pushed the Client: %+v", prompts)
	}

	report := filepath.Join(t.TempDir(), "report.txt")
	if err := os.WriteFile(report, []byte("all green\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.run(t, nil, "task", "complete", id, "--artifact-file", report, "--json")

	got, _ := e.run(t, nil, "task", "get", id, "--json")["task"].(map[string]any)
	if taskState(got) != "TASK_STATE_COMPLETED" {
		t.Fatalf("task get = %v; want completed", got)
	}
	if artifacts, _ := got["artifacts"].([]any); len(artifacts) != 1 {
		t.Fatalf("artifacts = %v; want the report", got["artifacts"])
	}
	prompts := e.openCodePrompts(t)
	if len(prompts) != 1 || !strings.Contains(strings.Join(prompts[0].Argv, " "), "is now completed") {
		t.Fatalf("Client pushes = %+v; want one for completed", prompts)
	}

	db := openSubprocessDB(t, e.home)
	stored, err := db.GetTask(id)
	if err != nil {
		t.Fatal(err)
	}
	creating, err := db.GetMessage(stored.CreatedByMessageID)
	if err != nil {
		t.Fatal(err)
	}
	if creating.Text != "run tests" {
		t.Fatalf("creating Message = %+v; want the run tests Message", creating)
	}
}
