package messaging

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/comms"
	"github.com/asheshgoplani/agent-deck/internal/intake"
	"github.com/asheshgoplani/agent-deck/internal/statedb"
)

func (f *sendFixture) notifyEnv() *NotifyEnv { return f.env().notifyEnv() }

type notificationState struct {
	recipient, messageID, status string
	attempts                     int
	next                         sql.NullInt64
}

func (s *testStore) notifications(t *testing.T, taskID string) []notificationState {
	t.Helper()
	rows, err := s.raw.Query(`SELECT recipient_session, message_id, status, attempts, next_attempt_at FROM task_notifications WHERE task_id = ? ORDER BY state_seq, recipient_session`, taskID)
	if err != nil {
		t.Fatalf("list notifications of %s: %v", taskID, err)
	}
	defer rows.Close()
	var out []notificationState
	for rows.Next() {
		var n notificationState
		if err := rows.Scan(&n.recipient, &n.messageID, &n.status, &n.attempts, &n.next); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (s *testStore) notificationMessages(t *testing.T) int {
	t.Helper()
	var n int
	if err := s.raw.QueryRow(`SELECT COUNT(*) FROM messages WHERE kind = ?`, statedb.MessageKindNotification).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func moveTask(t *testing.T, f *sendFixture, id, to string) *TransitionResult {
	t.Helper()
	res, err := Transition(f.store.db, id, to, TransitionOpts{Now: fixedNow, NewID: idGen("01N")})
	if err != nil {
		t.Fatalf("Transition(%s, %s): %v", id, to, err)
	}
	return res
}

func TestTransition_WorkingWritesAndSendsNothing(t *testing.T) {
	f := newSendFixture(t)
	f.store.addTask(t, "t-1", "c-1", "agent-1", "client-1", "submitted")
	res := moveTask(t, f, "t-1", "working")
	if err := NotifyStateChange(context.Background(), f.notifyEnv(), "t-1", res.Seq); err != nil {
		t.Fatalf("NotifyStateChange: %v", err)
	}
	if got := f.store.notifications(t, "t-1"); len(got) != 0 {
		t.Fatalf("notifications after working = %+v", got)
	}
	if n := f.store.notificationMessages(t); n != 0 {
		t.Fatalf("notification messages after working = %d", n)
	}
	if n := f.adapter.count(); n != 0 {
		t.Fatalf("deliveries after working = %d", n)
	}
}

func TestTransition_InterruptedOrTerminalMoveWritesOnePendingRowAndDeliversNothing(t *testing.T) {
	for _, to := range []string{"input_required", "completed", "failed"} {
		t.Run(to, func(t *testing.T) {
			f := newSendFixture(t)
			f.store.addTask(t, "t-1", "c-1", "agent-1", "client-1", "working")
			moveTask(t, f, "t-1", to)
			got := f.store.notifications(t, "t-1")
			if len(got) != 1 || got[0].recipient != "client-1" || got[0].status != statedb.NotificationPending || got[0].attempts != 0 {
				t.Fatalf("notifications = %+v; want one pending row for client-1", got)
			}
			if lease := t0.Add(30 * time.Second).UnixMilli(); !got[0].next.Valid || got[0].next.Int64 != lease {
				t.Fatalf("next_attempt_at = %+v; want the lease %d", got[0].next, lease)
			}
			m, err := f.store.db.GetMessage(got[0].messageID)
			if err != nil || m.Kind != statedb.MessageKindNotification {
				t.Fatalf("notification message = %+v, %v", m, err)
			}
			if n := f.adapter.count(); n != 0 {
				t.Fatalf("Transition delivered %d messages; it only writes", n)
			}
		})
	}
}

func TestNotify_ClaimsSendsAndMarksDelivered(t *testing.T) {
	f := newSendFixture(t)
	f.store.addTask(t, "t-1", "c-1", "agent-1", "client-1", "working")
	res := moveTask(t, f, "t-1", "completed")
	if err := NotifyStateChange(context.Background(), f.notifyEnv(), "t-1", res.Seq); err != nil {
		t.Fatalf("NotifyStateChange: %v", err)
	}
	want := stateNoticeForClient("t-1", "completed", "")
	if len(f.adapter.delivered) != 1 || f.adapter.delivered[0] != want {
		t.Fatalf("delivered %q; want %q", f.adapter.delivered, want)
	}
	got := f.store.notifications(t, "t-1")
	if len(got) != 1 || got[0].status != statedb.NotificationDelivered || got[0].attempts != 1 {
		t.Fatalf("notification after the push = %+v; want delivered on attempt 1", got)
	}
	m, err := f.store.db.GetMessage(got[0].messageID)
	if err != nil || m.Receipt != comms.ReceiptTransportAccepted {
		t.Fatalf("notification receipt = %+v, %v", m, err)
	}
}

func TestNotify_SecondRunOnTheSameAttemptSendsNothing(t *testing.T) {
	f := newSendFixture(t)
	f.store.addTask(t, "t-1", "c-1", "agent-1", "client-1", "working")
	res := moveTask(t, f, "t-1", "completed")
	rows, err := f.store.db.ListPendingTaskNotificationsForTask("t-1", res.Seq)
	if err != nil || len(rows) != 1 {
		t.Fatalf("pending rows = %+v, %v", rows, err)
	}
	f.adapter.receipt = intake.Receipt{State: comms.ReceiptFailed, Detail: "busy"}
	for i := 0; i < 2; i++ {
		if err := Notify(context.Background(), f.notifyEnv(), rows); err != nil {
			t.Fatalf("Notify #%d: %v", i+1, err)
		}
	}
	if n := f.adapter.count(); n != 1 {
		t.Fatalf("deliveries for one read = %d, want 1", n)
	}
}

func TestNotify_RefusedPushLeavesTheRowPendingForTheRetry(t *testing.T) {
	f := newSendFixture(t)
	f.adapter = failedDelivery("socket gone")
	f.store.addTask(t, "t-1", "c-1", "agent-1", "client-1", "working")
	res := moveTask(t, f, "t-1", "failed")
	if err := NotifyStateChange(context.Background(), f.notifyEnv(), "t-1", res.Seq); err != nil {
		t.Fatalf("NotifyStateChange: %v", err)
	}
	got := f.store.notifications(t, "t-1")
	if len(got) != 1 || got[0].status != statedb.NotificationPending || got[0].attempts != 1 {
		t.Fatalf("notification after a refused push = %+v; want pending after 1 attempt", got)
	}
	retry, _ := RetryAt(1, t0)
	if !got[0].next.Valid || got[0].next.Int64 != retry.UnixMilli() {
		t.Fatalf("next_attempt_at = %+v; want the first retry %d", got[0].next, retry.UnixMilli())
	}
}

func TestNotify_StoppedRecipientGetsNoAttempt(t *testing.T) {
	f := newSendFixture(t)
	f.running["client-1"] = false
	f.store.addTask(t, "t-1", "c-1", "agent-1", "client-1", "working")
	res := moveTask(t, f, "t-1", "completed")
	if err := NotifyStateChange(context.Background(), f.notifyEnv(), "t-1", res.Seq); err != nil {
		t.Fatalf("NotifyStateChange: %v", err)
	}
	if n := f.adapter.count(); n != 0 {
		t.Fatalf("deliveries to a stopped session = %d", n)
	}
	got := f.store.notifications(t, "t-1")
	if len(got) != 1 || got[0].status != statedb.NotificationPending || got[0].attempts != 0 {
		t.Fatalf("notification for a stopped session = %+v; want pending and unclaimed", got)
	}
}

func TestNotify_CallerReachesItsOwnRowsInsideTheLease(t *testing.T) {
	f := newSendFixture(t)
	m := &statedb.MessageRow{
		ID: "m-t-1", Kind: statedb.MessageKindMessage, Role: statedb.MessageRoleUser,
		FromSession: "client-1", ToSession: "agent-1", TaskID: "t-1", ContextID: "c-1", Text: "do it",
		CreatedAt: t0, UpdatedAt: t0,
	}
	task := &statedb.TaskRow{
		ID: "t-1", ContextID: "c-1", State: "submitted", CreatedByMessageID: m.ID,
		AgentSession: "agent-1", ClientSession: "client-1", CreatedAt: t0, UpdatedAt: t0,
	}
	target := statedb.PushTargetRow{ID: "p-1", TaskID: "t-1", ArgvJSON: []byte(`["true"]`), CreatedAt: t0}
	if err := f.store.db.InsertMessageWithTask(m, task, []statedb.PushTargetRow{target}); err != nil {
		t.Fatal(err)
	}
	res := moveTask(t, f, "t-1", "completed")
	if due, err := f.store.db.ListDueTaskNotifications(t0); err != nil || len(due) != 0 {
		t.Fatalf("due notifications inside the lease = %+v, %v; want none", due, err)
	}
	if due, err := f.store.db.ListDuePushDeliveries(t0); err != nil || len(due) != 0 {
		t.Fatalf("due push deliveries inside the lease = %+v, %v; want none", due, err)
	}
	pushes, err := f.store.db.ListPendingPushDeliveriesForTask("t-1", res.Seq)
	if err != nil || len(pushes) != 1 || pushes[0].PushTargetID != "p-1" {
		t.Fatalf("pending push deliveries of the move = %+v, %v", pushes, err)
	}
	if err := NotifyStateChange(context.Background(), f.notifyEnv(), "t-1", res.Seq); err != nil {
		t.Fatalf("NotifyStateChange: %v", err)
	}
	if n := f.adapter.count(); n != 1 {
		t.Fatalf("deliveries inside the lease = %d, want 1", n)
	}
}

func TestNotify_MessageNeverJoinsTheTaskHistory(t *testing.T) {
	f := newSendFixture(t)
	f.store.addTask(t, "t-1", "c-1", "agent-1", "client-1", "working")
	res := moveTask(t, f, "t-1", "completed")
	if err := NotifyStateChange(context.Background(), f.notifyEnv(), "t-1", res.Seq); err != nil {
		t.Fatalf("NotifyStateChange: %v", err)
	}
	history, err := f.store.db.ListTaskMessages("t-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range history {
		if m.Kind == statedb.MessageKindNotification {
			t.Fatalf("history holds notification %s", m.ID)
		}
	}
	if n := f.store.notificationMessages(t); n != 1 {
		t.Fatalf("notification messages = %d, want 1", n)
	}
}

func TestSend_FailedNewTaskNotifiesItsClient(t *testing.T) {
	f := newSendFixture(t)
	f.adapter = failedDelivery("socket gone")
	_, err := Send(context.Background(), f.env(), SendRequest{Target: "agent-1", Text: "run it", ExpectResult: true})
	res := intakeFailure(t, err)
	got := f.store.notifications(t, res.Task.ID)
	if len(got) != 1 || got[0].recipient != "client-1" || got[0].attempts != 1 {
		t.Fatalf("notifications of the failed task = %+v; want one attempted row for client-1", got)
	}
	want := stateNoticeForClient(res.Task.ID, "failed", "delivery failed: socket gone")
	if n := f.adapter.count(); n != 2 || f.adapter.delivered[1] != want {
		t.Fatalf("deliveries = %q; want the send then %q", f.adapter.delivered, want)
	}
}
