package messaging

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/comms"
	"github.com/asheshgoplani/agent-deck/internal/statedb"
)

// TransitionOpts tunes one move. Question is the Agent's question of an
// input_required move. ExpectSeq, when set, applies the move only on that seq.
type TransitionOpts struct {
	Reason    string
	Question  string
	Artifacts []statedb.TaskArtifactRow
	ExpectSeq *int64
	Now       func() time.Time
	NewID     func() string
}

// TransitionResult is the Task after the move and the seq the move wrote.
// Applied is false when nothing was written.
type TransitionResult struct {
	Task    *statedb.TaskRow
	Seq     int64
	Applied bool
}

// maxTransitionRetries is how many times a move that lost the compare-and-set is tried again.
const maxTransitionRetries = 5

// afterTaskRead runs after every read of the Task, so a test can change it in between.
var afterTaskRead func(taskID string)

var allowedMoves = map[string]map[string]bool{
	"submitted":      {"working": true, "input_required": true, "completed": true, "failed": true, "canceled": true},
	"working":        {"input_required": true, "completed": true, "failed": true, "canceled": true},
	"input_required": {"working": true, "completed": true, "failed": true, "canceled": true},
}

// notifies reports whether reaching state tells the Client session and runs Push targets.
func notifies(state string) bool {
	return statedb.IsTerminalTaskState(state) || state == "input_required" || state == "auth_required"
}

func (o TransitionOpts) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o TransitionOpts) newID(now time.Time) func() string {
	if o.NewID != nil {
		return o.NewID
	}
	return func() string { return comms.NewID(now) }
}

func readTask(db *statedb.StateDB, taskID string) (*statedb.TaskRow, error) {
	t, err := db.GetTask(taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errorf(CodeNotFound, "task %s not found", taskID)
	}
	if err != nil {
		return nil, fmt.Errorf("reading task %s: %w", taskID, err)
	}
	if afterTaskRead != nil {
		afterTaskRead(taskID)
	}
	return t, nil
}

// Transition moves taskID to state to; every Task state change goes through it.
func Transition(db *statedb.StateDB, taskID, to string, opts TransitionOpts) (*TransitionResult, error) {
	now := opts.now()
	newID := opts.newID(now)
	for attempt := 0; ; attempt++ {
		cur, err := readTask(db, taskID)
		if err != nil {
			return nil, err
		}
		if opts.ExpectSeq != nil && cur.StateSeq != *opts.ExpectSeq {
			return &TransitionResult{Task: cur, Seq: cur.StateSeq}, nil
		}
		if statedb.IsTerminalTaskState(cur.State) {
			return nil, errorf(CodeTaskTerminal, "task %s is already %s", taskID, cur.State)
		}
		if cur.State == "working" && to == "working" {
			return &TransitionResult{Task: cur, Seq: cur.StateSeq}, nil
		}
		if !allowedMoves[cur.State][to] {
			return nil, errorf(CodeInvalidInput, "task %s cannot move from %s to %s", taskID, cur.State, to)
		}
		tr, err := buildTransition(cur, to, opts, now, newID)
		if err != nil {
			return nil, err
		}
		seq, applied, err := db.ApplyTaskTransition(tr)
		if err != nil {
			return nil, err
		}
		if applied {
			after, err := db.GetTask(taskID)
			if err != nil {
				return nil, fmt.Errorf("reading task %s after its move to %s: %w", taskID, to, err)
			}
			return &TransitionResult{Task: after, Seq: seq, Applied: true}, nil
		}
		if opts.ExpectSeq != nil {
			after, err := db.GetTask(taskID)
			if err != nil {
				return nil, fmt.Errorf("reading task %s after a lost move to %s: %w", taskID, to, err)
			}
			return &TransitionResult{Task: after, Seq: after.StateSeq}, nil
		}
		if attempt == maxTransitionRetries {
			return nil, &TransitionContendedError{TaskID: taskID}
		}
	}
}

func buildTransition(cur *statedb.TaskRow, to string, opts TransitionOpts, now time.Time, newID func() string) (*statedb.TaskTransition, error) {
	tr := &statedb.TaskTransition{
		TaskID:    cur.ID,
		SeenSeq:   cur.StateSeq,
		State:     to,
		Reason:    opts.Reason,
		At:        now,
		Push:      notifies(to),
		NewID:     newID,
		Artifacts: opts.Artifacts,
	}
	if to == "input_required" && opts.Question != "" {
		tr.HistoryMessage = &statedb.MessageRow{
			ID: newID(), Kind: statedb.MessageKindMessage, Role: statedb.MessageRoleAgent,
			ToSession: cur.ClientSession, TaskID: cur.ID, ContextID: cur.ContextID, Text: opts.Question,
			CreatedAt: now, UpdatedAt: now,
		}
	}
	// The Agent notice goes first: on a self-session cancel the store keeps only the first.
	if to == "canceled" && cur.AgentSession != "" {
		n, err := notice(cur, cur.AgentSession, cancelNoticeForAgent(cur.ID), now, newID)
		if err != nil {
			return nil, err
		}
		tr.Notices = append(tr.Notices, n)
	}
	if notifies(to) && cur.ClientSession != "" {
		n, err := notice(cur, cur.ClientSession, stateNoticeForClient(cur.ID, to, opts.Reason), now, newID)
		if err != nil {
			return nil, err
		}
		tr.Notices = append(tr.Notices, n)
	}
	return tr, nil
}

func notice(t *statedb.TaskRow, recipient, text string, now time.Time, newID func() string) (statedb.TaskNotice, error) {
	ext, err := json.Marshal(map[string]string{"aboutTask": t.ID})
	if err != nil {
		return statedb.TaskNotice{}, fmt.Errorf("encoding the notice of task %s: %w", t.ID, err)
	}
	return statedb.TaskNotice{Recipient: recipient, Message: statedb.MessageRow{
		ID: newID(), Kind: statedb.MessageKindNotification, Role: statedb.MessageRoleUser,
		ToSession: recipient, ContextID: t.ContextID, Text: text, ExtJSON: ext,
		CreatedAt: now, UpdatedAt: now,
	}}, nil
}

// cancelNoticeForAgent is the text that tells an Agent session its Task was canceled.
func cancelNoticeForAgent(taskID string) string {
	return fmt.Sprintf("agent-deck: task %s was canceled, stop working on it (agent-deck task get %s)", taskID, taskID)
}

func stateNoticeForClient(taskID, state, reason string) string {
	text := fmt.Sprintf("agent-deck: task %s is now %s", taskID, state)
	if reason != "" {
		text += ": " + reason
	}
	return text + fmt.Sprintf(" (agent-deck task get %s)", taskID)
}

// ArtifactSpec is one Artifact flag of `task complete`, in the order given.
type ArtifactSpec struct {
	Kind  string
	Value string
}

// Artifact flag kinds.
const (
	ArtifactFile = "file"
	ArtifactLink = "link"
	ArtifactText = "text"
)

// BuildArtifacts turns the Artifact flags into one Artifact each.
func BuildArtifacts(taskID string, specs []ArtifactSpec, at time.Time, newID func() string) ([]statedb.TaskArtifactRow, error) {
	out := make([]statedb.TaskArtifactRow, 0, len(specs))
	for _, spec := range specs {
		name, part, inline, err := artifactPart(spec)
		if err != nil {
			return nil, err
		}
		parts, err := json.Marshal([]map[string]string{part})
		if err != nil {
			return nil, fmt.Errorf("encoding a %s artifact of task %s: %w", spec.Kind, taskID, err)
		}
		out = append(out, statedb.TaskArtifactRow{
			ID: newID(), TaskID: taskID, Name: name, PartsJSON: parts, InlineBytes: inline, CreatedAt: at,
		})
	}
	return out, nil
}

func artifactPart(spec ArtifactSpec) (name string, part map[string]string, inline int, err error) {
	switch spec.Kind {
	case ArtifactFile:
		if spec.Value == "" {
			return "", nil, 0, errorf(CodeInvalidInput, "--artifact-file needs a path")
		}
		abs, err := filepath.Abs(spec.Value)
		if err != nil {
			return "", nil, 0, errorf(CodeInvalidInput, "resolving --artifact-file %s: %v", spec.Value, err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return "", nil, 0, errorf(CodeInvalidInput, "--artifact-file %s: %v", spec.Value, err)
		}
		if !info.Mode().IsRegular() {
			return "", nil, 0, errorf(CodeInvalidInput, "--artifact-file %s is not a regular file", spec.Value)
		}
		u := url.URL{Scheme: "file", Path: abs}
		return filepath.Base(abs), map[string]string{"url": u.String()}, 0, nil
	case ArtifactLink:
		u, err := url.Parse(spec.Value)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return "", nil, 0, errorf(CodeInvalidInput, "--artifact-link %s is not an https URL", spec.Value)
		}
		name := u.Host
		if p := path.Clean(u.Path); u.Path != "" && p != "/" {
			name = path.Base(p)
		}
		return name, map[string]string{"url": u.String()}, 0, nil
	case ArtifactText:
		if spec.Value == "" {
			return "", nil, 0, errorf(CodeInvalidInput, "--artifact-text needs text")
		}
		return "", map[string]string{"text": spec.Value}, len(spec.Value), nil
	}
	return "", nil, 0, errorf(CodeInvalidInput, "unknown artifact kind %q", spec.Kind)
}
