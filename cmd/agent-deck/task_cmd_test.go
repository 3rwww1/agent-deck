package main

import (
	"strings"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/messaging"
	"github.com/asheshgoplani/agent-deck/internal/statedb"
)

func TestTaskOutput_ContendedMovePrintsTaskContended(t *testing.T) {
	var exit int
	out := captureStdout(t, func() {
		exit = printTaskFailure(NewCLIOutput(true, false), &messaging.TransitionContendedError{TaskID: "01T1"})
	})
	assertCLIError(t, out, exit, ErrCodeTaskContended)
}

func TestTaskOutput_ArtifactsTooLargeNamesTheFileHint(t *testing.T) {
	var exit int
	out := captureStdout(t, func() {
		exit = printTaskFailure(NewCLIOutput(true, false), &statedb.ArtifactsTooLargeError{TaskID: "01T1", InlineBytes: 70000, Limit: statedb.MaxTaskInlineBytes})
	})
	got := assertCLIError(t, out, exit, ErrCodeArtifactsTooLarge)
	if text, _ := got["error"].(string); !strings.Contains(text, "--artifact-file") {
		t.Fatalf("error %q gives no hint to write a file and link it", text)
	}
}

func TestTaskOutput_RefusalKeepsItsCode(t *testing.T) {
	var exit int
	out := captureStdout(t, func() {
		exit = printTaskFailure(NewCLIOutput(true, false), &messaging.Error{Code: messaging.CodeTaskTerminal, Message: "task 01T1 is already completed"})
	})
	assertCLIError(t, out, exit, ErrCodeTaskTerminal)
}

func seedSubprocessTask(t *testing.T, db *statedb.StateDB, id string) {
	t.Helper()
	at := time.Now().UTC()
	m := statedb.MessageRow{
		ID: "m-" + id, Kind: statedb.MessageKindMessage, Role: statedb.MessageRoleUser,
		ToSession: "agent-1", ContextID: "c-" + id, Text: "run the tests", CreatedAt: at, UpdatedAt: at,
	}
	task := &statedb.TaskRow{
		ID: id, ContextID: "c-" + id, State: "submitted", CreatedByMessageID: m.ID,
		AgentSession: "agent-1", CreatedAt: at, UpdatedAt: at,
	}
	if err := db.InsertMessageWithTask(&m, task, nil); err != nil {
		t.Fatal(err)
	}
}

func taskFromOutput(t *testing.T, out string, exit int) map[string]any {
	t.Helper()
	got := decodeCLIJSON(t, out)
	if exit != 0 || got["success"] != true {
		t.Fatalf("exit %d, output %v; want success", exit, got)
	}
	task, ok := got["task"].(map[string]any)
	if !ok {
		t.Fatalf("output has no task: %v", got)
	}
	return task
}

func taskState(task map[string]any) any {
	status, _ := task["status"].(map[string]any)
	return status["state"]
}

func TestTaskCLI_MovesAndReads(t *testing.T) {
	parallelSubprocessTest(t)
	home := shortTempDir(t, "admt-")
	out, _, exit := runAgentDeck(t, home, "task", "get", "nosuch", "--json")
	assertCLIError(t, out, exit, ErrCodeNotFound)

	db := openSubprocessDB(t, home)
	seedSubprocessTask(t, db, "01TA")
	seedSubprocessTask(t, db, "01TB")

	out, _, exit = runAgentDeck(t, home, "task", "get", "01TA", "--json")
	if task := taskFromOutput(t, out, exit); task["id"] != "01TA" || taskState(task) != "TASK_STATE_SUBMITTED" {
		t.Fatalf("task get = %v", task)
	}

	out, _, exit = runAgentDeck(t, home, "task", "working", "01TA", "--json")
	if task := taskFromOutput(t, out, exit); taskState(task) != "TASK_STATE_WORKING" {
		t.Fatalf("task working = %v", task)
	}

	out, _, exit = runAgentDeck(t, home, "task", "complete", "01TA",
		"--artifact-text", "all green", "--artifact-link", "https://example.com/runs/report.md", "--json")
	task := taskFromOutput(t, out, exit)
	if taskState(task) != "TASK_STATE_COMPLETED" {
		t.Fatalf("task complete = %v", task)
	}
	artifacts, _ := task["artifacts"].([]any)
	if len(artifacts) != 2 {
		t.Fatalf("artifacts = %v; want the two flags in order", task["artifacts"])
	}
	if second, _ := artifacts[1].(map[string]any); second["name"] != "report.md" {
		t.Fatalf("second artifact = %v; want the link named after its last segment", second)
	}

	out, _, exit = runAgentDeck(t, home, "task", "fail", "01TA", "--json")
	assertCLIError(t, out, exit, ErrCodeTaskTerminal)

	out, _, exit = runAgentDeck(t, home, "task", "fail", "01TB", "--reason", "tests broke", "--json")
	task = taskFromOutput(t, out, exit)
	meta, _ := task["metadata"].(map[string]any)
	ext, _ := meta["agent-deck"].(map[string]any)
	if taskState(task) != "TASK_STATE_FAILED" || ext["reason"] != "tests broke" {
		t.Fatalf("task fail = %v; want failed with the reason", task)
	}

	out, _, exit = runAgentDeck(t, home, "task", "complete", "01TB", "--artifact-link", "http://example.com/x", "--json")
	assertCLIError(t, out, exit, ErrCodeInvalidInput)
}
