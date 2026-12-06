package main

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/comms"
	"github.com/asheshgoplani/agent-deck/internal/intake"
	"github.com/asheshgoplani/agent-deck/internal/messaging"
	"github.com/asheshgoplani/agent-deck/internal/statedb"
)

func decodeCLIJSON(t *testing.T, out string) map[string]any {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("output is not one JSON object: %v\n%s", err, out)
	}
	return got
}

func assertCLIError(t *testing.T, out string, exit int, wantCode string) map[string]any {
	t.Helper()
	got := decodeCLIJSON(t, out)
	if got["success"] != false || got["code"] != wantCode || got["error"] == "" || got["error"] == nil {
		t.Fatalf("error output = %v; want success false, code %s and an error text", got, wantCode)
	}
	if exit == 0 {
		t.Fatalf("exit 0 on %s", wantCode)
	}
	return got
}

func openMessagingTestDB(t *testing.T) *statedb.StateDB {
	t.Helper()
	db, err := statedb.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	return db
}

func storedSend(t *testing.T, db *statedb.StateDB, withTask bool, receipt intake.Receipt) *messaging.SendResult {
	t.Helper()
	at := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	m := statedb.MessageRow{
		ID: "01M1", Kind: statedb.MessageKindMessage, Role: statedb.MessageRoleUser,
		FromSession: "client-1", ToSession: "agent-1", ContextID: "01C1", Text: "run the tests",
		Receipt: receipt.State, ReceiptDetail: receipt.Detail, CreatedAt: at, UpdatedAt: at,
	}
	res := &messaging.SendResult{Message: m, Receipt: receipt}
	var task *statedb.TaskRow
	if withTask {
		task = &statedb.TaskRow{
			ID: "01T1", ContextID: "01C1", State: "submitted", CreatedByMessageID: m.ID,
			AgentSession: "agent-1", ClientSession: "client-1", CreatedAt: at, UpdatedAt: at,
		}
		res.Task = task
	}
	if err := db.InsertMessageWithTask(&m, task, nil); err != nil {
		t.Fatal(err)
	}
	return res
}

func TestMessageSendOutput_SuccessPrintsMessageTaskAndReceipt(t *testing.T) {
	db := openMessagingTestDB(t)
	res := storedSend(t, db, true, intake.Receipt{State: comms.ReceiptTransportAccepted})
	var exit int
	out := captureStdout(t, func() { exit = printSendOutcome(NewCLIOutput(true, false), db, res, nil) })
	if exit != 0 {
		t.Fatalf("exit %d on success", exit)
	}
	got := decodeCLIJSON(t, out)
	if got["success"] != true {
		t.Fatalf("success = %v", got["success"])
	}
	msg, _ := got["message"].(map[string]any)
	if msg["messageId"] != "01M1" || msg["role"] != "ROLE_USER" {
		t.Fatalf("message = %v; want the stored A2A Message", msg)
	}
	task, _ := got["task"].(map[string]any)
	status, _ := task["status"].(map[string]any)
	if task["id"] != "01T1" || status["state"] != "TASK_STATE_SUBMITTED" {
		t.Fatalf("task = %v; want the new A2A Task", task)
	}
	receipt, _ := got["receipt"].(map[string]any)
	if receipt["state"] != comms.ReceiptTransportAccepted {
		t.Fatalf("receipt = %v", receipt)
	}
}

func TestMessageSendOutput_PlainMessageHasNoTask(t *testing.T) {
	db := openMessagingTestDB(t)
	res := storedSend(t, db, false, intake.Receipt{State: comms.ReceiptTransportAccepted})
	out := captureStdout(t, func() { printSendOutcome(NewCLIOutput(true, false), db, res, nil) })
	if _, ok := decodeCLIJSON(t, out)["task"]; ok {
		t.Fatalf("a plain Message printed a task: %s", out)
	}
}

func TestMessageSendOutput_IntakeFailedCarriesMessageTaskAndReceipt(t *testing.T) {
	db := openMessagingTestDB(t)
	res := storedSend(t, db, true, intake.Receipt{State: comms.ReceiptFailed, Detail: "socket gone"})
	err := &messaging.Error{Code: messaging.CodeIntakeFailed, Message: "delivering to agent-1: delivery failed: socket gone", Data: res}
	var exit int
	out := captureStdout(t, func() { exit = printSendOutcome(NewCLIOutput(true, false), db, nil, err) })
	got := assertCLIError(t, out, exit, ErrCodeIntakeFailed)
	if msg, _ := got["message"].(map[string]any); msg["messageId"] != "01M1" {
		t.Fatalf("INTAKE_FAILED message = %v", got["message"])
	}
	if task, _ := got["task"].(map[string]any); task["id"] != "01T1" {
		t.Fatalf("INTAKE_FAILED task = %v; the caller needs the Task id", got["task"])
	}
	if receipt, _ := got["receipt"].(map[string]any); receipt["state"] != comms.ReceiptFailed || receipt["detail"] != "socket gone" {
		t.Fatalf("INTAKE_FAILED receipt = %v", got["receipt"])
	}
}

func TestMessageSendOutput_RefusalPrintsItsCode(t *testing.T) {
	err := &messaging.Error{Code: messaging.CodeSessionStopped, Message: "session stopped"}
	var exit int
	out := captureStdout(t, func() { exit = printSendOutcome(NewCLIOutput(true, false), nil, nil, err) })
	if got := assertCLIError(t, out, exit, ErrCodeSessionStopped); got["error"] != "session stopped" {
		t.Fatalf("error = %v; want the contract text", got["error"])
	}
}

func TestMessageSendCLI_Refusals(t *testing.T) {
	parallelSubprocessTest(t)
	home := shortTempDir(t, "adms-")
	seedSessions(t, home, nil, "shell1")
	for _, tc := range []struct {
		name string
		args []string
		code string
	}{
		{"no-text", []string{"message", "send", "shell1", "--json"}, ErrCodeInvalidInput},
		{"unknown-session", []string{"message", "send", "nosuch", "hello", "--json"}, ErrCodeNotFound},
		{"shell-session", []string{"message", "send", "shell1", "hello", "--json"}, ErrCodeNotAnAgentSession},
		{"eta-without-expect-result", []string{"message", "send", "shell1", "hello", "--eta", "30m", "--json"}, ErrCodeInvalidInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, stderr, exit := runAgentDeck(t, home, tc.args...)
			if stderr != "" && out == "" {
				t.Logf("stderr: %s", stderr)
			}
			assertCLIError(t, out, exit, tc.code)
		})
	}
	db := openSubprocessDB(t, home)
	for _, table := range []string{"messages", "tasks"} {
		var n int
		if err := db.DB().QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("%d %s rows after refusals only", n, table)
		}
	}
}
