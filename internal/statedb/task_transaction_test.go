package statedb

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func seqIDs(prefix string) (func() string, *int) {
	n := 0
	return func() string {
		n++
		return prefix + string(rune('0'+n))
	}, &n
}

func seedTransitionTask(t *testing.T, db *StateDB, client, agent string, at time.Time, targets ...string) {
	t.Helper()
	saveSessions(t, db, client, agent)
	if err := db.InsertTask(&TaskRow{ID: "t-1", State: "working", StateSeq: 2, AgentSession: agent, ClientSession: client, CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	for _, id := range targets {
		if ok, err := db.AddPushTarget(&PushTargetRow{ID: id, TaskID: "t-1", ArgvJSON: []byte(`["/bin/push"]`), CreatedAt: at}, 2); err != nil || !ok {
			t.Fatalf("AddPushTarget %s = %v, %v", id, ok, err)
		}
	}
	if err := db.InsertTask(&TaskRow{ID: "t-other", State: "working", StateSeq: 1, AgentSession: agent, CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.AddPushTarget(&PushTargetRow{ID: "p-other", TaskID: "t-other", ArgvJSON: []byte(`["/bin/push"]`), CreatedAt: at}, 1); err != nil || !ok {
		t.Fatalf("AddPushTarget p-other = %v, %v", ok, err)
	}
}

func saveSessions(t *testing.T, db *StateDB, ids ...string) {
	t.Helper()
	seen := map[string]bool{}
	var rows []*InstanceRow
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			rows = append(rows, ackRow(id))
		}
	}
	if err := db.SaveInstances(rows); err != nil {
		t.Fatal(err)
	}
}

func notice(recipient, messageID string, at time.Time) TaskNotice {
	return TaskNotice{Recipient: recipient, Message: MessageRow{
		ID: messageID, Kind: MessageKindNotification, Role: MessageRoleUser, ToSession: recipient,
		TaskID: "t-1", Text: "task t-1 changed", CreatedAt: at, UpdatedAt: at,
	}}
}

func TestApplyTaskTransition_WritesTheOutboxWithTheChange(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	lease := at.Add(30 * time.Second)
	seedTransitionTask(t, db, "client", "agent", at, "p-1", "p-2")

	newID, calls := seqIDs("d-")
	seq, ok, err := db.ApplyTaskTransition(&TaskTransition{
		TaskID: "t-1", SeenSeq: 2, State: "completed", At: at,
		Notices: []TaskNotice{notice("client", "m-n1", at)}, Push: true, NewID: newID,
	})
	if err != nil || !ok || seq != 3 {
		t.Fatalf("ApplyTaskTransition = %d, %v, %v; want 3, true, nil", seq, ok, err)
	}
	if got, err := db.GetTask("t-1"); err != nil || got.State != "completed" || got.StateSeq != 3 {
		t.Fatalf("task = %+v, %v; want completed at seq 3", got, err)
	}
	pending, err := db.ListPendingTaskNotifications("client")
	want := []TaskNotificationRow{{
		TaskID: "t-1", RecipientSession: "client", StateSeq: 3, MessageID: "m-n1", TaskState: "completed",
		Status: NotificationPending, NextAttemptAt: lease, CreatedAt: at,
	}}
	if err != nil || !reflect.DeepEqual(pending, want) {
		t.Fatalf("pending = %+v, %v; want %+v", pending, err, want)
	}
	if m, err := db.GetMessage("m-n1"); err != nil || m.Kind != MessageKindNotification || m.ToSession != "client" {
		t.Fatalf("notification message = %+v, %v", m, err)
	}
	if due, err := db.ListDuePushDeliveries(lease.Add(-time.Millisecond)); err != nil || len(due) != 0 {
		t.Fatalf("deliveries due before the lease = %+v, %v", due, err)
	}
	due, err := db.ListDuePushDeliveries(lease)
	if err != nil {
		t.Fatalf("ListDuePushDeliveries: %v", err)
	}
	wantDue := []PushDeliveryRow{
		{ID: "d-1", PushTargetID: "p-1", StateSeq: 3, TaskState: "completed", Status: DeliveryPending, FirstAttemptAt: at, NextAttemptAt: lease},
		{ID: "d-2", PushTargetID: "p-2", StateSeq: 3, TaskState: "completed", Status: DeliveryPending, FirstAttemptAt: at, NextAttemptAt: lease},
	}
	if !reflect.DeepEqual(due, wantDue) || *calls != 2 {
		t.Fatalf("deliveries = %+v after %d ids; want %+v", due, *calls, wantDue)
	}
}

func TestApplyTaskTransition_NoPushWritesNoDelivery(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	seedTransitionTask(t, db, "client", "agent", at, "p-1")
	newID, calls := seqIDs("d-")
	if _, ok, err := db.ApplyTaskTransition(&TaskTransition{TaskID: "t-1", SeenSeq: 2, State: "working", At: at, NewID: newID}); err != nil || !ok {
		t.Fatalf("ApplyTaskTransition = %v, %v", ok, err)
	}
	if due, err := db.ListDuePushDeliveries(at.Add(time.Hour)); err != nil || len(due) != 0 || *calls != 0 {
		t.Fatalf("deliveries = %+v, %v after %d ids; want none", due, err, *calls)
	}
}

func TestApplyTaskTransition_StaleSeqWritesNothing(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	seedTransitionTask(t, db, "client", "agent", at, "p-1")
	newID, calls := seqIDs("d-")
	seq, ok, err := db.ApplyTaskTransition(&TaskTransition{
		TaskID: "t-1", SeenSeq: 1, State: "completed", At: at,
		Notices: []TaskNotice{notice("client", "m-n1", at)}, Push: true, NewID: newID,
	})
	if err != nil || ok || seq != 0 {
		t.Fatalf("ApplyTaskTransition on a stale seq = %d, %v, %v; want 0, false, nil", seq, ok, err)
	}
	if got, err := db.GetTask("t-1"); err != nil || got.State != "working" || got.StateSeq != 2 {
		t.Fatalf("task = %+v, %v; want working at seq 2", got, err)
	}
	if pending, err := db.ListPendingTaskNotifications("client"); err != nil || len(pending) != 0 {
		t.Fatalf("pending = %+v, %v; want none", pending, err)
	}
	if _, err := db.GetMessage("m-n1"); err == nil {
		t.Fatal("a stale transition stored its notification message")
	}
	if due, err := db.ListDuePushDeliveries(at.Add(time.Hour)); err != nil || len(due) != 0 || *calls != 0 {
		t.Fatalf("deliveries = %+v, %v after %d ids; want none", due, err, *calls)
	}
}

// A cancel notifies the client and the agent; one session can be both.
func TestApplyTaskTransition_SelfSessionCancelWritesOneRow(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	seedTransitionTask(t, db, "solo", "solo", at)
	if _, ok, err := db.ApplyTaskTransition(&TaskTransition{
		TaskID: "t-1", SeenSeq: 2, State: "canceled", At: at,
		Notices: []TaskNotice{notice("solo", "m-client", at), notice("solo", "m-agent", at)},
	}); err != nil || !ok {
		t.Fatalf("ApplyTaskTransition = %v, %v", ok, err)
	}
	pending, err := db.ListPendingTaskNotifications("solo")
	if err != nil || len(pending) != 1 || pending[0].MessageID != "m-client" {
		t.Fatalf("pending = %+v, %v; want one row for m-client", pending, err)
	}
	if _, err := db.GetMessage("m-agent"); err == nil {
		t.Fatal("the second notice to the same session stored a message no row points at")
	}
}

func TestApplyTaskTransition_SkipsANoticeToADeletedSession(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	seedTransitionTask(t, db, "", "agent", at)
	if _, ok, err := db.ApplyTaskTransition(&TaskTransition{
		TaskID: "t-1", SeenSeq: 2, State: "completed", At: at,
		Notices: []TaskNotice{notice("gone", "m-gone", at)},
	}); err != nil || !ok {
		t.Fatalf("ApplyTaskTransition = %v, %v", ok, err)
	}
	if pending, err := db.ListPendingTaskNotifications("gone"); err != nil || len(pending) != 0 {
		t.Fatalf("pending = %+v, %v; want no row for a deleted session", pending, err)
	}
	if _, err := db.GetMessage("m-gone"); err == nil {
		t.Fatal("stored a notice for a deleted session")
	}
}

func TestApplyTaskTransition_KeepsANoticeInTheDeleteUndoWindow(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	seedTransitionTask(t, db, "", "agent", at)
	if err := db.SetMeta(PendingDeleteSweepMetaPrefix+"undoable", "owner"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.ApplyTaskTransition(&TaskTransition{
		TaskID: "t-1", SeenSeq: 2, State: "completed", At: at,
		Notices: []TaskNotice{notice("undoable", "m-undo", at)},
	}); err != nil || !ok {
		t.Fatalf("ApplyTaskTransition = %v, %v", ok, err)
	}
	if pending, err := db.ListPendingTaskNotifications("undoable"); err != nil || len(pending) != 1 {
		t.Fatalf("pending = %+v, %v; want the row kept while the delete can be undone", pending, err)
	}
}

func TestApplyTaskTransition_BusyRetryReplaysTheWholeTransaction(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	db := openSingleConnDB(t, dbPath)
	if err := db.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	at := time.UnixMilli(1_780_000_000_000)
	seedTransitionTask(t, db, "client", "agent", at, "p-1")

	lockHeld := briefWriteLock(t, dbPath, 80*time.Millisecond)
	newID, _ := seqIDs("d-")
	if _, ok, err := db.ApplyTaskTransition(&TaskTransition{
		TaskID: "t-1", SeenSeq: 2, State: "completed", At: at,
		Notices: []TaskNotice{notice("client", "m-n1", at)}, Push: true, NewID: newID,
	}); err != nil || !ok {
		t.Fatalf("ApplyTaskTransition under contention = %v, %v", ok, err)
	}
	<-lockHeld
	if pending, err := db.ListPendingTaskNotifications("client"); err != nil || len(pending) != 1 {
		t.Fatalf("pending = %+v, %v; want one row", pending, err)
	}
	if due, err := db.ListDuePushDeliveries(at.Add(time.Hour)); err != nil || len(due) != 1 {
		t.Fatalf("deliveries = %+v, %v; want one row", due, err)
	}
}

func TestInsertMessageWithTask_WritesContextMessageAndTask(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	m := &MessageRow{ID: "m-1", Kind: MessageKindMessage, Role: MessageRoleUser, FromSession: "client", ToSession: "agent", ContextID: "ctx-1", Text: "run tests", CreatedAt: at, UpdatedAt: at}
	task := &TaskRow{ID: "t-1", ContextID: "ctx-1", State: "submitted", CreatedByMessageID: "m-1", AgentSession: "agent", ClientSession: "client", CreatedAt: at, UpdatedAt: at}
	targets := []PushTargetRow{{ID: "p-1", TaskID: "t-1", ArgvJSON: []byte(`["/bin/push"]`), CreatedAt: at}}
	if err := db.InsertMessageWithTask(m, task, targets); err != nil {
		t.Fatalf("InsertMessageWithTask: %v", err)
	}
	if got, err := db.ListPushTargets("t-1"); err != nil || !reflect.DeepEqual(got, targets) {
		t.Fatalf("ListPushTargets = %+v, %v; want %+v", got, err, targets)
	}
	if ok, err := db.ContextExists("ctx-1"); err != nil || !ok {
		t.Fatalf("ContextExists = %v, %v", ok, err)
	}
	if _, err := db.GetMessage("m-1"); err != nil {
		t.Fatalf("GetMessage: %v", err)
	}
	if got, err := db.GetTask("t-1"); err != nil || got.CreatedByMessageID != "m-1" {
		t.Fatalf("GetTask = %+v, %v", got, err)
	}
	if err := db.InsertMessageWithTask(m, task, targets); err != nil {
		t.Fatalf("repeated InsertMessageWithTask: %v", err)
	}
}

func TestInsertMessageWithTask_PlainSendWritesTheMessageAlone(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	if err := db.InsertMessageWithTask(&MessageRow{ID: "m-1", Kind: MessageKindMessage, Role: MessageRoleUser, Text: "hi", CreatedAt: at, UpdatedAt: at}, nil, nil); err != nil {
		t.Fatalf("InsertMessageWithTask: %v", err)
	}
	if _, err := db.GetMessage("m-1"); err != nil {
		t.Fatalf("GetMessage: %v", err)
	}
	if ok, err := db.ContextExists(""); err != nil || ok {
		t.Fatalf("a plain send stored an empty context: %v, %v", ok, err)
	}
}

func TestInsertMessageWithTask_BadRoleWritesNothing(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	m := &MessageRow{ID: "m-1", Kind: MessageKindMessage, Role: "system", ContextID: "ctx-1", CreatedAt: at, UpdatedAt: at}
	task := &TaskRow{ID: "t-1", ContextID: "ctx-1", State: "submitted", AgentSession: "agent", CreatedAt: at, UpdatedAt: at}
	if err := db.InsertMessageWithTask(m, task, []PushTargetRow{{ID: "p-1", TaskID: "t-1", ArgvJSON: []byte(`["/bin/push"]`), CreatedAt: at}}); err == nil {
		t.Fatal("InsertMessageWithTask with role system returned no error")
	}
	if got, _ := db.ListPushTargets("t-1"); len(got) != 0 {
		t.Fatalf("a refused message left push targets behind: %+v", got)
	}
	if ok, _ := db.ContextExists("ctx-1"); ok {
		t.Fatal("a refused message left its context behind")
	}
	if _, err := db.GetTask("t-1"); err == nil {
		t.Fatal("a refused message left its task behind")
	}
}

func TestInsertMessageWithTask_TargetsWithoutATaskAreRefused(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	m := &MessageRow{ID: "m-1", Kind: MessageKindMessage, Role: MessageRoleUser, Text: "hi", CreatedAt: at, UpdatedAt: at}
	if err := db.InsertMessageWithTask(m, nil, []PushTargetRow{{ID: "p-1", TaskID: "t-1", ArgvJSON: []byte(`["/bin/push"]`), CreatedAt: at}}); err == nil {
		t.Fatal("InsertMessageWithTask with targets and no task returned no error")
	}
	if _, err := db.GetMessage("m-1"); err == nil {
		t.Fatal("a refused send stored its message")
	}
}
