package statedb

import (
	"database/sql"
	"fmt"
	"time"
)

const pushTargetsSchema = `
	CREATE TABLE IF NOT EXISTS push_targets (
		id         TEXT PRIMARY KEY,
		task_id    TEXT NOT NULL,
		argv_json  TEXT NOT NULL,
		created_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_push_targets_task ON push_targets(task_id);
`

const pushDeliveriesSchema = `
	CREATE TABLE IF NOT EXISTS push_deliveries (
		id               TEXT PRIMARY KEY,
		push_target_id   TEXT NOT NULL,
		state_seq        INTEGER NOT NULL,
		task_state       TEXT NOT NULL,
		status           TEXT NOT NULL,
		attempts         INTEGER NOT NULL DEFAULT 0,
		first_attempt_at INTEGER NOT NULL,
		next_attempt_at  INTEGER,
		last_error       TEXT NOT NULL DEFAULT ''
	);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_push_deliveries_target_seq ON push_deliveries(push_target_id, state_seq);
	CREATE INDEX IF NOT EXISTS idx_push_deliveries_due ON push_deliveries(status, next_attempt_at);
`

// Delivery statuses: retried until delivered, or abandoned 24 hours after
// the first attempt.
const (
	DeliveryPending   = "pending"
	DeliveryDelivered = "delivered"
	DeliveryAbandoned = "abandoned"
)

// PushClaimLease outlasts the 30-second push command timeout, so no retry
// pass claims a delivery whose command may still be running.
const PushClaimLease = 45 * time.Second

func migratePush(e execer) error {
	if _, err := e.Exec(pushTargetsSchema); err != nil {
		return fmt.Errorf("statedb: create push_targets: %w", err)
	}
	if _, err := e.Exec(pushDeliveriesSchema); err != nil {
		return fmt.Errorf("statedb: create push_deliveries: %w", err)
	}
	return nil
}

// PushTargetRow is one push target command a script client registered.
// ArgvJSON is a JSON array of strings, run with no shell.
type PushTargetRow struct {
	ID        string
	TaskID    string
	ArgvJSON  []byte
	CreatedAt time.Time
}

// AddPushTarget stores p only while its task's state_seq is still seenSeq,
// so a target never misses a state change it raced with. A missing task, a
// moved seq or a repeated id returns false.
func (s *StateDB) AddPushTarget(p *PushTargetRow, seenSeq int64) (bool, error) {
	added, err := s.execAffected(`
		INSERT OR IGNORE INTO push_targets (id, task_id, argv_json, created_at)
		SELECT ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM tasks WHERE id = ? AND state_seq = ?)
	`, p.ID, p.TaskID, string(p.ArgvJSON), p.CreatedAt.UnixMilli(), p.TaskID, seenSeq)
	if err != nil {
		return false, fmt.Errorf("statedb: add push target %s: %w", p.ID, err)
	}
	return added, nil
}

func insertPushTarget(e execer, p *PushTargetRow) error {
	_, err := e.Exec(`INSERT OR IGNORE INTO push_targets (id, task_id, argv_json, created_at) VALUES (?, ?, ?, ?)`,
		p.ID, p.TaskID, string(p.ArgvJSON), p.CreatedAt.UnixMilli())
	if err != nil {
		return fmt.Errorf("statedb: insert push target %s: %w", p.ID, err)
	}
	return nil
}

// ListPushTargets returns the push targets of taskID, oldest first.
func (s *StateDB) ListPushTargets(taskID string) ([]PushTargetRow, error) {
	rows, err := s.db.Query(`SELECT id, task_id, argv_json, created_at FROM push_targets WHERE task_id = ? ORDER BY id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("statedb: list push targets of task %s: %w", taskID, err)
	}
	defer rows.Close()
	var out []PushTargetRow
	for rows.Next() {
		var p PushTargetRow
		var argv string
		var created int64
		if err := rows.Scan(&p.ID, &p.TaskID, &argv, &created); err != nil {
			return nil, fmt.Errorf("statedb: scan push target of task %s: %w", taskID, err)
		}
		p.ArgvJSON, p.CreatedAt = []byte(argv), time.UnixMilli(created)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("statedb: list push targets of task %s: %w", taskID, err)
	}
	return out, nil
}

// PushDeliveryRow is one push target's delivery of one task state change,
// TaskState being the state it reached. Its id is the delivery id the
// command sees on every retry.
type PushDeliveryRow struct {
	ID             string
	PushTargetID   string
	StateSeq       int64
	TaskState      string
	Status         string
	Attempts       int
	FirstAttemptAt time.Time
	NextAttemptAt  time.Time
	LastError      string
}

// EnsurePushDelivery stores d unless the target already has a delivery for
// d.StateSeq, and reports whether it stored a new row.
func (s *StateDB) EnsurePushDelivery(d *PushDeliveryRow) (bool, error) {
	var created bool
	err := withBusyRetry(func() error {
		var err error
		created, err = insertPushDelivery(s.db, d)
		return err
	})
	return created, err
}

func insertPushDelivery(e execer, d *PushDeliveryRow) (bool, error) {
	res, err := e.Exec(`
		INSERT OR IGNORE INTO push_deliveries
			(id, push_target_id, state_seq, task_state, status, attempts, first_attempt_at, next_attempt_at, last_error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, d.ID, d.PushTargetID, d.StateSeq, d.TaskState, d.Status, d.Attempts, d.FirstAttemptAt.UnixMilli(),
		nullableMillis(d.NextAttemptAt), d.LastError)
	if err != nil {
		return false, fmt.Errorf("statedb: insert push delivery %s: %w", d.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("statedb: count push delivery %s: %w", d.ID, err)
	}
	return n > 0, nil
}

// Reads every row first: the inserts that follow share the transaction's one connection.
func listPushTargetIDs(tx *sql.Tx, taskID string) ([]string, error) {
	rows, err := tx.Query(`SELECT id FROM push_targets WHERE task_id = ? ORDER BY id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("statedb: list push targets of task %s: %w", taskID, err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("statedb: scan push target of task %s: %w", taskID, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("statedb: list push targets of task %s: %w", taskID, err)
	}
	return ids, nil
}

// ClaimPushDelivery takes the next attempt of delivery id before it runs:
// it counts the attempt and moves next_attempt_at to now plus
// PushClaimLease, only while the row is pending with seenAttempts attempts. Of two callers that
// read the same row, one gets true.
func (s *StateDB) ClaimPushDelivery(id string, seenAttempts int, now time.Time) (bool, error) {
	ok, err := s.execAffected(`
		UPDATE push_deliveries SET attempts = attempts + 1, next_attempt_at = ?
		WHERE id = ? AND status = ? AND attempts = ?
	`, now.Add(PushClaimLease).UnixMilli(), id, DeliveryPending, seenAttempts)
	if err != nil {
		return false, fmt.Errorf("statedb: claim push delivery %s: %w", id, err)
	}
	return ok, nil
}

// RecordPushResult stores the outcome of the attempt that ClaimPushDelivery
// counted as attempts. It reports false, storing nothing, once a later claim
// has taken the row.
func (s *StateDB) RecordPushResult(id string, attempts int, status string, next time.Time, lastError string) (bool, error) {
	ok, err := s.execAffected(`
		UPDATE push_deliveries SET status = ?, next_attempt_at = ?, last_error = ?
		WHERE id = ? AND attempts = ?
	`, status, nullableMillis(next), lastError, id, attempts)
	if err != nil {
		return false, fmt.Errorf("statedb: record result of push delivery %s: %w", id, err)
	}
	return ok, nil
}

// ListDuePushDeliveries returns the pending deliveries whose next attempt is
// at or before now, soonest first.
func (s *StateDB) ListDuePushDeliveries(now time.Time) ([]PushDeliveryRow, error) {
	out, err := s.queryPushDeliveries(`
		SELECT `+pushDeliveryColumns+`
		FROM push_deliveries
		WHERE status = ? AND next_attempt_at IS NOT NULL AND next_attempt_at <= ?
		ORDER BY next_attempt_at, id
	`, DeliveryPending, now.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("statedb: list due push deliveries: %w", err)
	}
	return out, nil
}

// ListPendingPushDeliveriesForTask returns the pending deliveries of one
// state change of taskID, whatever their next attempt, so the command that
// made the change can make the first attempt inside the lease.
func (s *StateDB) ListPendingPushDeliveriesForTask(taskID string, stateSeq int64) ([]PushDeliveryRow, error) {
	out, err := s.queryPushDeliveries(`
		SELECT d.id, d.push_target_id, d.state_seq, d.task_state, d.status, d.attempts, d.first_attempt_at, d.next_attempt_at, d.last_error
		FROM push_deliveries d JOIN push_targets p ON p.id = d.push_target_id
		WHERE p.task_id = ? AND d.state_seq = ? AND d.status = ?
		ORDER BY d.id
	`, taskID, stateSeq, DeliveryPending)
	if err != nil {
		return nil, fmt.Errorf("statedb: list pending push deliveries of task %s at seq %d: %w", taskID, stateSeq, err)
	}
	return out, nil
}

const pushDeliveryColumns = `id, push_target_id, state_seq, task_state, status, attempts, first_attempt_at, next_attempt_at, last_error`

func (s *StateDB) queryPushDeliveries(query string, args ...any) ([]PushDeliveryRow, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PushDeliveryRow
	for rows.Next() {
		var d PushDeliveryRow
		var first int64
		var next sql.NullInt64
		if err := rows.Scan(&d.ID, &d.PushTargetID, &d.StateSeq, &d.TaskState, &d.Status, &d.Attempts, &first, &next, &d.LastError); err != nil {
			return nil, fmt.Errorf("scan push delivery: %w", err)
		}
		d.FirstAttemptAt, d.NextAttemptAt = time.UnixMilli(first), timeFromNullMillis(next)
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
