package statedb

import (
	"database/sql"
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
// client session, then delivered.
const (
	NotificationPending   = "pending"
	NotificationDelivered = "delivered"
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
	err := withBusyRetry(func() error {
		_, err := s.db.Exec(`
			INSERT OR IGNORE INTO tasks
				(id, context_id, state, state_seq, state_reason, created_by_message_id, agent_session, client_session, eta, eta_notified_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, t.ID, t.ContextID, t.State, t.StateSeq, t.StateReason, t.CreatedByMessageID, t.AgentSession, t.ClientSession,
			nullableMillis(t.ETA), nullableMillis(t.ETANotifiedAt), t.CreatedAt.UnixMilli(), t.UpdatedAt.UnixMilli())
		return err
	})
	if err != nil {
		return fmt.Errorf("statedb: insert task %s: %w", t.ID, err)
	}
	return nil
}

// UpdateTaskState sets the task's state and reason and returns the new
// state_seq. Which moves are allowed is the caller's rule, not the store's.
func (s *StateDB) UpdateTaskState(id, state, reason string, at time.Time) (int64, error) {
	var seq int64
	err := withBusyRetry(func() error {
		return s.db.QueryRow(`
			UPDATE tasks SET state = ?, state_reason = ?, state_seq = state_seq + 1, updated_at = ?
			WHERE id = ? RETURNING state_seq
		`, state, reason, at.UnixMilli(), id).Scan(&seq)
	})
	if err != nil {
		return 0, fmt.Errorf("statedb: update state of task %s: %w", id, err)
	}
	return seq, nil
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

// InsertTaskArtifact stores a. The 64 KB inline cap is the caller's check,
// read through TaskInlineBytes.
func (s *StateDB) InsertTaskArtifact(a *TaskArtifactRow) error {
	err := withBusyRetry(func() error {
		_, err := s.db.Exec(`
			INSERT OR IGNORE INTO task_artifacts (id, task_id, name, parts_json, inline_bytes, created_at)
			VALUES (?, ?, ?, ?, ?, ?)
		`, a.ID, a.TaskID, a.Name, string(a.PartsJSON), a.InlineBytes, a.CreatedAt.UnixMilli())
		return err
	})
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
	err := withBusyRetry(func() error {
		_, err := s.db.Exec(`
			INSERT OR IGNORE INTO task_notifications (task_id, recipient_session, state_seq, message_id, task_state, status, attempts, next_attempt_at, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, n.TaskID, n.RecipientSession, n.StateSeq, n.MessageID, n.TaskState, n.Status, n.Attempts, nullableMillis(n.NextAttemptAt), n.CreatedAt.UnixMilli())
		return err
	})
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

// MarkTaskNotificationDelivered closes one notification once its push is
// accepted. Closing a delivered row again is a no-op.
func (s *StateDB) MarkTaskNotificationDelivered(taskID, recipient string, stateSeq int64) error {
	if _, err := s.execAffected(`
		UPDATE task_notifications SET status = ?
		WHERE task_id = ? AND recipient_session = ? AND state_seq = ?
	`, NotificationDelivered, taskID, recipient, stateSeq); err != nil {
		return fmt.Errorf("statedb: mark notification of task %s for %s delivered: %w", taskID, recipient, err)
	}
	return nil
}

// MarkTaskNotificationsDelivered closes every pending notification of
// recipient once its catch-up list is sent.
func (s *StateDB) MarkTaskNotificationsDelivered(recipient string) error {
	if _, err := s.execAffected(`UPDATE task_notifications SET status = ? WHERE recipient_session = ? AND status = ?`,
		NotificationDelivered, recipient, NotificationPending); err != nil {
		return fmt.Errorf("statedb: mark notifications delivered for %s: %w", recipient, err)
	}
	return nil
}
