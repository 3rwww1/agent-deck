package statedb

import (
	"fmt"
	"time"
)

const sentinelScansSchema = `
	CREATE TABLE IF NOT EXISTS sentinel_scans (
		session_id      TEXT NOT NULL,
		transcript_path TEXT NOT NULL,
		offset          INTEGER NOT NULL,
		status          TEXT NOT NULL,
		created_at      INTEGER NOT NULL,
		updated_at      INTEGER NOT NULL,
		PRIMARY KEY (session_id, transcript_path, offset)
	);
	CREATE INDEX IF NOT EXISTS idx_sentinel_scans_pending ON sentinel_scans(status, created_at);
`

// Sentinel scan statuses: pending while the transcript's last turn may be
// unwritten, then done once a later scan finishes, sentinel or not.
const (
	SentinelScanPending = "pending"
	SentinelScanDone    = "done"
)

func migrateSentinel(e execer) error {
	if _, err := e.Exec(sentinelScansSchema); err != nil {
		return fmt.Errorf("statedb: create sentinel_scans: %w", err)
	}
	return nil
}

// SentinelScanRow is one transcript read the Stop hook could not finish.
// Offset is the byte offset the read started from.
type SentinelScanRow struct {
	SessionID      string
	TranscriptPath string
	Offset         int64
	Status         string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// InsertSentinelScan stores r. A repeated insert of the same key, a done row
// included, changes nothing.
func (s *StateDB) InsertSentinelScan(r *SentinelScanRow) error {
	err := withBusyRetry(func() error {
		_, err := s.db.Exec(`
			INSERT OR IGNORE INTO sentinel_scans (session_id, transcript_path, offset, status, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)
		`, r.SessionID, r.TranscriptPath, r.Offset, r.Status, r.CreatedAt.UnixMilli(), r.UpdatedAt.UnixMilli())
		return err
	})
	if err != nil {
		return fmt.Errorf("statedb: insert sentinel scan of session %s at %d: %w", r.SessionID, r.Offset, err)
	}
	return nil
}

// ListPendingSentinelScans returns every pending scan, oldest first.
func (s *StateDB) ListPendingSentinelScans() ([]SentinelScanRow, error) {
	out, err := s.querySentinelScans(`
		SELECT session_id, transcript_path, offset, status, created_at, updated_at
		FROM sentinel_scans WHERE status = ?
		ORDER BY created_at, session_id, transcript_path, offset
	`, SentinelScanPending)
	if err != nil {
		return nil, fmt.Errorf("statedb: list pending sentinel scans: %w", err)
	}
	return out, nil
}

// ListPendingSentinelScansFor returns the pending scans of sessionID, oldest
// first, read over the primary key.
func (s *StateDB) ListPendingSentinelScansFor(sessionID string) ([]SentinelScanRow, error) {
	out, err := s.querySentinelScans(`
		SELECT session_id, transcript_path, offset, status, created_at, updated_at
		FROM sentinel_scans WHERE session_id = ? AND status = ?
		ORDER BY created_at, transcript_path, offset
	`, sessionID, SentinelScanPending)
	if err != nil {
		return nil, fmt.Errorf("statedb: list pending sentinel scans of session %s: %w", sessionID, err)
	}
	return out, nil
}

func (s *StateDB) querySentinelScans(query string, args ...any) ([]SentinelScanRow, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SentinelScanRow
	for rows.Next() {
		var r SentinelScanRow
		var created, updated int64
		if err := rows.Scan(&r.SessionID, &r.TranscriptPath, &r.Offset, &r.Status, &created, &updated); err != nil {
			return nil, fmt.Errorf("scan sentinel scan: %w", err)
		}
		r.CreatedAt, r.UpdatedAt = time.UnixMilli(created), time.UnixMilli(updated)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// MarkSentinelScanDone moves a pending scan to done and reports whether this
// call moved it. A drain calls it only after applying the scan's result.
func (s *StateDB) MarkSentinelScanDone(sessionID, transcriptPath string, offset int64, at time.Time) (bool, error) {
	changed, err := s.execAffected(`
		UPDATE sentinel_scans SET status = ?, updated_at = ?
		WHERE session_id = ? AND transcript_path = ? AND offset = ? AND status = ?
	`, SentinelScanDone, at.UnixMilli(), sessionID, transcriptPath, offset, SentinelScanPending)
	if err != nil {
		return false, fmt.Errorf("statedb: mark sentinel scan of session %s at %d done: %w", sessionID, offset, err)
	}
	return changed, nil
}
