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
	if err := db.InsertTask(&TaskRow{ID: "t-1", State: "working", StateSeq: 1, AgentSession: "agent", CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.AddPushTarget(&PushTargetRow{ID: "p-1", TaskID: "t-1", ArgvJSON: []byte(`["/bin/push"]`), CreatedAt: at}, 1); err != nil || !ok {
		t.Fatalf("AddPushTarget = %v, %v", ok, err)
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
	if ok, err := db.ClaimPushDelivery("d-3", 0, at); err != nil || !ok {
		t.Fatalf("ClaimPushDelivery d-3 = %v, %v", ok, err)
	}
	if ok, err := db.RecordPushResult("d-3", 1, DeliveryDelivered, time.Time{}, ""); err != nil || !ok {
		t.Fatalf("RecordPushResult d-3 = %v, %v", ok, err)
	}
	next := at.Add(30 * time.Second)
	if ok, err := db.ClaimPushDelivery("d-1", 0, at); err != nil || !ok {
		t.Fatalf("ClaimPushDelivery d-1 = %v, %v", ok, err)
	}
	if ok, err := db.RecordPushResult("d-1", 1, DeliveryPending, next, "exit status 1"); err != nil || !ok {
		t.Fatalf("RecordPushResult d-1 = %v, %v", ok, err)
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
	if ok, err := db.ClaimPushDelivery("d-1", 1, next); err != nil || !ok {
		t.Fatalf("ClaimPushDelivery d-1 retry = %v, %v", ok, err)
	}
	if ok, err := db.RecordPushResult("d-1", 2, DeliveryDelivered, time.Time{}, ""); err != nil || !ok {
		t.Fatalf("RecordPushResult d-1 retry = %v, %v", ok, err)
	}
	if due, _ := db.ListDuePushDeliveries(next.Add(time.Hour)); len(due) != 0 {
		t.Fatalf("a delivered row is still due: %+v", due)
	}
}

func TestPushDeliveries_ClaimIsCompareAndSet(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	lease := at.Add(30 * time.Second)
	d := &PushDeliveryRow{ID: "d-1", PushTargetID: "p-1", StateSeq: 1, TaskState: "completed", Status: DeliveryPending, FirstAttemptAt: at, NextAttemptAt: lease}
	if _, err := db.EnsurePushDelivery(d); err != nil {
		t.Fatal(err)
	}
	// Two drains read the same due row; only one may run the command.
	next := lease.Add(time.Minute)
	claims := 0
	for i := 0; i < 2; i++ {
		ok, err := db.ClaimPushDelivery("d-1", 0, lease)
		if err != nil {
			t.Fatalf("ClaimPushDelivery #%d: %v", i+1, err)
		}
		if ok {
			claims++
		}
	}
	if claims != 1 {
		t.Fatalf("claims on one read = %d, want 1", claims)
	}
	if ok, err := db.ClaimPushDelivery("missing", 0, lease); err != nil || ok {
		t.Fatalf("claim of a missing row = %v, %v; want false, nil", ok, err)
	}
	// A slow owner whose lease ran out must not overwrite the next owner's result.
	if ok, err := db.ClaimPushDelivery("d-1", 1, next); err != nil || !ok {
		t.Fatalf("second claim after the lease = %v, %v", ok, err)
	}
	if ok, err := db.RecordPushResult("d-1", 1, DeliveryPending, next, "stale owner"); err != nil || ok {
		t.Fatalf("stale RecordPushResult = %v, %v; want false, nil", ok, err)
	}
	if ok, err := db.RecordPushResult("d-1", 2, DeliveryDelivered, time.Time{}, ""); err != nil || !ok {
		t.Fatalf("current RecordPushResult = %v, %v", ok, err)
	}
	if ok, err := db.ClaimPushDelivery("d-1", 2, next); err != nil || ok {
		t.Fatalf("claim of a delivered row = %v, %v; want false, nil", ok, err)
	}
}

// The claim lease outlasts the push command timeout, so a running command is never claimed twice.
func TestPushDeliveries_ClaimLeasesTheRowForPushClaimLease(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	d := &PushDeliveryRow{ID: "d-1", PushTargetID: "p-1", StateSeq: 1, TaskState: "completed", Status: DeliveryPending, FirstAttemptAt: at, NextAttemptAt: at}
	if _, err := db.EnsurePushDelivery(d); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.ClaimPushDelivery("d-1", 0, at); err != nil || !ok {
		t.Fatalf("ClaimPushDelivery = %v, %v", ok, err)
	}
	if due, err := db.ListDuePushDeliveries(at.Add(PushClaimLease - time.Millisecond)); err != nil || len(due) != 0 {
		t.Fatalf("due inside the claim lease = %+v, %v; want none", due, err)
	}
	if due, err := db.ListDuePushDeliveries(at.Add(PushClaimLease)); err != nil || len(due) != 1 || !due[0].NextAttemptAt.Equal(at.Add(PushClaimLease)) {
		t.Fatalf("due at the end of the claim lease = %+v, %v; want d-1", due, err)
	}
	if PushClaimLease != 45*time.Second {
		t.Fatalf("PushClaimLease = %v, want 45s", PushClaimLease)
	}
}

// A target added after a state change must not see it, so the add checks the seq it read.
func TestAddPushTarget_InsertsOnlyAtTheSeenSeq(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	if err := db.InsertTask(&TaskRow{ID: "t-1", State: "working", StateSeq: 3, AgentSession: "agent", CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	target := func(id, task string) *PushTargetRow {
		return &PushTargetRow{ID: id, TaskID: task, ArgvJSON: []byte(`["/bin/push"]`), CreatedAt: at}
	}
	if ok, err := db.AddPushTarget(target("p-stale", "t-1"), 2); err != nil || ok {
		t.Fatalf("AddPushTarget on a stale seq = %v, %v; want false, nil", ok, err)
	}
	if ok, err := db.AddPushTarget(target("p-missing", "t-missing"), 0); err != nil || ok {
		t.Fatalf("AddPushTarget on a missing task = %v, %v; want false, nil", ok, err)
	}
	if ok, err := db.AddPushTarget(target("p-1", "t-1"), 3); err != nil || !ok {
		t.Fatalf("AddPushTarget at the current seq = %v, %v; want true, nil", ok, err)
	}
	got, err := db.ListPushTargets("t-1")
	if err != nil || len(got) != 1 || got[0].ID != "p-1" {
		t.Fatalf("ListPushTargets = %+v, %v; want only p-1", got, err)
	}
}

// The command that changed the state starts its own fresh deliveries inside their lease.
func TestPushDeliveries_ListPendingForTaskReadsOneStateChange(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	lease := at.Add(DeliveryLease)
	for _, task := range []string{"t-1", "t-2"} {
		if err := db.InsertTask(&TaskRow{ID: task, State: "working", StateSeq: 1, AgentSession: "agent", CreatedAt: at, UpdatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []PushTargetRow{
		{ID: "p-1", TaskID: "t-1", ArgvJSON: []byte(`["/bin/push"]`), CreatedAt: at},
		{ID: "p-2", TaskID: "t-1", ArgvJSON: []byte(`["/bin/push"]`), CreatedAt: at},
		{ID: "p-3", TaskID: "t-2", ArgvJSON: []byte(`["/bin/push"]`), CreatedAt: at},
	} {
		if ok, err := db.AddPushTarget(&p, 1); err != nil || !ok {
			t.Fatalf("AddPushTarget %s = %v, %v", p.ID, ok, err)
		}
	}
	for _, d := range []PushDeliveryRow{
		{ID: "d-1", PushTargetID: "p-1", StateSeq: 3, TaskState: "completed", Status: DeliveryPending, FirstAttemptAt: at, NextAttemptAt: lease},
		{ID: "d-2", PushTargetID: "p-2", StateSeq: 3, TaskState: "completed", Status: DeliveryPending, FirstAttemptAt: at, NextAttemptAt: lease},
		{ID: "d-3", PushTargetID: "p-1", StateSeq: 2, TaskState: "input_required", Status: DeliveryPending, FirstAttemptAt: at, NextAttemptAt: lease},
		{ID: "d-4", PushTargetID: "p-3", StateSeq: 3, TaskState: "failed", Status: DeliveryPending, FirstAttemptAt: at, NextAttemptAt: lease},
	} {
		if _, err := db.EnsurePushDelivery(&d); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := db.ClaimPushDelivery("d-2", 0, at); err != nil || !ok {
		t.Fatalf("ClaimPushDelivery d-2 = %v, %v", ok, err)
	}
	if ok, err := db.RecordPushResult("d-2", 1, DeliveryDelivered, time.Time{}, ""); err != nil || !ok {
		t.Fatalf("RecordPushResult d-2 = %v, %v", ok, err)
	}
	got, err := db.ListPendingPushDeliveriesForTask("t-1", 3)
	if err != nil || len(got) != 1 || got[0].ID != "d-1" {
		t.Fatalf("ListPendingPushDeliveriesForTask = %+v, %v; want d-1 only", got, err)
	}
}
