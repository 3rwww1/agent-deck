package statedb

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestMessagingMigrate_CreatesTaskTables(t *testing.T) {
	assertSchemaStableAcrossMigrate(t, map[string][]string{
		"tasks":              {"idx_tasks_agent_state", "idx_tasks_client", "idx_tasks_eta_due", "tasks"},
		"task_artifacts":     {"idx_task_artifacts_task", "task_artifacts"},
		"task_notifications": {"idx_task_notifications_due", "idx_task_notifications_recipient", "task_notifications"},
	})
}

func TestTasks_InsertReadAndUpdateState(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	eta := at.Add(30 * time.Minute)
	task := &TaskRow{
		ID: "t-1", ContextID: "ctx-1", State: "submitted", CreatedByMessageID: "m-1",
		AgentSession: "agent", ClientSession: "client", ETA: eta, CreatedAt: at, UpdatedAt: at,
	}
	if err := db.InsertTask(task); err != nil {
		t.Fatalf("InsertTask: %v", err)
	}
	later := at.Add(time.Minute)
	seq, ok, err := db.ApplyTaskTransition(&TaskTransition{TaskID: "t-1", SeenSeq: 0, State: "failed", Reason: "agent session deleted", At: later})
	if err != nil || !ok {
		t.Fatalf("ApplyTaskTransition = %v, %v; want true, nil", ok, err)
	}
	if seq != 1 {
		t.Fatalf("ApplyTaskTransition seq = %d, want 1", seq)
	}
	got, err := db.GetTask("t-1")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	want := *task
	want.State, want.StateSeq, want.StateReason, want.UpdatedAt = "failed", 1, "agent session deleted", later
	want.ETANotifiedAt = later
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("GetTask = %+v, want %+v", *got, want)
	}
}

// Notification and delivery rows key on the seq, since a state can repeat.
func TestTasks_StateSeqGrowsOnEveryChange(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	if err := db.InsertTask(&TaskRow{ID: "t-1", State: "submitted", AgentSession: "agent", CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	var seqs []int64
	var seen int64
	for _, state := range []string{"working", "input_required", "working", "input_required"} {
		seq, ok, err := db.ApplyTaskTransition(&TaskTransition{TaskID: "t-1", SeenSeq: seen, State: state, At: at})
		if err != nil || !ok {
			t.Fatalf("ApplyTaskTransition %s = %v, %v", state, ok, err)
		}
		seqs, seen = append(seqs, seq), seq
	}
	if want := []int64{1, 2, 3, 4}; !reflect.DeepEqual(seqs, want) {
		t.Fatalf("state seqs = %v, want %v", seqs, want)
	}
	if _, ok, err := db.ApplyTaskTransition(&TaskTransition{TaskID: "t-missing", State: "working", At: at}); err != nil || ok {
		t.Fatalf("ApplyTaskTransition on a missing task = %v, %v; want false, nil", ok, err)
	}
}

// Two terminal reports that read the same state: only the first may apply.
func TestTasks_TransitionIsCompareAndSet(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	if err := db.InsertTask(&TaskRow{ID: "t-1", State: "working", StateSeq: 2, AgentSession: "agent", CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	applied := 0
	for _, state := range []string{"completed", "failed"} {
		_, ok, err := db.ApplyTaskTransition(&TaskTransition{TaskID: "t-1", SeenSeq: 2, State: state, At: at})
		if err != nil {
			t.Fatalf("ApplyTaskTransition %s: %v", state, err)
		}
		if ok {
			applied++
		}
	}
	if applied != 1 {
		t.Fatalf("updates applied on one read = %d, want 1", applied)
	}
	got, err := db.GetTask("t-1")
	if err != nil || got.State != "completed" || got.StateSeq != 3 {
		t.Fatalf("task = %+v, %v; want completed at seq 3", got, err)
	}
}

func TestTasks_NoETAReadsAsZeroTime(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	if err := db.InsertTask(&TaskRow{ID: "t-1", State: "submitted", AgentSession: "agent", CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetTask("t-1")
	if err != nil {
		t.Fatal(err)
	}
	if !got.ETA.IsZero() || !got.ETANotifiedAt.IsZero() {
		t.Fatalf("ETA = %v, ETANotifiedAt = %v; want both zero", got.ETA, got.ETANotifiedAt)
	}
}

func artifact(id string, inline int, at time.Time) TaskArtifactRow {
	return TaskArtifactRow{ID: id, TaskID: "t-1", Name: id, PartsJSON: []byte(`[{"text":"x"}]`), InlineBytes: inline, CreatedAt: at}
}

func TestApplyTaskTransition_WritesArtifactsAndHistoryWithTheChange(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	if err := db.InsertTask(&TaskRow{ID: "t-1", State: "working", StateSeq: 1, AgentSession: "agent", ClientSession: "client", CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	question := &MessageRow{ID: "m-q", Kind: MessageKindMessage, Role: MessageRoleAgent, FromSession: "agent", ToSession: "client", TaskID: "t-1", Text: "which branch?", CreatedAt: at, UpdatedAt: at}
	if _, ok, err := db.ApplyTaskTransition(&TaskTransition{TaskID: "t-1", SeenSeq: 1, State: "input_required", At: at, HistoryMessage: question}); err != nil || !ok {
		t.Fatalf("ApplyTaskTransition input_required = %v, %v", ok, err)
	}
	if m, err := db.GetMessage("m-q"); err != nil || m.Text != "which branch?" {
		t.Fatalf("history message = %+v, %v", m, err)
	}
	if _, ok, err := db.ApplyTaskTransition(&TaskTransition{
		TaskID: "t-1", SeenSeq: 2, State: "completed", At: at,
		Artifacts: []TaskArtifactRow{artifact("a-1", 2, at), artifact("a-2", 3, at)},
	}); err != nil || !ok {
		t.Fatalf("ApplyTaskTransition completed = %v, %v", ok, err)
	}
	got, err := db.ListTaskArtifacts("t-1")
	if err != nil || len(got) != 2 || got[0].ID != "a-1" {
		t.Fatalf("ListTaskArtifacts = %+v, %v", got, err)
	}
	if n, err := db.TaskInlineBytes("t-1"); err != nil || n != 5 {
		t.Fatalf("TaskInlineBytes = %d, %v; want 5", n, err)
	}
}

// A losing terminal report must attach nothing, and a refused question must leave no message.
func TestApplyTaskTransition_LosingMoveWritesNoArtifactOrHistory(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	if err := db.InsertTask(&TaskRow{ID: "t-1", State: "working", StateSeq: 2, AgentSession: "agent", CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	question := &MessageRow{ID: "m-q", Kind: MessageKindMessage, Role: MessageRoleAgent, TaskID: "t-1", Text: "?", CreatedAt: at, UpdatedAt: at}
	if _, ok, err := db.ApplyTaskTransition(&TaskTransition{
		TaskID: "t-1", SeenSeq: 1, State: "input_required", At: at,
		Artifacts: []TaskArtifactRow{artifact("a-1", 2, at)}, HistoryMessage: question,
	}); err != nil || ok {
		t.Fatalf("ApplyTaskTransition on a stale seq = %v, %v; want false, nil", ok, err)
	}
	if got, err := db.ListTaskArtifacts("t-1"); err != nil || len(got) != 0 {
		t.Fatalf("artifacts after a lost move = %+v, %v; want none", got, err)
	}
	if _, err := db.GetMessage("m-q"); err == nil {
		t.Fatal("a lost move stored its history message")
	}
}

func TestApplyTaskTransition_ArtifactsPastTheLimitWriteNothing(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	if err := db.InsertTask(&TaskRow{ID: "t-1", State: "working", StateSeq: 1, AgentSession: "agent", CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.ApplyTaskTransition(&TaskTransition{
		TaskID: "t-1", SeenSeq: 1, State: "input_required", At: at,
		Artifacts: []TaskArtifactRow{artifact("a-1", MaxTaskInlineBytes-10, at)},
	}); err != nil || !ok {
		t.Fatalf("ApplyTaskTransition under the limit = %v, %v", ok, err)
	}
	_, ok, err := db.ApplyTaskTransition(&TaskTransition{
		TaskID: "t-1", SeenSeq: 2, State: "completed", At: at,
		Artifacts:      []TaskArtifactRow{artifact("a-2", 6, at), artifact("a-3", 5, at)},
		HistoryMessage: &MessageRow{ID: "m-h", Kind: MessageKindMessage, Role: MessageRoleAgent, TaskID: "t-1", CreatedAt: at, UpdatedAt: at},
	})
	var tooLarge *ArtifactsTooLargeError
	if !errors.As(err, &tooLarge) || ok {
		t.Fatalf("ApplyTaskTransition past the limit = %v, %v; want *ArtifactsTooLargeError", ok, err)
	}
	if want := (ArtifactsTooLargeError{TaskID: "t-1", InlineBytes: MaxTaskInlineBytes + 1, Limit: MaxTaskInlineBytes}); *tooLarge != want {
		t.Fatalf("error = %+v, want %+v", *tooLarge, want)
	}
	if got, err := db.GetTask("t-1"); err != nil || got.State != "input_required" || got.StateSeq != 2 {
		t.Fatalf("task = %+v, %v; want input_required at seq 2", got, err)
	}
	if n, err := db.TaskInlineBytes("t-1"); err != nil || n != MaxTaskInlineBytes-10 {
		t.Fatalf("TaskInlineBytes = %d, %v; want only the first artifact", n, err)
	}
	if _, err := db.GetMessage("m-h"); err == nil {
		t.Fatal("a refused artifact set stored its history message")
	}
	if _, ok, err := db.ApplyTaskTransition(&TaskTransition{
		TaskID: "t-1", SeenSeq: 2, State: "completed", At: at,
		Artifacts: []TaskArtifactRow{artifact("a-2", 10, at)},
	}); err != nil || !ok {
		t.Fatalf("ApplyTaskTransition at exactly the limit = %v, %v", ok, err)
	}
}

// A task that ends before its ETA owes no ETA message and must leave the ETA scan.
func TestApplyTaskTransition_TerminalMoveSettlesTheETA(t *testing.T) {
	at := time.UnixMilli(1_780_000_000_000)
	later := at.Add(time.Minute)
	for _, tc := range []struct {
		name, state string
		notified    time.Time
		want        time.Time
	}{
		{"terminal move sets it", "completed", time.Time{}, later},
		{"rejected counts as terminal", "rejected", time.Time{}, later},
		{"open move leaves it unset", "input_required", time.Time{}, time.Time{}},
		{"terminal move keeps a sent notice", "failed", at, at},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestDB(t)
			if err := db.InsertTask(&TaskRow{ID: "t-1", State: "working", StateSeq: 1, AgentSession: "agent", ETA: at.Add(time.Hour), ETANotifiedAt: tc.notified, CreatedAt: at, UpdatedAt: at}); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := db.ApplyTaskTransition(&TaskTransition{TaskID: "t-1", SeenSeq: 1, State: tc.state, At: later}); err != nil || !ok {
				t.Fatalf("ApplyTaskTransition = %v, %v", ok, err)
			}
			got, err := db.GetTask("t-1")
			if err != nil || !got.ETANotifiedAt.Equal(tc.want) {
				t.Fatalf("ETANotifiedAt = %v, %v; want %v", got.ETANotifiedAt, err, tc.want)
			}
		})
	}
}

// The command that changed the state reaches its own fresh rows inside their lease.
func TestTaskNotifications_ListPendingForTaskReadsOneStateChange(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	lease := at.Add(DeliveryLease)
	for _, n := range []TaskNotificationRow{
		{TaskID: "t-1", RecipientSession: "client", StateSeq: 3, TaskState: "canceled", Status: NotificationPending, NextAttemptAt: lease, CreatedAt: at},
		{TaskID: "t-1", RecipientSession: "agent", StateSeq: 3, TaskState: "canceled", Status: NotificationPending, NextAttemptAt: lease, CreatedAt: at},
		{TaskID: "t-1", RecipientSession: "client", StateSeq: 2, TaskState: "input_required", Status: NotificationPending, NextAttemptAt: lease, CreatedAt: at},
		{TaskID: "t-2", RecipientSession: "client", StateSeq: 3, TaskState: "failed", Status: NotificationPending, NextAttemptAt: lease, CreatedAt: at},
	} {
		if err := db.InsertTaskNotification(&n); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.MarkTaskNotificationDelivered("t-1", "agent", 3); err != nil {
		t.Fatal(err)
	}
	got, err := db.ListPendingTaskNotificationsForTask("t-1", 3)
	if err != nil || len(got) != 1 || got[0].RecipientSession != "client" || got[0].StateSeq != 3 {
		t.Fatalf("ListPendingTaskNotificationsForTask = %+v, %v; want the client row of seq 3", got, err)
	}
}

func TestTaskNotifications_RepeatedInsertIsANoOp(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	n := &TaskNotificationRow{TaskID: "t-1", RecipientSession: "client", StateSeq: 3, TaskState: "completed", Status: NotificationPending, CreatedAt: at}
	for i := 0; i < 2; i++ {
		if err := db.InsertTaskNotification(n); err != nil {
			t.Fatalf("InsertTaskNotification #%d: %v", i+1, err)
		}
	}
	got, err := db.ListPendingTaskNotifications("client")
	if err != nil {
		t.Fatalf("ListPendingTaskNotifications: %v", err)
	}
	if len(got) != 1 || !reflect.DeepEqual(got[0], *n) {
		t.Fatalf("pending = %+v, want one %+v", got, *n)
	}
	if err := db.MarkTaskNotificationDelivered("t-1", "client", 3); err != nil {
		t.Fatalf("MarkTaskNotificationDelivered: %v", err)
	}
	if got, err := db.ListPendingTaskNotifications("client"); err != nil || len(got) != 0 {
		t.Fatalf("pending after delivered = %+v, %v", got, err)
	}
	if err := db.InsertTaskNotification(n); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.ListPendingTaskNotifications("client"); len(got) != 0 {
		t.Fatalf("a repeated insert re-opened a delivered row: %+v", got)
	}
}

func TestTaskNotifications_SameStateTwiceGetsTwoRows(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	first := TaskNotificationRow{TaskID: "t-1", RecipientSession: "client", StateSeq: 2, TaskState: "input_required", Status: NotificationPending, CreatedAt: at}
	second := first
	second.StateSeq, second.CreatedAt = 4, at.Add(time.Second)
	for _, n := range []TaskNotificationRow{second, first} {
		if err := db.InsertTaskNotification(&n); err != nil {
			t.Fatalf("InsertTaskNotification seq %d: %v", n.StateSeq, err)
		}
	}
	got, err := db.ListPendingTaskNotifications("client")
	if err != nil {
		t.Fatalf("ListPendingTaskNotifications: %v", err)
	}
	if want := []TaskNotificationRow{first, second}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pending = %+v, want %+v", got, want)
	}
}

func TestTaskNotifications_NewRowHasNoAttempts(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	n := &TaskNotificationRow{TaskID: "t-1", RecipientSession: "client", StateSeq: 1, TaskState: "completed", Status: NotificationPending, CreatedAt: at}
	if err := db.InsertTaskNotification(n); err != nil {
		t.Fatal(err)
	}
	got, err := db.ListPendingTaskNotifications("client")
	if err != nil || len(got) != 1 {
		t.Fatalf("pending = %+v, %v", got, err)
	}
	if got[0].Attempts != 0 || !got[0].NextAttemptAt.IsZero() {
		t.Fatalf("new row Attempts = %d, NextAttemptAt = %v; want 0 and zero", got[0].Attempts, got[0].NextAttemptAt)
	}
	if due, err := db.ListDueTaskNotifications(at.Add(time.Hour)); err != nil || len(due) != 0 {
		t.Fatalf("a row with no next attempt is due: %+v, %v", due, err)
	}
}

func TestTaskNotifications_ClaimIsCompareAndSet(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	lease := at.Add(30 * time.Second)
	for _, n := range []TaskNotificationRow{
		{TaskID: "t-1", RecipientSession: "client", StateSeq: 1, TaskState: "completed", Status: NotificationPending, NextAttemptAt: lease, CreatedAt: at},
		{TaskID: "t-2", RecipientSession: "client", StateSeq: 1, TaskState: "failed", Status: NotificationPending, CreatedAt: at},
	} {
		if err := db.InsertTaskNotification(&n); err != nil {
			t.Fatal(err)
		}
	}
	due, err := db.ListDueTaskNotifications(lease)
	if err != nil || len(due) != 1 || due[0].TaskID != "t-1" {
		t.Fatalf("due at the insert lease = %+v, %v; want t-1", due, err)
	}
	// Two drains read the same due row; only one may push it.
	next := lease.Add(time.Minute)
	claims := 0
	for i := 0; i < 2; i++ {
		ok, err := db.ClaimTaskNotification("t-1", "client", 1, due[0].Attempts, next)
		if err != nil {
			t.Fatalf("ClaimTaskNotification #%d: %v", i+1, err)
		}
		if ok {
			claims++
		}
	}
	if claims != 1 {
		t.Fatalf("claims on one read = %d, want 1", claims)
	}
	if ok, err := db.ClaimTaskNotification("t-1", "client", 9, 0, next); err != nil || ok {
		t.Fatalf("claim of a missing row = %v, %v; want false, nil", ok, err)
	}
	if due, err := db.ListDueTaskNotifications(next.Add(-time.Millisecond)); err != nil || len(due) != 0 {
		t.Fatalf("due before the next attempt = %+v, %v", due, err)
	}
	due, err = db.ListDueTaskNotifications(next)
	if err != nil || len(due) != 1 || due[0].Attempts != 1 || !due[0].NextAttemptAt.Equal(next) {
		t.Fatalf("due at the next attempt = %+v, %v; want t-1 with 1 attempt", due, err)
	}
	if err := db.MarkTaskNotificationDelivered("t-1", "client", 1); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.ClaimTaskNotification("t-1", "client", 1, 1, next); err != nil || ok {
		t.Fatalf("claim of a delivered row = %v, %v; want false, nil", ok, err)
	}
	if due, err := db.ListDueTaskNotifications(next); err != nil || len(due) != 0 {
		t.Fatalf("a delivered row is due: %+v, %v", due, err)
	}
	pending, err := db.ListPendingTaskNotifications("client")
	if err != nil || len(pending) != 1 || pending[0].TaskID != "t-2" {
		t.Fatalf("pending after one delivery = %+v, %v; want t-2 only", pending, err)
	}
}

func TestTaskNotifications_RetryKeepsTheFirstMessageID(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	first := &TaskNotificationRow{TaskID: "t-1", RecipientSession: "client", StateSeq: 1, MessageID: "01MSG-A", TaskState: "completed", Status: NotificationPending, CreatedAt: at}
	if err := db.InsertTaskNotification(first); err != nil {
		t.Fatal(err)
	}
	repeat := *first
	repeat.MessageID = "01MSG-B"
	if err := db.InsertTaskNotification(&repeat); err != nil {
		t.Fatal(err)
	}
	got, err := db.ListPendingTaskNotifications("client")
	if err != nil || len(got) != 1 || got[0].MessageID != "01MSG-A" {
		t.Fatalf("pending = %+v, %v; want one row with message 01MSG-A", got, err)
	}
}

// A push that lands after its row was abandoned must not reopen it as delivered.
func TestTaskNotifications_MarkDeliveredClosesOnlyAPendingRow(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	n := &TaskNotificationRow{TaskID: "t-1", RecipientSession: "client", StateSeq: 1, TaskState: "completed", Status: NotificationPending, CreatedAt: at}
	if err := db.InsertTaskNotification(n); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`UPDATE task_notifications SET status = ? WHERE task_id = ?`, NotificationAbandoned, "t-1"); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkTaskNotificationDelivered("t-1", "client", 1); err != nil {
		t.Fatalf("MarkTaskNotificationDelivered: %v", err)
	}
	var status string
	if err := db.db.QueryRow(`SELECT status FROM task_notifications WHERE task_id = ?`, "t-1").Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != NotificationAbandoned {
		t.Fatalf("status = %q, want %q", status, NotificationAbandoned)
	}
}

func TestTaskNotifications_RecordResultIsCompareAndSetOnAPendingRow(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	n := &TaskNotificationRow{TaskID: "t-1", RecipientSession: "client", StateSeq: 1, TaskState: "completed", Status: NotificationPending, CreatedAt: at}
	if err := db.InsertTaskNotification(n); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.ClaimTaskNotification("t-1", "client", 1, 0, at.Add(30*time.Second)); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	next := at.Add(time.Minute)
	if ok, err := db.RecordTaskNotificationResult("t-1", "client", 1, 0, NotificationPending, next); err != nil || ok {
		t.Fatalf("record on a stale attempt count = %v, %v; want false, nil", ok, err)
	}
	if ok, err := db.RecordTaskNotificationResult("t-1", "client", 1, 1, NotificationPending, next); err != nil || !ok {
		t.Fatalf("record on the claimed attempt = %v, %v; want true, nil", ok, err)
	}
	due, err := db.ListDueTaskNotifications(next)
	if err != nil || len(due) != 1 || !due[0].NextAttemptAt.Equal(next) || due[0].Attempts != 1 {
		t.Fatalf("due after the record = %+v, %v", due, err)
	}
	if ok, err := db.RecordTaskNotificationResult("t-1", "client", 1, 1, NotificationPending, time.Time{}); err != nil || !ok {
		t.Fatalf("park = %v, %v", ok, err)
	}
	if due, err := db.ListDueTaskNotifications(next.Add(time.Hour)); err != nil || len(due) != 0 {
		t.Fatalf("a parked row is due: %+v, %v", due, err)
	}
	if err := db.MarkTaskNotificationDelivered("t-1", "client", 1); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.RecordTaskNotificationResult("t-1", "client", 1, 1, NotificationAbandoned, time.Time{}); err != nil || ok {
		t.Fatalf("record on a delivered row = %v, %v; want false, nil", ok, err)
	}
}
