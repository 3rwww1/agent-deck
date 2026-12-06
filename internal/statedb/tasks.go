package statedb

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const tasksSchema = `
	CREATE TABLE IF NOT EXISTS tasks (
		id                    TEXT PRIMARY KEY,
		context_id            TEXT NOT NULL DEFAULT '',
		state                 TEXT NOT NULL,
		state_seq             INTEGER NOT NULL DEFAULT 0,
		state_reason          TEXT NOT NULL DEFAULT '',
		created_by_message_id TEXT NOT NULL DEFAULT '',
		agent_session         TEXT NOT NULL,
		client_session        TEXT NOT NULL DEFAULT '',
		eta                   INTEGER,
		eta_notified_at       INTEGER,
		created_at            INTEGER NOT NULL,
		updated_at            INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_tasks_agent_state ON tasks(agent_session, state);
	CREATE INDEX IF NOT EXISTS idx_tasks_client      ON tasks(client_session);
	CREATE INDEX IF NOT EXISTS idx_tasks_eta_due     ON tasks(eta) WHERE eta IS NOT NULL AND eta_notified_at IS NULL;
`

const taskArtifactsSchema = `
	CREATE TABLE IF NOT EXISTS task_artifacts (
		id           TEXT PRIMARY KEY,
		task_id      TEXT NOT NULL,
		name         TEXT NOT NULL DEFAULT '',
		parts_json   TEXT NOT NULL,
		inline_bytes INTEGER NOT NULL DEFAULT 0,
		created_at   INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_task_artifacts_task ON task_artifacts(task_id, id);
`

const taskNotificationsSchema = `
	CREATE TABLE IF NOT EXISTS task_notifications (
		task_id           TEXT NOT NULL,
		recipient_session TEXT NOT NULL,
		state_seq         INTEGER NOT NULL,
		message_id        TEXT NOT NULL DEFAULT '',
		task_state        TEXT NOT NULL,
		status            TEXT NOT NULL,
		attempts          INTEGER NOT NULL DEFAULT 0,
		next_attempt_at   INTEGER,
		created_at        INTEGER NOT NULL,
		PRIMARY KEY (task_id, recipient_session, state_seq)
	);
	CREATE INDEX IF NOT EXISTS idx_task_notifications_recipient ON task_notifications(recipient_session, status);
	CREATE INDEX IF NOT EXISTS idx_task_notifications_due       ON task_notifications(status, next_attempt_at);
`

// Notification statuses: pending until a push or a catch-up list reaches the
// client session, then delivered, or abandoned once no push or list may carry it.
const (
	NotificationPending   = "pending"
	NotificationDelivered = "delivered"
	NotificationAbandoned = "abandoned"
)

func migrateTasks(e execer) error {
	for _, step := range []struct{ name, schema string }{
		{"tasks", tasksSchema},
		{"task_artifacts", taskArtifactsSchema},
		{"task_notifications", taskNotificationsSchema},
	} {
		if _, err := e.Exec(step.schema); err != nil {
			return fmt.Errorf("statedb: create %s: %w", step.name, err)
		}
	}
	return nil
}

// TaskRow is one stored task. StateSeq counts its state changes; ETA and
// ETANotifiedAt are zero when unset.
type TaskRow struct {
	ID                 string
	ContextID          string
	State              string
	StateSeq           int64
	StateReason        string
	CreatedByMessageID string
	AgentSession       string
	ClientSession      string
	ETA                time.Time
	ETANotifiedAt      time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// InsertTask stores t. A repeated insert of the same id is a no-op.
func (s *StateDB) InsertTask(t *TaskRow) error {
	return withBusyRetry(func() error { return insertTask(s.db, t) })
}

func insertTask(e execer, t *TaskRow) error {
	_, err := e.Exec(`
		INSERT OR IGNORE INTO tasks
			(id, context_id, state, state_seq, state_reason, created_by_message_id, agent_session, client_session, eta, eta_notified_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, t.ID, t.ContextID, t.State, t.StateSeq, t.StateReason, t.CreatedByMessageID, t.AgentSession, t.ClientSession,
		nullableMillis(t.ETA), nullableMillis(t.ETANotifiedAt), t.CreatedAt.UnixMilli(), t.UpdatedAt.UnixMilli())
	if err != nil {
		return fmt.Errorf("statedb: insert task %s: %w", t.ID, err)
	}
	return nil
}

// DeliveryLease is how long a new notification or push delivery waits
// before a retry pass may take it, so the first attempt stays with the
// command that changed the state.
const DeliveryLease = 30 * time.Second

// MaxTaskInlineBytes caps the summed inline size of one task's artifacts.
const MaxTaskInlineBytes = 64 << 10

// ArtifactsTooLargeError refuses a transition whose artifacts would bring
// the task's inline bytes past Limit; nothing of the transition is written.
type ArtifactsTooLargeError struct {
	TaskID      string
	InlineBytes int
	Limit       int
}

func (e *ArtifactsTooLargeError) Error() string {
	return fmt.Sprintf("statedb: artifacts of task %s reach %d inline bytes, past the %d limit", e.TaskID, e.InlineBytes, e.Limit)
}

// IsTerminalTaskState reports whether no move leaves state.
func IsTerminalTaskState(state string) bool {
	switch state {
	case "completed", "failed", "canceled", "rejected":
		return true
	}
	return false
}

// TaskNotice is one notification a state change owes Recipient, with the
// notification message every retry resends.
type TaskNotice struct {
	Recipient string
	Message   MessageRow
}

// TaskTransition is one state change and the rows it owes. Push gives every
// push target of the task a delivery row, with ids from NewID. Artifacts and
// HistoryMessage are written only when the change is applied.
type TaskTransition struct {
	TaskID         string
	SeenSeq        int64
	State          string
	Reason         string
	At             time.Time
	Notices        []TaskNotice
	Push           bool
	NewID          func() string
	Artifacts      []TaskArtifactRow
	HistoryMessage *MessageRow
}

// ApplyTaskTransition sets the task's state and reason only while its
// state_seq is still tr.SeenSeq, and writes the notifications, their
// messages, the push deliveries, the artifacts and the history message in
// the same transaction. A terminal move also settles a pending ETA notice.
// It returns the new state_seq. Of two writers that read the same seq, one
// gets true; a missing task also gets false, and a false writes nothing.
// Artifacts past MaxTaskInlineBytes return *ArtifactsTooLargeError and write
// nothing either. Which moves are allowed is the caller's rule, not the store's.
func (s *StateDB) ApplyTaskTransition(tr *TaskTransition) (int64, bool, error) {
	var seq int64
	var applied bool
	err := withBusyRetry(func() error {
		var err error
		seq, applied, err = s.applyTaskTransition(tr)
		return err
	})
	var tooLarge *ArtifactsTooLargeError
	if errors.As(err, &tooLarge) {
		return 0, false, err
	}
	if err != nil {
		return 0, false, fmt.Errorf("statedb: apply transition of task %s to %s: %w", tr.TaskID, tr.State, err)
	}
	return seq, applied, nil
}

func (s *StateDB) applyTaskTransition(tr *TaskTransition) (int64, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var seq int64
	err = tx.QueryRow(`
		UPDATE tasks SET state = ?, state_reason = ?, state_seq = state_seq + 1, updated_at = ?,
			eta_notified_at = CASE WHEN ? AND eta_notified_at IS NULL THEN ? ELSE eta_notified_at END
		WHERE id = ? AND state_seq = ? RETURNING state_seq
	`, tr.State, tr.Reason, tr.At.UnixMilli(), IsTerminalTaskState(tr.State), tr.At.UnixMilli(), tr.TaskID, tr.SeenSeq).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if len(tr.Artifacts) > 0 {
		var inline int
		if err := tx.QueryRow(`SELECT COALESCE(SUM(inline_bytes), 0) FROM task_artifacts WHERE task_id = ?`, tr.TaskID).Scan(&inline); err != nil {
			return 0, false, err
		}
		for i := range tr.Artifacts {
			inline += tr.Artifacts[i].InlineBytes
		}
		if inline > MaxTaskInlineBytes {
			return 0, false, &ArtifactsTooLargeError{TaskID: tr.TaskID, InlineBytes: inline, Limit: MaxTaskInlineBytes}
		}
		for i := range tr.Artifacts {
			if err := insertTaskArtifact(tx, &tr.Artifacts[i]); err != nil {
				return 0, false, err
			}
		}
	}
	if tr.HistoryMessage != nil {
		if err := checkMessageRole(tr.HistoryMessage); err != nil {
			return 0, false, err
		}
		if err := insertMessage(tx, tr.HistoryMessage); err != nil {
			return 0, false, err
		}
	}
	lease := tr.At.Add(DeliveryLease)
	notified := map[string]bool{}
	for i := range tr.Notices {
		n := &tr.Notices[i]
		present, err := recipientPresent(tx, n.Recipient)
		if err != nil {
			return 0, false, err
		}
		if !present {
			continue
		}
		// One row per (task, recipient, seq), so a self-session cancel keeps the first notice only.
		if notified[n.Recipient] {
			continue
		}
		notified[n.Recipient] = true
		if err := insertMessage(tx, &n.Message); err != nil {
			return 0, false, err
		}
		if err := insertTaskNotification(tx, &TaskNotificationRow{
			TaskID: tr.TaskID, RecipientSession: n.Recipient, StateSeq: seq, MessageID: n.Message.ID,
			TaskState: tr.State, Status: NotificationPending, NextAttemptAt: lease, CreatedAt: tr.At,
		}); err != nil {
			return 0, false, err
		}
	}
	if tr.Push {
		targets, err := listPushTargetIDs(tx, tr.TaskID)
		if err != nil {
			return 0, false, err
		}
		for _, target := range targets {
			if _, err := insertPushDelivery(tx, &PushDeliveryRow{
				ID: tr.NewID(), PushTargetID: target, StateSeq: seq, TaskState: tr.State,
				Status: DeliveryPending, FirstAttemptAt: tr.At, NextAttemptAt: lease,
			}); err != nil {
				return 0, false, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return seq, true, nil
}

// recipientPresent keeps a session whose delete can still be undone, so an undo loses no notice.
func recipientPresent(tx *sql.Tx, id string) (bool, error) {
	var present bool
	err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM instances WHERE id = ?) OR EXISTS (SELECT 1 FROM metadata WHERE key = ?)`,
		id, PendingDeleteSweepMetaPrefix+id).Scan(&present)
	return present, err
}

// GetTask returns the task id, or an error wrapping sql.ErrNoRows.
func (s *StateDB) GetTask(id string) (*TaskRow, error) {
	var t TaskRow
	var eta, notified sql.NullInt64
	var created, updated int64
	err := s.db.QueryRow(`
		SELECT id, context_id, state, state_seq, state_reason, created_by_message_id, agent_session, client_session, eta, eta_notified_at, created_at, updated_at
		FROM tasks WHERE id = ?
	`, id).Scan(&t.ID, &t.ContextID, &t.State, &t.StateSeq, &t.StateReason, &t.CreatedByMessageID, &t.AgentSession, &t.ClientSession,
		&eta, &notified, &created, &updated)
	if err != nil {
		return nil, fmt.Errorf("statedb: read task %s: %w", id, err)
	}
	t.ETA, t.ETANotifiedAt = timeFromNullMillis(eta), timeFromNullMillis(notified)
	t.CreatedAt, t.UpdatedAt = time.UnixMilli(created), time.UnixMilli(updated)
	return &t, nil
}

// TaskArtifactRow is one artifact of a task. InlineBytes is the UTF-8 size
// of its text and data parts.
type TaskArtifactRow struct {
	ID          string
	TaskID      string
	Name        string
	PartsJSON   []byte
	InlineBytes int
	CreatedAt   time.Time
}

// Artifacts enter only through ApplyTaskTransition, which owns the inline cap.
func insertTaskArtifact(e execer, a *TaskArtifactRow) error {
	_, err := e.Exec(`
		INSERT OR IGNORE INTO task_artifacts (id, task_id, name, parts_json, inline_bytes, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, a.ID, a.TaskID, a.Name, string(a.PartsJSON), a.InlineBytes, a.CreatedAt.UnixMilli())
	if err != nil {
		return fmt.Errorf("statedb: insert artifact %s: %w", a.ID, err)
	}
	return nil
}

// ListTaskArtifacts returns the artifacts of taskID, oldest first.
func (s *StateDB) ListTaskArtifacts(taskID string) ([]TaskArtifactRow, error) {
	rows, err := s.db.Query(`
		SELECT id, task_id, name, parts_json, inline_bytes, created_at
		FROM task_artifacts WHERE task_id = ? ORDER BY id
	`, taskID)
	if err != nil {
		return nil, fmt.Errorf("statedb: list artifacts of task %s: %w", taskID, err)
	}
	defer rows.Close()
	var out []TaskArtifactRow
	for rows.Next() {
		var a TaskArtifactRow
		var parts string
		var created int64
		if err := rows.Scan(&a.ID, &a.TaskID, &a.Name, &parts, &a.InlineBytes, &created); err != nil {
			return nil, fmt.Errorf("statedb: scan artifact of task %s: %w", taskID, err)
		}
		a.PartsJSON, a.CreatedAt = []byte(parts), time.UnixMilli(created)
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("statedb: list artifacts of task %s: %w", taskID, err)
	}
	return out, nil
}

// TaskInlineBytes returns the summed inline size of taskID's artifacts.
func (s *StateDB) TaskInlineBytes(taskID string) (int, error) {
	var n int
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(inline_bytes), 0) FROM task_artifacts WHERE task_id = ?`, taskID).Scan(&n); err != nil {
		return 0, fmt.Errorf("statedb: sum artifact bytes of task %s: %w", taskID, err)
	}
	return n, nil
}

// TaskNotificationRow is one state change a client session must hear about.
// MessageID is the notification message every retry resends, TaskState the
// state that change reached; NextAttemptAt is zero when no retry is scheduled.
type TaskNotificationRow struct {
	TaskID           string
	RecipientSession string
	StateSeq         int64
	MessageID        string
	TaskState        string
	Status           string
	Attempts         int
	NextAttemptAt    time.Time
	CreatedAt        time.Time
}

// InsertTaskNotification holds n. The key is (task, recipient, state_seq),
// so a repeated insert, a delivered row included, changes nothing.
func (s *StateDB) InsertTaskNotification(n *TaskNotificationRow) error {
	return withBusyRetry(func() error { return insertTaskNotification(s.db, n) })
}

func insertTaskNotification(e execer, n *TaskNotificationRow) error {
	_, err := e.Exec(`
		INSERT OR IGNORE INTO task_notifications (task_id, recipient_session, state_seq, message_id, task_state, status, attempts, next_attempt_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, n.TaskID, n.RecipientSession, n.StateSeq, n.MessageID, n.TaskState, n.Status, n.Attempts, nullableMillis(n.NextAttemptAt), n.CreatedAt.UnixMilli())
	if err != nil {
		return fmt.Errorf("statedb: insert notification of task %s for %s: %w", n.TaskID, n.RecipientSession, err)
	}
	return nil
}

const taskNotificationColumns = `task_id, recipient_session, state_seq, message_id, task_state, status, attempts, next_attempt_at, created_at`

// ListPendingTaskNotifications returns the notifications held for recipient,
// oldest first.
func (s *StateDB) ListPendingTaskNotifications(recipient string) ([]TaskNotificationRow, error) {
	out, err := s.queryTaskNotifications(`
		SELECT `+taskNotificationColumns+`
		FROM task_notifications WHERE recipient_session = ? AND status = ?
		ORDER BY created_at, task_id, state_seq
	`, recipient, NotificationPending)
	if err != nil {
		return nil, fmt.Errorf("statedb: list pending notifications for %s: %w", recipient, err)
	}
	return out, nil
}

// ListPendingTaskNotificationsForTask returns the pending notifications of
// one state change of taskID, whatever their next attempt, so the command
// that made the change can make the first attempt inside the lease.
func (s *StateDB) ListPendingTaskNotificationsForTask(taskID string, stateSeq int64) ([]TaskNotificationRow, error) {
	out, err := s.queryTaskNotifications(`
		SELECT `+taskNotificationColumns+`
		FROM task_notifications WHERE task_id = ? AND state_seq = ? AND status = ?
		ORDER BY created_at, recipient_session
	`, taskID, stateSeq, NotificationPending)
	if err != nil {
		return nil, fmt.Errorf("statedb: list pending notifications of task %s at seq %d: %w", taskID, stateSeq, err)
	}
	return out, nil
}

// ListDueTaskNotifications returns the pending notifications whose next
// attempt is at or before now, soonest first.
func (s *StateDB) ListDueTaskNotifications(now time.Time) ([]TaskNotificationRow, error) {
	out, err := s.queryTaskNotifications(`
		SELECT `+taskNotificationColumns+`
		FROM task_notifications WHERE status = ? AND next_attempt_at IS NOT NULL AND next_attempt_at <= ?
		ORDER BY next_attempt_at, task_id, recipient_session, state_seq
	`, NotificationPending, now.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("statedb: list due notifications: %w", err)
	}
	return out, nil
}

func (s *StateDB) queryTaskNotifications(query string, args ...any) ([]TaskNotificationRow, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskNotificationRow
	for rows.Next() {
		var n TaskNotificationRow
		var next sql.NullInt64
		var created int64
		if err := rows.Scan(&n.TaskID, &n.RecipientSession, &n.StateSeq, &n.MessageID, &n.TaskState, &n.Status, &n.Attempts, &next, &created); err != nil {
			return nil, fmt.Errorf("scan notification: %w", err)
		}
		n.NextAttemptAt, n.CreatedAt = timeFromNullMillis(next), time.UnixMilli(created)
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ClaimTaskNotification takes the next push of a notification before it
// runs: it counts the attempt and moves next_attempt_at to next, the lease,
// only while the row is pending with seenAttempts attempts. Of two callers
// that read the same row, one gets true.
func (s *StateDB) ClaimTaskNotification(taskID, recipient string, stateSeq int64, seenAttempts int, next time.Time) (bool, error) {
	ok, err := s.execAffected(`
		UPDATE task_notifications SET attempts = attempts + 1, next_attempt_at = ?
		WHERE task_id = ? AND recipient_session = ? AND state_seq = ? AND status = ? AND attempts = ?
	`, nullableMillis(next), taskID, recipient, stateSeq, NotificationPending, seenAttempts)
	if err != nil {
		return false, fmt.Errorf("statedb: claim notification of task %s for %s: %w", taskID, recipient, err)
	}
	return ok, nil
}

// PendingDeleteSweepMetaPrefix keys the metadata row of a delete that can still be undone.
const PendingDeleteSweepMetaPrefix = "pending_delete_sweep:"

// MarkTaskNotificationDelivered closes a pending notification once its push is accepted.
func (s *StateDB) MarkTaskNotificationDelivered(taskID, recipient string, stateSeq int64) error {
	if _, err := s.execAffected(`
		UPDATE task_notifications SET status = ?
		WHERE task_id = ? AND recipient_session = ? AND state_seq = ? AND status = ?
	`, NotificationDelivered, taskID, recipient, stateSeq, NotificationPending); err != nil {
		return fmt.Errorf("statedb: mark notification of task %s for %s delivered: %w", taskID, recipient, err)
	}
	return nil
}

// RecordTaskNotificationResult stores the outcome of the attempt that
// ClaimTaskNotification counted as seenAttempts, while the row is still
// pending. A zero next parks the row: no due list returns it again.
func (s *StateDB) RecordTaskNotificationResult(taskID, recipient string, stateSeq int64, seenAttempts int, status string, next time.Time) (bool, error) {
	ok, err := s.execAffected(`
		UPDATE task_notifications SET status = ?, next_attempt_at = ?
		WHERE task_id = ? AND recipient_session = ? AND state_seq = ? AND status = ? AND attempts = ?
	`, status, nullableMillis(next), taskID, recipient, stateSeq, NotificationPending, seenAttempts)
	if err != nil {
		return false, fmt.Errorf("statedb: record result of notification of task %s for %s: %w", taskID, recipient, err)
	}
	return ok, nil
}
