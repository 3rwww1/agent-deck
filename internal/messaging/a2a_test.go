package messaging

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/statedb"
)

var (
	t0  = time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)
	eta = time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
)

func requireJSON(t *testing.T, v any, want string) {
	t.Helper()
	got, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("unmarshal got: %v", err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("unmarshal want: %v", err)
	}
	gn, _ := json.Marshal(g)
	wn, _ := json.Marshal(w)
	if string(gn) != string(wn) {
		t.Fatalf("JSON mismatch\n got: %s\nwant: %s", gn, wn)
	}
}

func TestA2AState(t *testing.T) {
	for state, want := range map[string]string{
		"submitted":      "TASK_STATE_SUBMITTED",
		"working":        "TASK_STATE_WORKING",
		"input_required": "TASK_STATE_INPUT_REQUIRED",
		"auth_required":  "TASK_STATE_AUTH_REQUIRED",
		"completed":      "TASK_STATE_COMPLETED",
		"failed":         "TASK_STATE_FAILED",
		"canceled":       "TASK_STATE_CANCELED",
		"rejected":       "TASK_STATE_REJECTED",
	} {
		if got, err := A2AState(state); err != nil || got != want {
			t.Fatalf("A2AState(%q) = %q, %v; want %q", state, got, err, want)
		}
	}
	for _, bad := range []string{"", "unknown", "TASK_STATE_WORKING", "Working"} {
		if got, err := A2AState(bad); err == nil {
			t.Fatalf("A2AState(%q) = %q, nil; want an error", bad, got)
		}
	}
}

func TestEncodeMessage(t *testing.T) {
	m := &statedb.MessageRow{
		ID: "01M", Kind: statedb.MessageKindMessage, Role: statedb.MessageRoleUser,
		FromSession: "e5f6a7b8-1789960000", ToSession: "a1b2c3d4-1789969623",
		TaskID: "01T", ContextID: "01C", Text: "Rebase on main and rerun the tests.",
		ExtJSON: []byte(`{"expectsResult":true,"eta":"2026-12-01T11:00:00Z"}`),
	}
	got, err := EncodeMessage(m)
	if err != nil {
		t.Fatalf("EncodeMessage: %v", err)
	}
	requireJSON(t, got, `{
		"messageId": "01M", "contextId": "01C", "taskId": "01T", "role": "ROLE_USER",
		"parts": [{"text": "Rebase on main and rerun the tests."}],
		"metadata": {"agent-deck": {"fromSession": "e5f6a7b8-1789960000", "expectsResult": true, "eta": "2026-12-01T11:00:00Z"}}
	}`)
}

func TestEncodeMessage_CreatingMessageHasNoTaskIDAndAgentRoleMaps(t *testing.T) {
	got, err := EncodeMessage(&statedb.MessageRow{ID: "01Q", Role: statedb.MessageRoleAgent, ContextID: "01C", Text: "Which branch?"})
	if err != nil {
		t.Fatalf("EncodeMessage: %v", err)
	}
	requireJSON(t, got, `{"messageId": "01Q", "contextId": "01C", "role": "ROLE_AGENT", "parts": [{"text": "Which branch?"}]}`)
}

func TestEncodeMessage_NullExtensionWithASender(t *testing.T) {
	got, err := EncodeMessage(&statedb.MessageRow{ID: "01M", Role: statedb.MessageRoleUser, FromSession: "e5f6a7b8-1789960000", ContextID: "01C", Text: "x", ExtJSON: []byte(`null`)})
	if err != nil {
		t.Fatalf("EncodeMessage: %v", err)
	}
	requireJSON(t, got, `{"messageId": "01M", "contextId": "01C", "role": "ROLE_USER", "parts": [{"text": "x"}],
		"metadata": {"agent-deck": {"fromSession": "e5f6a7b8-1789960000"}}}`)
}

func TestEncodeTask_KeepsTheStoredMilliseconds(t *testing.T) {
	v := inputRequiredTask()
	v.Task.UpdatedAt = t0.Add(250 * time.Millisecond)
	got, err := EncodeTask(v, t0)
	if err != nil {
		t.Fatalf("EncodeTask: %v", err)
	}
	if got.Status.Timestamp != "2026-12-01T10:15:00.25Z" {
		t.Fatalf("status.timestamp = %q; want the milliseconds kept", got.Status.Timestamp)
	}
}

func TestEncodeMessage_RefusesWhatA2ACannotCarry(t *testing.T) {
	for name, m := range map[string]*statedb.MessageRow{
		"role":     {ID: "01M", Role: "system", Text: "x"},
		"ext-json": {ID: "01M", Role: statedb.MessageRoleUser, Text: "x", ExtJSON: []byte(`[1]`)},
	} {
		if got, err := EncodeMessage(m); err == nil {
			t.Fatalf("%s: EncodeMessage = %+v, nil; want an error", name, got)
		}
	}
}

func TestEncodeArtifact(t *testing.T) {
	got, err := EncodeArtifact(&statedb.TaskArtifactRow{
		ID: "01A", Name: "test-report",
		PartsJSON: []byte(`[{"text":"12 passed, 0 failed"},{"url":"file:///home/me/project/report.html","mediaType":"text/html"}]`),
	})
	if err != nil {
		t.Fatalf("EncodeArtifact: %v", err)
	}
	requireJSON(t, got, `{"artifactId": "01A", "name": "test-report", "parts": [
		{"text": "12 passed, 0 failed"},
		{"url": "file:///home/me/project/report.html", "mediaType": "text/html"}
	]}`)
	if _, err := EncodeArtifact(&statedb.TaskArtifactRow{ID: "01B", PartsJSON: []byte(`{"text":"x"}`)}); err == nil {
		t.Fatal("EncodeArtifact accepted parts that are not a JSON array")
	}
}

func inputRequiredTask() TaskView {
	return TaskView{
		Task: statedb.TaskRow{
			ID: "01T", ContextID: "01C", State: "input_required", StateSeq: 2,
			AgentSession: "a1b2c3d4-1789969623", ClientSession: "e5f6a7b8-1789960000",
			ETA: eta, CreatedAt: t0.Add(-time.Hour), UpdatedAt: t0,
		},
		Question: &statedb.MessageRow{ID: "01Q", Role: statedb.MessageRoleAgent, TaskID: "01T", ContextID: "01C", Text: "Which branch?"},
		PushTargets: []PushTargetView{{
			Target:     statedb.PushTargetRow{ID: "01P", TaskID: "01T"},
			Deliveries: []statedb.PushDeliveryRow{{ID: "01D", PushTargetID: "01P", StateSeq: 2, TaskState: "input_required", Status: statedb.DeliveryPending, Attempts: 2}},
		}},
	}
}

func TestEncodeTask_MatchesTheContract(t *testing.T) {
	got, err := EncodeTask(inputRequiredTask(), t0)
	if err != nil {
		t.Fatalf("EncodeTask: %v", err)
	}
	requireJSON(t, got, `{
		"id": "01T", "contextId": "01C",
		"status": {
			"state": "TASK_STATE_INPUT_REQUIRED",
			"message": {"messageId": "01Q", "contextId": "01C", "taskId": "01T", "role": "ROLE_AGENT", "parts": [{"text": "Which branch?"}]},
			"timestamp": "2026-12-01T10:15:00Z"
		},
		"artifacts": [], "history": [],
		"metadata": {"agent-deck": {
			"agentSession": "a1b2c3d4-1789969623", "clientSession": "e5f6a7b8-1789960000",
			"eta": "2026-12-01T11:00:00Z", "overdue": false, "reason": "",
			"pushTargets": [{"id": "01P", "deliveries": [{"id": "01D", "state": "TASK_STATE_INPUT_REQUIRED", "status": "pending", "attempts": 2}]}]
		}}
	}`)
}

func TestEncodeTask_StatusMessageOnlyForInputRequired(t *testing.T) {
	v := inputRequiredTask()
	v.Task.State, v.Task.StateReason = "failed", "delivery failed: no socket"
	got, err := EncodeTask(v, t0)
	if err != nil {
		t.Fatalf("EncodeTask: %v", err)
	}
	if got.Status.Message != nil {
		t.Fatalf("status.message = %+v on a failed Task; want none", got.Status.Message)
	}
	if r := got.Metadata.AgentDeck.Reason; r != "delivery failed: no socket" {
		t.Fatalf("reason = %q", r)
	}
}

func TestEncodeTask_Overdue(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		eta         time.Time
		now         time.Time
		want        bool
	}{
		{"before-eta", "working", eta, eta.Add(-time.Minute), false},
		{"past-eta", "working", eta, eta.Add(time.Minute), true},
		{"past-eta-input-required", "input_required", eta, eta.Add(time.Minute), true},
		{"past-eta-terminal", "completed", eta, eta.Add(time.Minute), false},
		{"no-eta", "working", time.Time{}, eta.Add(time.Minute), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := inputRequiredTask()
			v.Task.State, v.Task.ETA = tc.state, tc.eta
			got, err := EncodeTask(v, tc.now)
			if err != nil {
				t.Fatalf("EncodeTask: %v", err)
			}
			if got.Metadata.AgentDeck.Overdue != tc.want {
				t.Fatalf("overdue = %v, want %v", got.Metadata.AgentDeck.Overdue, tc.want)
			}
		})
	}
}

func TestEncodeTask_NoETAOmitsIt(t *testing.T) {
	v := inputRequiredTask()
	v.Task.ETA, v.PushTargets = time.Time{}, nil
	got, err := EncodeTask(v, t0)
	if err != nil {
		t.Fatalf("EncodeTask: %v", err)
	}
	raw, _ := json.Marshal(got.Metadata)
	requireJSON(t, json.RawMessage(raw), `{"agent-deck": {
		"agentSession": "a1b2c3d4-1789969623", "clientSession": "e5f6a7b8-1789960000",
		"overdue": false, "reason": "", "pushTargets": []
	}}`)
}

func TestEncodeTask_HistoryAndArtifactsInOrder(t *testing.T) {
	v := inputRequiredTask()
	v.Task.State, v.Question = "completed", nil
	v.History = []statedb.MessageRow{
		{ID: "01M1", Role: statedb.MessageRoleUser, ContextID: "01C", Text: "start"},
		{ID: "01M2", Role: statedb.MessageRoleUser, TaskID: "01T", ContextID: "01C", Text: "more"},
	}
	v.Artifacts = []statedb.TaskArtifactRow{{ID: "01A", PartsJSON: []byte(`[{"text":"done"}]`)}}
	got, err := EncodeTask(v, t0)
	if err != nil {
		t.Fatalf("EncodeTask: %v", err)
	}
	if len(got.History) != 2 || got.History[0].MessageID != "01M1" || got.History[1].MessageID != "01M2" {
		t.Fatalf("history = %+v", got.History)
	}
	if len(got.Artifacts) != 1 || got.Artifacts[0].ArtifactID != "01A" {
		t.Fatalf("artifacts = %+v", got.Artifacts)
	}
}

func TestEncodeTask_RefusesAnUnknownState(t *testing.T) {
	v := inputRequiredTask()
	v.Task.State = "paused"
	if got, err := EncodeTask(v, t0); err == nil {
		t.Fatalf("EncodeTask = %+v, nil; want an error", got)
	}
	v = inputRequiredTask()
	v.PushTargets[0].Deliveries[0].TaskState = "paused"
	if got, err := EncodeTask(v, t0); err == nil {
		t.Fatalf("EncodeTask with an unknown delivery state = %+v, nil; want an error", got)
	}
}
