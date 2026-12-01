package statedb

import (
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"
)

// schemaObjects returns the sorted names of every table and index defined on
// table, so a test can assert both the table and its indexes exist.
func schemaObjects(t *testing.T, db *StateDB, table string) []string {
	t.Helper()
	rows, err := db.db.Query(`SELECT name FROM sqlite_master WHERE tbl_name = ? AND name NOT LIKE 'sqlite_autoindex_%'`, table)
	if err != nil {
		t.Fatalf("read sqlite_master for %s: %v", table, err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	return names
}

func assertSchemaStableAcrossMigrate(t *testing.T, tables map[string][]string) {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for pass := 1; pass <= 2; pass++ {
		if err := db.Migrate(); err != nil {
			t.Fatalf("Migrate pass %d: %v", pass, err)
		}
		for table, want := range tables {
			if got := schemaObjects(t, db, table); !reflect.DeepEqual(got, want) {
				t.Fatalf("pass %d: %s objects = %v, want %v", pass, table, got, want)
			}
		}
	}
}

func TestMessagingMigrate_CreatesContextsAndMessages(t *testing.T) {
	assertSchemaStableAcrossMigrate(t, map[string][]string{
		"contexts": {"contexts"},
		"messages": {"idx_messages_from", "idx_messages_task", "idx_messages_to", "messages"},
	})
}

func TestMessages_InsertReadAndReceipt(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	if err := db.InsertContext("ctx-1", at); err != nil {
		t.Fatalf("InsertContext: %v", err)
	}
	if ok, err := db.ContextExists("ctx-1"); err != nil || !ok {
		t.Fatalf("ContextExists(ctx-1) = %v, %v", ok, err)
	}
	if ok, err := db.ContextExists("ctx-missing"); err != nil || ok {
		t.Fatalf("ContextExists(ctx-missing) = %v, %v", ok, err)
	}
	msg := &MessageRow{
		ID: "m-1", Kind: MessageKindMessage, Role: MessageRoleUser, FromSession: "client", ToSession: "agent",
		ContextID: "ctx-1", Text: "run tests", ExtJSON: []byte(`{"expectsResult":true}`),
		Receipt: "attempted", CreatedAt: at, UpdatedAt: at,
	}
	if err := db.InsertMessage(msg); err != nil {
		t.Fatalf("InsertMessage: %v", err)
	}
	later := at.Add(time.Second)
	if err := db.UpdateMessageReceipt("m-1", "failed", "intake not ready", later); err != nil {
		t.Fatalf("UpdateMessageReceipt: %v", err)
	}
	got, err := db.GetMessage("m-1")
	if err != nil {
		t.Fatalf("GetMessage: %v", err)
	}
	want := *msg
	want.Receipt, want.ReceiptDetail, want.UpdatedAt = "failed", "intake not ready", later
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("GetMessage = %+v, want %+v", *got, want)
	}
	if _, err := db.GetMessage("m-missing"); err == nil {
		t.Fatal("GetMessage on a missing id returned no error")
	}
}

// Clocks of two processes can disagree, so history ignores created_at.
func TestMessages_ListTaskMessagesByID(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	for _, m := range []MessageRow{
		{ID: "01C", TaskID: "t-1", Text: "third", CreatedAt: at},
		{ID: "01A", TaskID: "t-1", Text: "first", CreatedAt: at.Add(time.Second)},
		{ID: "01B", TaskID: "t-1", Text: "second", CreatedAt: at.Add(-time.Second)},
		{ID: "01D", TaskID: "t-2", Text: "other task", CreatedAt: at},
	} {
		m.Kind, m.Role, m.UpdatedAt = MessageKindMessage, MessageRoleUser, m.CreatedAt
		if err := db.InsertMessage(&m); err != nil {
			t.Fatalf("InsertMessage %s: %v", m.ID, err)
		}
	}
	got, err := db.ListTaskMessages("t-1")
	if err != nil {
		t.Fatalf("ListTaskMessages: %v", err)
	}
	var ids []string
	for _, m := range got {
		ids = append(ids, m.ID)
	}
	if want := []string{"01A", "01B", "01C"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("ListTaskMessages(t-1) ids = %v, want %v", ids, want)
	}
}

func TestMessages_RoleIsStoredAndChecked(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	q := &MessageRow{ID: "m-q", Kind: MessageKindMessage, Role: MessageRoleAgent, TaskID: "t-1", Text: "which branch?", CreatedAt: at, UpdatedAt: at}
	if err := db.InsertMessage(q); err != nil {
		t.Fatalf("InsertMessage agent role: %v", err)
	}
	if got, err := db.GetMessage("m-q"); err != nil || got.Role != MessageRoleAgent {
		t.Fatalf("GetMessage(m-q) role = %+v, %v; want %q", got, err, MessageRoleAgent)
	}
	bad := &MessageRow{ID: "m-bad", Kind: MessageKindMessage, Role: "system", CreatedAt: at, UpdatedAt: at}
	if err := db.InsertMessage(bad); err == nil {
		t.Fatal("InsertMessage with role system returned no error")
	}
	if _, err := db.GetMessage("m-bad"); err == nil {
		t.Fatal("a message with an unknown role was stored")
	}
}
