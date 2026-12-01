package statedb

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Additive CREATE TABLE IF NOT EXISTS, run by every Migrate, as for the
// watcher refusal table: SchemaVersion is unchanged and an older binary
// ignores these tables.
const contextsSchema = `
	CREATE TABLE IF NOT EXISTS contexts (
		id         TEXT PRIMARY KEY,
		created_at INTEGER NOT NULL
	)
`

const messagesSchema = `
	CREATE TABLE IF NOT EXISTS messages (
		id             TEXT PRIMARY KEY,
		kind           TEXT NOT NULL,
		role           TEXT NOT NULL CHECK (role IN ('user', 'agent')),
		from_session   TEXT NOT NULL DEFAULT '',
		to_session     TEXT NOT NULL DEFAULT '',
		task_id        TEXT NOT NULL DEFAULT '',
		context_id     TEXT NOT NULL DEFAULT '',
		text           TEXT NOT NULL DEFAULT '',
		ext_json       TEXT NOT NULL DEFAULT '{}',
		receipt        TEXT NOT NULL DEFAULT '',
		receipt_detail TEXT NOT NULL DEFAULT '',
		created_at     INTEGER NOT NULL,
		updated_at     INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_messages_task ON messages(task_id, id);
	CREATE INDEX IF NOT EXISTS idx_messages_to   ON messages(to_session, id);
	CREATE INDEX IF NOT EXISTS idx_messages_from ON messages(from_session, id);
`

// Message kinds: a message a session sent, or one agent-deck sent about a
// task, which never joins that task's history.
const (
	MessageKindMessage      = "message"
	MessageKindNotification = "notification"
)

// Message roles, as in A2A: the agent role marks the question a task asks
// on input-required, and every other message is the user's.
const (
	MessageRoleUser  = "user"
	MessageRoleAgent = "agent"
)

func migrateMessages(e execer) error {
	if _, err := e.Exec(contextsSchema); err != nil {
		return fmt.Errorf("statedb: create contexts: %w", err)
	}
	if _, err := e.Exec(messagesSchema); err != nil {
		return fmt.Errorf("statedb: create messages: %w", err)
	}
	return nil
}

// MessageRow is one stored message, plain sends included.
type MessageRow struct {
	ID            string
	Kind          string
	Role          string
	FromSession   string
	ToSession     string
	TaskID        string
	ContextID     string
	Text          string
	ExtJSON       []byte
	Receipt       string
	ReceiptDetail string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// InsertContext records a context id agent-deck issued. A repeated insert
// of the same id is a no-op.
func (s *StateDB) InsertContext(id string, at time.Time) error {
	return withBusyRetry(func() error { return insertContext(s.db, id, at) })
}

func insertContext(e execer, id string, at time.Time) error {
	if _, err := e.Exec(`INSERT OR IGNORE INTO contexts (id, created_at) VALUES (?, ?)`, id, at.UnixMilli()); err != nil {
		return fmt.Errorf("statedb: insert context %s: %w", id, err)
	}
	return nil
}

// ContextExists reports whether agent-deck issued the context id.
func (s *StateDB) ContextExists(id string) (bool, error) {
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM contexts WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("statedb: read context %s: %w", id, err)
	}
	return true, nil
}

// InsertMessage stores m. A repeated insert of the same id is a no-op, so a
// busy retry never duplicates a message.
func (s *StateDB) InsertMessage(m *MessageRow) error {
	if err := checkMessageRole(m); err != nil {
		return err
	}
	return withBusyRetry(func() error { return insertMessage(s.db, m) })
}

// InsertMessageWithTask stores m, the context it names, t and t's push
// targets in one transaction, so a crash never leaves a task without its
// message or a target that missed the first state change. A nil t stores the
// message alone, as a plain send does, and then takes no targets.
func (s *StateDB) InsertMessageWithTask(m *MessageRow, t *TaskRow, targets []PushTargetRow) error {
	if err := checkMessageRole(m); err != nil {
		return err
	}
	if t == nil && len(targets) > 0 {
		return fmt.Errorf("statedb: insert message %s: push targets need a task", m.ID)
	}
	return withBusyRetry(func() error {
		tx, err := s.db.Begin()
		if err != nil {
			return fmt.Errorf("statedb: begin insert of message %s: %w", m.ID, err)
		}
		defer func() { _ = tx.Rollback() }()
		if m.ContextID != "" {
			if err := insertContext(tx, m.ContextID, m.CreatedAt); err != nil {
				return err
			}
		}
		if err := insertMessage(tx, m); err != nil {
			return err
		}
		if t != nil {
			if err := insertTask(tx, t); err != nil {
				return err
			}
		}
		for i := range targets {
			if err := insertPushTarget(tx, &targets[i]); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("statedb: commit insert of message %s: %w", m.ID, err)
		}
		return nil
	})
}

// OR IGNORE skips CHECK violations silently, so the role is checked here.
func checkMessageRole(m *MessageRow) error {
	if m.Role != MessageRoleUser && m.Role != MessageRoleAgent {
		return fmt.Errorf("statedb: insert message %s: invalid role %q", m.ID, m.Role)
	}
	return nil
}

func insertMessage(e execer, m *MessageRow) error {
	ext := m.ExtJSON
	if len(ext) == 0 {
		ext = []byte("{}")
	}
	_, err := e.Exec(`
		INSERT OR IGNORE INTO messages
			(id, kind, role, from_session, to_session, task_id, context_id, text, ext_json, receipt, receipt_detail, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, m.ID, m.Kind, m.Role, m.FromSession, m.ToSession, m.TaskID, m.ContextID, m.Text, string(ext),
		m.Receipt, m.ReceiptDetail, m.CreatedAt.UnixMilli(), m.UpdatedAt.UnixMilli())
	if err != nil {
		return fmt.Errorf("statedb: insert message %s: %w", m.ID, err)
	}
	return nil
}

// UpdateMessageReceipt records the latest delivery attempt's receipt state
// and, on failure, its reason.
func (s *StateDB) UpdateMessageReceipt(id, receipt, detail string, at time.Time) error {
	ok, err := s.execAffected(`UPDATE messages SET receipt = ?, receipt_detail = ?, updated_at = ? WHERE id = ?`,
		receipt, detail, at.UnixMilli(), id)
	if err != nil {
		return fmt.Errorf("statedb: update receipt of message %s: %w", id, err)
	}
	if !ok {
		return fmt.Errorf("statedb: update receipt of message %s: %w", id, sql.ErrNoRows)
	}
	return nil
}

const messageColumns = `id, kind, role, from_session, to_session, task_id, context_id, text, ext_json, receipt, receipt_detail, created_at, updated_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMessage(r rowScanner) (MessageRow, error) {
	var m MessageRow
	var ext string
	var created, updated int64
	if err := r.Scan(&m.ID, &m.Kind, &m.Role, &m.FromSession, &m.ToSession, &m.TaskID, &m.ContextID, &m.Text, &ext,
		&m.Receipt, &m.ReceiptDetail, &created, &updated); err != nil {
		return MessageRow{}, err
	}
	m.ExtJSON = []byte(ext)
	m.CreatedAt, m.UpdatedAt = time.UnixMilli(created), time.UnixMilli(updated)
	return m, nil
}

// GetMessage returns the message id, or an error wrapping sql.ErrNoRows.
func (s *StateDB) GetMessage(id string) (*MessageRow, error) {
	m, err := scanMessage(s.db.QueryRow(`SELECT `+messageColumns+` FROM messages WHERE id = ?`, id))
	if err != nil {
		return nil, fmt.Errorf("statedb: read message %s: %w", id, err)
	}
	return &m, nil
}

// ListTaskMessages returns every message that named taskID, ordered by id.
// The message that created the task is not among them: it is reached
// through the task's created_by_message_id.
func (s *StateDB) ListTaskMessages(taskID string) ([]MessageRow, error) {
	rows, err := s.db.Query(`SELECT `+messageColumns+` FROM messages WHERE task_id = ? ORDER BY id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("statedb: list messages of task %s: %w", taskID, err)
	}
	defer rows.Close()
	var out []MessageRow
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, fmt.Errorf("statedb: scan message of task %s: %w", taskID, err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("statedb: list messages of task %s: %w", taskID, err)
	}
	return out, nil
}

func nullableMillis(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

func timeFromNullMillis(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return time.UnixMilli(v.Int64)
}
