package statedb

import (
	"reflect"
	"testing"
	"time"
)

func TestMessagingMigrate_CreatesPushTables(t *testing.T) {
	assertSchemaStableAcrossMigrate(t, map[string][]string{
		"push_targets":    {"idx_push_targets_task", "push_targets"},
		"push_deliveries": {"idx_push_deliveries_due", "idx_push_deliveries_target_seq", "push_deliveries"},
	})
}

func TestPushDeliveries_OneRowPerTargetAndStateChange(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	if err := db.InsertPushTarget(&PushTargetRow{ID: "p-1", TaskID: "t-1", ArgvJSON: []byte(`["/bin/push"]`), CreatedAt: at}); err != nil {
		t.Fatalf("InsertPushTarget: %v", err)
	}
	targets, err := db.ListPushTargets("t-1")
	if err != nil || len(targets) != 1 || string(targets[0].ArgvJSON) != `["/bin/push"]` {
		t.Fatalf("ListPushTargets = %+v, %v", targets, err)
	}
	d := &PushDeliveryRow{ID: "d-1", PushTargetID: "p-1", StateSeq: 2, TaskState: "input_required", Status: DeliveryPending, FirstAttemptAt: at, NextAttemptAt: at}
	created, err := db.EnsurePushDelivery(d)
	if err != nil || !created {
		t.Fatalf("EnsurePushDelivery first = %v, %v", created, err)
	}
	dup := *d
	dup.ID = "d-2"
	created, err = db.EnsurePushDelivery(&dup)
	if err != nil || created {
		t.Fatalf("EnsurePushDelivery for the same target and state change = %v, %v; want no new row", created, err)
	}
	again := *d
	again.ID, again.StateSeq = "d-3", 4
	created, err = db.EnsurePushDelivery(&again)
	if err != nil || !created {
		t.Fatalf("EnsurePushDelivery for the same state reached again = %v, %v; want a new row", created, err)
	}
	if err := db.RecordPushAttempt("d-3", DeliveryDelivered, time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	next := at.Add(30 * time.Second)
	if err := db.RecordPushAttempt("d-1", DeliveryPending, next, "exit status 1"); err != nil {
		t.Fatalf("RecordPushAttempt: %v", err)
	}
	due, err := db.ListDuePushDeliveries(next)
	if err != nil {
		t.Fatalf("ListDuePushDeliveries: %v", err)
	}
	want := *d
	want.Attempts, want.NextAttemptAt, want.LastError = 1, next, "exit status 1"
	if len(due) != 1 || !reflect.DeepEqual(due[0], want) {
		t.Fatalf("due = %+v, want one %+v", due, want)
	}
	if due, _ := db.ListDuePushDeliveries(next.Add(-time.Millisecond)); len(due) != 0 {
		t.Fatalf("a delivery not yet due was listed: %+v", due)
	}
	if err := db.RecordPushAttempt("d-1", DeliveryDelivered, time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	if due, _ := db.ListDuePushDeliveries(next.Add(time.Hour)); len(due) != 0 {
		t.Fatalf("a delivered row is still due: %+v", due)
	}
}
