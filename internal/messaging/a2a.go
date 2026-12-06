package messaging

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/statedb"
)

// A2APart is one text Part of a Message; Artifact parts pass through as stored JSON.
type A2APart struct {
	Text string `json:"text"`
}

// A2AMessage is an A2A Message in its JSON form.
type A2AMessage struct {
	MessageID string                     `json:"messageId"`
	ContextID string                     `json:"contextId"`
	TaskID    string                     `json:"taskId,omitempty"`
	Role      string                     `json:"role"`
	Parts     []A2APart                  `json:"parts"`
	Metadata  map[string]json.RawMessage `json:"metadata,omitempty"`
}

// A2AArtifact is an A2A Artifact; Parts are the stored A2A Part objects.
type A2AArtifact struct {
	ArtifactID string          `json:"artifactId"`
	Name       string          `json:"name,omitempty"`
	Parts      json.RawMessage `json:"parts"`
}

// A2ATaskStatus is a Task's status; Message is set only for input_required.
type A2ATaskStatus struct {
	State     string      `json:"state"`
	Message   *A2AMessage `json:"message,omitempty"`
	Timestamp string      `json:"timestamp"`
}

// A2ADelivery is one push delivery of a Task state.
type A2ADelivery struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	Status   string `json:"status"`
	Attempts int    `json:"attempts"`
}

// A2APushTarget is one Push target with its deliveries.
type A2APushTarget struct {
	ID         string        `json:"id"`
	Deliveries []A2ADelivery `json:"deliveries"`
}

// A2ATaskExtension is the agent-deck state A2A has no field for.
type A2ATaskExtension struct {
	AgentSession  string          `json:"agentSession"`
	ClientSession string          `json:"clientSession"`
	ETA           string          `json:"eta,omitempty"`
	Overdue       bool            `json:"overdue"`
	Reason        string          `json:"reason"`
	PushTargets   []A2APushTarget `json:"pushTargets"`
}

// A2ATaskMetadata is a Task's metadata, keyed by the agent-deck extension.
type A2ATaskMetadata struct {
	AgentDeck A2ATaskExtension `json:"agent-deck"`
}

// A2ATask is an A2A Task in its JSON form.
type A2ATask struct {
	ID        string          `json:"id"`
	ContextID string          `json:"contextId"`
	Status    A2ATaskStatus   `json:"status"`
	Artifacts []A2AArtifact   `json:"artifacts"`
	History   []A2AMessage    `json:"history"`
	Metadata  A2ATaskMetadata `json:"metadata"`
}

// PushTargetView is a stored Push target with its deliveries.
type PushTargetView struct {
	Target     statedb.PushTargetRow
	Deliveries []statedb.PushDeliveryRow
}

// TaskView is what EncodeTask reads: the Task row, the question Message of
// input_required, its Artifacts, its history when asked for, and its Push targets.
type TaskView struct {
	Task        statedb.TaskRow
	Question    *statedb.MessageRow
	Artifacts   []statedb.TaskArtifactRow
	History     []statedb.MessageRow
	PushTargets []PushTargetView
}

var a2aStates = map[string]string{
	"submitted":      "TASK_STATE_SUBMITTED",
	"working":        "TASK_STATE_WORKING",
	"input_required": "TASK_STATE_INPUT_REQUIRED",
	"auth_required":  "TASK_STATE_AUTH_REQUIRED",
	"completed":      "TASK_STATE_COMPLETED",
	"failed":         "TASK_STATE_FAILED",
	"canceled":       "TASK_STATE_CANCELED",
	"rejected":       "TASK_STATE_REJECTED",
}

var a2aRoles = map[string]string{
	statedb.MessageRoleUser:  "ROLE_USER",
	statedb.MessageRoleAgent: "ROLE_AGENT",
}

// A2AState maps an agent-deck Task state to its A2A enum name.
func A2AState(state string) (string, error) {
	if name, ok := a2aStates[state]; ok {
		return name, nil
	}
	return "", fmt.Errorf("task state %q has no A2A name", state)
}

// a2aTime keeps the milliseconds the store holds and drops a zero fraction.
func a2aTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// EncodeMessage renders a stored Message as an A2A Message, refusing an
// extension that is not a JSON object.
func EncodeMessage(m *statedb.MessageRow) (A2AMessage, error) {
	role, ok := a2aRoles[m.Role]
	if !ok {
		return A2AMessage{}, fmt.Errorf("message %s has role %q, which has no A2A name", m.ID, m.Role)
	}
	ext := map[string]json.RawMessage{}
	if len(m.ExtJSON) > 0 {
		if err := json.Unmarshal(m.ExtJSON, &ext); err != nil {
			return A2AMessage{}, fmt.Errorf("decoding the extension of message %s: %w", m.ID, err)
		}
		if ext == nil {
			ext = map[string]json.RawMessage{}
		}
	}
	if m.FromSession != "" {
		from, err := json.Marshal(m.FromSession)
		if err != nil {
			return A2AMessage{}, fmt.Errorf("encoding the sender of message %s: %w", m.ID, err)
		}
		ext["fromSession"] = from
	}
	out := A2AMessage{
		MessageID: m.ID,
		ContextID: m.ContextID,
		TaskID:    m.TaskID,
		Role:      role,
		Parts:     []A2APart{{Text: m.Text}},
	}
	if len(ext) > 0 {
		raw, err := json.Marshal(ext)
		if err != nil {
			return A2AMessage{}, fmt.Errorf("encoding the extension of message %s: %w", m.ID, err)
		}
		out.Metadata = map[string]json.RawMessage{"agent-deck": raw}
	}
	return out, nil
}

// EncodeArtifact renders a stored Artifact as an A2A Artifact, refusing parts
// that are not a JSON array.
func EncodeArtifact(a *statedb.TaskArtifactRow) (A2AArtifact, error) {
	var parts []json.RawMessage
	if err := json.Unmarshal(a.PartsJSON, &parts); err != nil {
		return A2AArtifact{}, fmt.Errorf("decoding the parts of artifact %s: %w", a.ID, err)
	}
	return A2AArtifact{ArtifactID: a.ID, Name: a.Name, Parts: a.PartsJSON}, nil
}

// EncodeTask renders v as an A2A Task; now decides the overdue flag.
func EncodeTask(v TaskView, now time.Time) (A2ATask, error) {
	t := v.Task
	state, err := A2AState(t.State)
	if err != nil {
		return A2ATask{}, fmt.Errorf("encoding task %s: %w", t.ID, err)
	}
	out := A2ATask{
		ID:        t.ID,
		ContextID: t.ContextID,
		Status:    A2ATaskStatus{State: state, Timestamp: a2aTime(t.UpdatedAt)},
		Artifacts: make([]A2AArtifact, 0, len(v.Artifacts)),
		History:   make([]A2AMessage, 0, len(v.History)),
		Metadata: A2ATaskMetadata{AgentDeck: A2ATaskExtension{
			AgentSession:  t.AgentSession,
			ClientSession: t.ClientSession,
			Overdue:       !t.ETA.IsZero() && now.After(t.ETA) && !statedb.IsTerminalTaskState(t.State),
			Reason:        t.StateReason,
			PushTargets:   make([]A2APushTarget, 0, len(v.PushTargets)),
		}},
	}
	if !t.ETA.IsZero() {
		out.Metadata.AgentDeck.ETA = a2aTime(t.ETA)
	}
	if t.State == "input_required" && v.Question != nil {
		q, err := EncodeMessage(v.Question)
		if err != nil {
			return A2ATask{}, fmt.Errorf("encoding the question of task %s: %w", t.ID, err)
		}
		out.Status.Message = &q
	}
	for i := range v.Artifacts {
		a, err := EncodeArtifact(&v.Artifacts[i])
		if err != nil {
			return A2ATask{}, fmt.Errorf("encoding task %s: %w", t.ID, err)
		}
		out.Artifacts = append(out.Artifacts, a)
	}
	for i := range v.History {
		m, err := EncodeMessage(&v.History[i])
		if err != nil {
			return A2ATask{}, fmt.Errorf("encoding the history of task %s: %w", t.ID, err)
		}
		out.History = append(out.History, m)
	}
	for _, p := range v.PushTargets {
		target := A2APushTarget{ID: p.Target.ID, Deliveries: make([]A2ADelivery, 0, len(p.Deliveries))}
		for _, d := range p.Deliveries {
			ds, err := A2AState(d.TaskState)
			if err != nil {
				return A2ATask{}, fmt.Errorf("encoding push delivery %s of task %s: %w", d.ID, t.ID, err)
			}
			target.Deliveries = append(target.Deliveries, A2ADelivery{ID: d.ID, State: ds, Status: d.Status, Attempts: d.Attempts})
		}
		out.Metadata.AgentDeck.PushTargets = append(out.Metadata.AgentDeck.PushTargets, target)
	}
	return out, nil
}
