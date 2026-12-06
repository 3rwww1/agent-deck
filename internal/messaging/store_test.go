package messaging

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/asheshgoplani/agent-deck/internal/comms"
	"github.com/asheshgoplani/agent-deck/internal/intake"
	"github.com/asheshgoplani/agent-deck/internal/session"
	"github.com/asheshgoplani/agent-deck/internal/statedb"
)

// testStore is a migrated state.db plus a second connection the test counts rows through.
type testStore struct {
	db   *statedb.StateDB
	raw  *sql.DB
	path string
}

func newTestStore(t *testing.T) *testStore {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := statedb.Open(path)
	if err != nil {
		t.Fatalf("open state.db: %v", err)
	}
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate state.db: %v", err)
	}
	raw, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatalf("open a reader on state.db: %v", err)
	}
	t.Cleanup(func() {
		_ = raw.Close()
		_ = db.Close()
	})
	return &testStore{db: db, raw: raw, path: path}
}

func (s *testStore) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := s.raw.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func (s *testStore) taskIDs(t *testing.T) []string {
	t.Helper()
	rows, err := s.raw.Query(`SELECT id FROM tasks ORDER BY id`)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	return ids
}

// addSession stores an instances row, so the store lets notices through to it.
func (s *testStore) addSession(t *testing.T, id, tool string) {
	t.Helper()
	if err := s.db.SaveInstance(&statedb.InstanceRow{
		ID: id, Title: id, ProjectPath: "/tmp/" + id, Tool: tool, Status: "idle",
		CreatedAt: t0, LastAccessed: t0,
	}); err != nil {
		t.Fatalf("save instance %s: %v", id, err)
	}
}

// addTask stores a Task in state, reached through real moves so state_seq is real.
func (s *testStore) addTask(t *testing.T, id, contextID, agent, client, state string) {
	t.Helper()
	m := &statedb.MessageRow{
		ID: "m-" + id, Kind: statedb.MessageKindMessage, Role: statedb.MessageRoleUser,
		FromSession: client, ToSession: agent, TaskID: id, ContextID: contextID, Text: "do it",
		CreatedAt: t0, UpdatedAt: t0,
	}
	task := &statedb.TaskRow{
		ID: id, ContextID: contextID, State: "submitted", CreatedByMessageID: m.ID,
		AgentSession: agent, ClientSession: client, CreatedAt: t0, UpdatedAt: t0,
	}
	if err := s.db.InsertMessageWithTask(m, task, nil); err != nil {
		t.Fatalf("insert task %s: %v", id, err)
	}
	if state != "submitted" {
		s.forceState(t, id, state)
	}
}

// forceState writes a state straight through the store, past the move rules.
func (s *testStore) forceState(t *testing.T, id, state string) int64 {
	t.Helper()
	cur, err := s.db.GetTask(id)
	if err != nil {
		t.Fatalf("read task %s: %v", id, err)
	}
	seq, ok, err := s.db.ApplyTaskTransition(&statedb.TaskTransition{TaskID: id, SeenSeq: cur.StateSeq, State: state, At: t0})
	if err != nil || !ok {
		t.Fatalf("force task %s to %s = %v, %v", id, state, ok, err)
	}
	return seq
}

func (s *testStore) task(t *testing.T, id string) *statedb.TaskRow {
	t.Helper()
	got, err := s.db.GetTask(id)
	if err != nil {
		t.Fatalf("read task %s: %v", id, err)
	}
	return got
}

// refuseReceiptWrites makes every later receipt update on messages fail.
func (s *testStore) refuseReceiptWrites(t *testing.T) {
	t.Helper()
	rw, err := sql.Open("sqlite", "file:"+s.path)
	if err != nil {
		t.Fatalf("open a writer on state.db: %v", err)
	}
	defer rw.Close()
	if _, err := rw.Exec(`CREATE TRIGGER refuse_receipt BEFORE UPDATE OF receipt ON messages BEGIN SELECT RAISE(ABORT, 'receipt write refused'); END`); err != nil {
		t.Fatalf("add the receipt trigger: %v", err)
	}
}

func idGen(prefix string) func() string {
	var mu sync.Mutex
	n := 0
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		n++
		return fmt.Sprintf("%s-%03d", prefix, n)
	}
}

func fixedNow() time.Time { return t0 }

// fakeAdapter records every delivery and answers with receipt.
type fakeAdapter struct {
	mu        sync.Mutex
	delivered []string
	receipt   intake.Receipt
	before    func()
	deadline  time.Time
	bounded   bool
}

func (f *fakeAdapter) Ready(context.Context, *session.Instance) error { return nil }

func (f *fakeAdapter) Deliver(ctx context.Context, _ *session.Instance, text string) (intake.Receipt, error) {
	if f.before != nil {
		f.before()
	}
	f.mu.Lock()
	f.deadline, f.bounded = ctx.Deadline()
	f.delivered = append(f.delivered, text)
	f.mu.Unlock()
	if f.receipt.State == comms.ReceiptFailed {
		return f.receipt, fmt.Errorf("delivery failed: %s", f.receipt.Detail)
	}
	return intake.Receipt{State: comms.ReceiptTransportAccepted}, nil
}

func (f *fakeAdapter) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.delivered)
}
