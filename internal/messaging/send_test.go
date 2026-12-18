package messaging

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/comms"
	"github.com/asheshgoplani/agent-deck/internal/intake"
	"github.com/asheshgoplani/agent-deck/internal/session"
)

const testProfile = "_test"

// sendFixture serves Send its sessions, start, daemon probe and intake.
type sendFixture struct {
	store    *testStore
	sessions map[string]*session.Instance
	running  map[string]bool
	daemon   bool
	adapter  *fakeAdapter
	starts   []string
	startErr error
	sender   Sender
}

func newSendFixture(t *testing.T) *sendFixture {
	t.Helper()
	f := &sendFixture{
		store:    newTestStore(t),
		sessions: map[string]*session.Instance{},
		running:  map[string]bool{},
		adapter:  &fakeAdapter{},
		sender:   Sender{InstanceID: "client-1", Profile: testProfile},
	}
	for _, s := range []struct {
		id, tool string
		running  bool
	}{
		{"agent-1", "claude", true},
		{"stopped-1", "claude", false},
		{"client-1", "claude", true},
		{"shell-1", "shell", true},
		{"pi-1", "pi", true},
		{"gemini-1", "gemini", true},
	} {
		f.addSession(t, s.id, s.tool, s.running)
	}
	return f
}

func (f *sendFixture) addSession(t *testing.T, id, tool string, running bool) {
	t.Helper()
	f.sessions[id] = &session.Instance{ID: id, Title: id, Tool: tool}
	f.running[id] = running
	f.store.addSession(t, id, tool)
}

func (f *sendFixture) env() *SendEnv {
	return &SendEnv{
		DB:      f.store.db,
		Profile: testProfile,
		Sender:  f.sender,
		Resolve: func(target string) (*session.Instance, error) {
			switch target {
			case "dup":
				return nil, errorf(CodeAmbiguous, "%s names two sessions", target)
			}
			if inst, ok := f.sessions[target]; ok {
				return inst, nil
			}
			return nil, errorf(CodeNotFound, "no session %s", target)
		},
		Running: func(inst *session.Instance) bool { return f.running[inst.ID] },
		Start: func(_ context.Context, inst *session.Instance) error {
			f.starts = append(f.starts, inst.ID)
			if f.startErr != nil {
				return f.startErr
			}
			f.running[inst.ID] = true
			return nil
		},
		CoreDaemonRunning: func() bool { return f.daemon },
		// Every tool but gemini has an adapter here, so the shell and pi refusals are Send's own.
		Intake: func(inst *session.Instance) (intake.Adapter, bool) {
			if inst.Tool == "gemini" {
				return nil, false
			}
			return f.adapter, true
		},
		Now:   fixedNow,
		NewID: idGen("01S"),
	}
}

type rowCounts struct{ messages, tasks, contexts, pushTargets int }

func (f *sendFixture) counts(t *testing.T) rowCounts {
	t.Helper()
	return rowCounts{
		messages:    f.store.count(t, "messages"),
		tasks:       f.store.count(t, "tasks"),
		contexts:    f.store.count(t, "contexts"),
		pushTargets: f.store.count(t, "push_targets"),
	}
}

func TestSend_ChecksRunInContractOrderAndWriteNothing(t *testing.T) {
	tooLarge := strings.Repeat("é", MaxMessageBytes/2+1)
	if n := len([]rune(tooLarge)); n > MaxMessageBytes {
		t.Fatalf("fixture: %d runes, want under %d so only the byte count is over", n, MaxMessageBytes)
	}
	// Each request also breaks every later check it can, so a check run out of order shows as a wrong code.
	for _, tc := range []struct {
		name     string
		req      SendRequest
		want     string
		wantText string
	}{
		{"1-no-text", SendRequest{Target: "missing", ContextID: "c-unknown"}, CodeInvalidInput, ""},
		{"1-too-large", SendRequest{Target: "missing", Text: tooLarge, TaskID: "t-open", ETA: "30m"}, CodeMessageTooLarge, ""},
		{"2-task-with-eta", SendRequest{Target: "missing", Text: "x", TaskID: "t-open", ETA: "30m"}, CodeInvalidInput, "--task"},
		{"2-task-with-push", SendRequest{Target: "missing", Text: "x", TaskID: "t-open", PushCmd: `["notify-send"]`}, CodeInvalidInput, "--task"},
		{"3-eta-without-expect-result", SendRequest{Target: "missing", Text: "x", ETA: "30m"}, CodeInvalidInput, "--expect-result"},
		{"3-push-without-expect-result", SendRequest{Target: "missing", Text: "x", PushCmd: `["notify-send"]`}, CodeInvalidInput, "--expect-result"},
		{"4-not-found", SendRequest{Target: "missing", Text: "x", ContextID: "c-unknown"}, CodeNotFound, ""},
		{"4-ambiguous", SendRequest{Target: "dup", Text: "x", ContextID: "c-unknown"}, CodeAmbiguous, ""},
		{"4-shell", SendRequest{Target: "shell-1", Text: "x", ContextID: "c-unknown"}, CodeNotAnAgentSession, ""},
		{"4-pi", SendRequest{Target: "pi-1", Text: "x", ContextID: "c-unknown"}, CodeNotAnAgentSession, ""},
		{"4-no-intake", SendRequest{Target: "gemini-1", Text: "x", ContextID: "c-unknown"}, CodeNotAnAgentSession, ""},
		{"5-task-unknown", SendRequest{Target: "stopped-1", Text: "x", TaskID: "t-unknown"}, CodeNotFound, ""},
		{"5-task-terminal", SendRequest{Target: "stopped-1", Text: "x", TaskID: "t-done"}, CodeTaskTerminal, ""},
		{"5-task-of-another-agent", SendRequest{Target: "stopped-1", Text: "x", TaskID: "t-open"}, CodeInvalidInput, ""},
		{"5-context-unknown", SendRequest{Target: "stopped-1", Text: "x", ContextID: "c-unknown", ExpectResult: true, ETA: "30m"}, CodeContextUnknown, ""},
		{"5-context-of-another-task", SendRequest{Target: "stopped-1", Text: "x", TaskID: "t-stopped-open", ContextID: "c-2"}, CodeInvalidInput, ""},
		{"6-eta-without-daemon", SendRequest{Target: "stopped-1", Text: "x", ExpectResult: true, ETA: "30m"}, CodeCoreDaemonRequired, "agent-deck daemon serve"},
		{"6-push-without-daemon", SendRequest{Target: "stopped-1", Text: "x", ExpectResult: true, PushCmd: `["notify-send"]`}, CodeCoreDaemonRequired, "agent-deck daemon serve"},
		{"7-stopped", SendRequest{Target: "stopped-1", Text: "x"}, CodeSessionStopped, "session stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSendFixture(t)
			f.store.addTask(t, "t-open", "c-1", "agent-1", "client-1", "working")
			f.store.addTask(t, "t-done", "c-1", "stopped-1", "client-1", "completed")
			f.store.addTask(t, "t-stopped-open", "c-1", "stopped-1", "client-1", "working")
			if err := f.store.db.InsertContext("c-2", t0); err != nil {
				t.Fatal(err)
			}
			before := f.counts(t)
			res, err := Send(context.Background(), f.env(), tc.req)
			if got := CodeOf(err); got != tc.want {
				t.Fatalf("Send = %+v, %v (code %q); want code %q", res, err, got, tc.want)
			}
			if tc.wantText != "" && !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("error %q does not name %q", err, tc.wantText)
			}
			if after := f.counts(t); after != before {
				t.Fatalf("rows %+v after a refusal, %+v before", after, before)
			}
			if n := f.adapter.count(); n != 0 || len(f.starts) != 0 {
				t.Fatalf("a refusal delivered %d times and started %v", n, f.starts)
			}
		})
	}
}

func TestSend_ExactlyTheLimitIsAccepted(t *testing.T) {
	f := newSendFixture(t)
	res, err := Send(context.Background(), f.env(), SendRequest{Target: "agent-1", Text: strings.Repeat("a", MaxMessageBytes)})
	if err != nil {
		t.Fatalf("Send of %d bytes: %v", MaxMessageBytes, err)
	}
	if len(res.Message.Text) != MaxMessageBytes {
		t.Fatalf("stored %d bytes, want the text whole", len(res.Message.Text))
	}
}

func TestSend_ClientSessionOnlyInItsOwnProfile(t *testing.T) {
	for _, tc := range []struct {
		name, profile, wantFrom string
	}{
		{"same-profile", testProfile, "client-1"},
		{"other-profile", "work", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSendFixture(t)
			f.sender = Sender{InstanceID: "client-1", Profile: tc.profile}
			res, err := Send(context.Background(), f.env(), SendRequest{Target: "agent-1", Text: "run the tests", ExpectResult: true})
			if err != nil {
				t.Fatalf("Send: %v", err)
			}
			if res.Task == nil {
				t.Fatal("an --expect-result send created no Task")
			}
			stored, err := f.store.db.GetMessage(res.Message.ID)
			if err != nil {
				t.Fatal(err)
			}
			task := f.store.task(t, res.Task.ID)
			if stored.FromSession != tc.wantFrom || task.ClientSession != tc.wantFrom {
				t.Fatalf("from_session %q, client_session %q; want %q", stored.FromSession, task.ClientSession, tc.wantFrom)
			}
			done, err := Transition(f.store.db, task.ID, "completed", TransitionOpts{Now: fixedNow, NewID: idGen("01N")})
			if err != nil {
				t.Fatalf("complete: %v", err)
			}
			notes, err := f.store.db.ListPendingTaskNotificationsForTask(task.ID, done.Seq)
			if err != nil {
				t.Fatal(err)
			}
			if wantNotes := tc.wantFrom != ""; (len(notes) == 1) != wantNotes || len(notes) > 1 {
				t.Fatalf("%d notifications for client %q", len(notes), tc.wantFrom)
			}
		})
	}
}

func TestSend_StartIfStoppedStartsThenDeliversAPlainMessage(t *testing.T) {
	f := newSendFixture(t)
	res, err := Send(context.Background(), f.env(), SendRequest{Target: "stopped-1", Text: "wake up", StartIfStopped: true})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(f.starts) != 1 || f.starts[0] != "stopped-1" {
		t.Fatalf("starts = %v, want stopped-1 once", f.starts)
	}
	if f.adapter.count() != 1 || res.Receipt.State != comms.ReceiptTransportAccepted {
		t.Fatalf("delivered %d times, receipt %+v", f.adapter.count(), res.Receipt)
	}
	if res.Task != nil || f.store.count(t, "tasks") != 0 {
		t.Fatalf("a plain send created a Task: %+v", res.Task)
	}
}

func failedDelivery(detail string) *fakeAdapter {
	return &fakeAdapter{receipt: intake.Receipt{State: comms.ReceiptFailed, Detail: detail}}
}

func intakeFailure(t *testing.T, err error) *SendResult {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != CodeIntakeFailed {
		t.Fatalf("Send error = %v; want INTAKE_FAILED", err)
	}
	res, ok := e.Data.(*SendResult)
	if !ok || res == nil {
		t.Fatalf("INTAKE_FAILED data = %#v; want the *SendResult", e.Data)
	}
	return res
}

func TestSend_FailedIntakeOnAPlainMessage(t *testing.T) {
	f := newSendFixture(t)
	f.adapter = failedDelivery("socket gone")
	_, err := Send(context.Background(), f.env(), SendRequest{Target: "agent-1", Text: "hello"})
	res := intakeFailure(t, err)
	if res.Message.ID == "" || res.Task != nil || res.Receipt.State != comms.ReceiptFailed {
		t.Fatalf("INTAKE_FAILED data = %+v", res)
	}
	stored, err := f.store.db.GetMessage(res.Message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Receipt != comms.ReceiptFailed || stored.ReceiptDetail != "socket gone" {
		t.Fatalf("stored receipt %q %q", stored.Receipt, stored.ReceiptDetail)
	}
}

func TestSend_FailedIntakeFailsTheNewTask(t *testing.T) {
	f := newSendFixture(t)
	f.adapter = failedDelivery("socket gone")
	_, err := Send(context.Background(), f.env(), SendRequest{Target: "agent-1", Text: "run it", ExpectResult: true})
	res := intakeFailure(t, err)
	ids := f.store.taskIDs(t)
	if len(ids) != 1 || res.Task == nil || res.Task.ID != ids[0] {
		t.Fatalf("INTAKE_FAILED task = %+v, stored tasks %v", res.Task, ids)
	}
	task := f.store.task(t, ids[0])
	if task.State != "failed" || task.StateReason != "delivery failed: socket gone" {
		t.Fatalf("task %s, reason %q", task.State, task.StateReason)
	}
}

func TestSend_FailedIntakeKeepsAStateTheAgentReported(t *testing.T) {
	f := newSendFixture(t)
	f.adapter = failedDelivery("socket closed after the write")
	f.adapter.before = func() {
		ids := f.store.taskIDs(t)
		if len(ids) != 1 {
			t.Errorf("tasks before delivery = %v", ids)
			return
		}
		f.store.forceState(t, ids[0], "working")
	}
	_, err := Send(context.Background(), f.env(), SendRequest{Target: "agent-1", Text: "run it", ExpectResult: true})
	intakeFailure(t, err)
	ids := f.store.taskIDs(t)
	if got := f.store.task(t, ids[0]); got.State != "working" {
		t.Fatalf("task state %s, want the working the Agent session reported", got.State)
	}
}

func spoolEdges(t *testing.T, target string) map[string][]session.CommsSpoolEntry {
	t.Helper()
	entries, err := session.ReadCommsSpool(target)
	if err != nil {
		t.Fatalf("read the comms spool of %s: %v", target, err)
	}
	out := map[string][]session.CommsSpoolEntry{}
	for _, e := range entries {
		out[e.Edge] = append(out[e.Edge], e)
	}
	return out
}

func TestSend_SpoolsTheSendAndItsReceiptToTheLedger(t *testing.T) {
	for _, tc := range []struct {
		name    string
		adapter *fakeAdapter
		state   string
	}{
		// A Native intake acceptance is sent with its landing unseen, the ledger's typed.
		{"accepted", &fakeAdapter{}, comms.StateTyped},
		{"failed", failedDelivery("socket gone"), comms.StateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer session.SetCommsLedgerForTest(true)()
			f := newSendFixture(t)
			// The spool outlives one run of the test binary, so each run reads its own instance.
			target := "agent-ledger-" + tc.name + "-" + comms.NewID(time.Now())
			f.addSession(t, target, "claude", true)
			f.adapter = tc.adapter
			res, err := Send(context.Background(), f.env(), SendRequest{Target: target, Text: "hello"})
			if res == nil {
				res = intakeFailure(t, err)
			}
			edges := spoolEdges(t, target)
			sends, deliveries := edges[session.CommsEdgeSend], edges[session.CommsEdgeDelivery]
			if len(sends) != 1 || sends[0].Ref != res.Message.ID {
				t.Fatalf("send records %+v; want one with req %s", sends, res.Message.ID)
			}
			if len(deliveries) != 1 || deliveries[0].Ref != res.Message.ID || deliveries[0].State != tc.state {
				t.Fatalf("delivery records %+v; want one %s with req %s", deliveries, tc.state, res.Message.ID)
			}
		})
	}
}

func TestSend_LedgerOffSpoolsNothingAndStillStores(t *testing.T) {
	defer session.SetCommsLedgerForTest(false)()
	f := newSendFixture(t)
	f.addSession(t, "agent-noledger", "claude", true)
	res, err := Send(context.Background(), f.env(), SendRequest{Target: "agent-noledger", Text: "hello"})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if edges := spoolEdges(t, "agent-noledger"); len(edges) != 0 {
		t.Fatalf("spooled %+v with the ledger off", edges)
	}
	if _, err := f.store.db.GetMessage(res.Message.ID); err != nil {
		t.Fatalf("message not stored: %v", err)
	}
}

func TestSend_RefusalTextsAreTheContractOnes(t *testing.T) {
	f := newSendFixture(t)
	_, err := Send(context.Background(), f.env(), SendRequest{Target: "stopped-1", Text: "x"})
	if CodeOf(err) != CodeSessionStopped || err.Error() != "session stopped" {
		t.Fatalf("stopped refusal = %v (code %q); want exactly %q", err, CodeOf(err), "session stopped")
	}
	_, err = Send(context.Background(), f.env(), SendRequest{Target: "agent-1", Text: strings.Repeat("a", MaxMessageBytes+1)})
	if CodeOf(err) != CodeMessageTooLarge || !strings.Contains(err.Error(), "write it to a file and send its path") {
		t.Fatalf("too large refusal = %v; want the file hint", err)
	}
}

func TestSend_DeliveryRunsUnderTheIntakeDeadline(t *testing.T) {
	f := newSendFixture(t)
	before := time.Now()
	if _, err := Send(context.Background(), f.env(), SendRequest{Target: "agent-1", Text: "hello"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if !f.adapter.bounded {
		t.Fatal("Deliver ran with no deadline")
	}
	if limit := before.Add(intake.DeliverTimeout); f.adapter.deadline.After(limit.Add(time.Second)) {
		t.Fatalf("Deliver deadline %s; want within %s of the send", f.adapter.deadline, intake.DeliverTimeout)
	}
}

func TestSend_FailedStartFailsTheNewTaskAndNamesTheCause(t *testing.T) {
	f := newSendFixture(t)
	f.startErr = errors.New("tmux new-session refused")
	_, err := Send(context.Background(), f.env(), SendRequest{Target: "stopped-1", Text: "run it", ExpectResult: true, StartIfStopped: true})
	res := intakeFailure(t, err)
	if !strings.Contains(err.Error(), "tmux new-session refused") {
		t.Fatalf("error %q does not name the start failure", err)
	}
	if res.Task == nil || res.Task.State != "failed" || res.Task.StateReason != "agent session did not start" {
		t.Fatalf("task %+v; want failed with the start reason", res.Task)
	}
	notice := stateNoticeForClient(res.Task.ID, "failed", "agent session did not start")
	if f.adapter.count() != 1 || f.adapter.delivered[0] != notice {
		t.Fatalf("delivered %q after a failed start; want only the client notice", f.adapter.delivered)
	}
}

func TestSend_ReceiptWriteFailureStillSettlesTheSend(t *testing.T) {
	t.Run("failed-delivery", func(t *testing.T) {
		f := newSendFixture(t)
		f.adapter = failedDelivery("socket gone")
		f.store.refuseReceiptWrites(t)
		_, err := Send(context.Background(), f.env(), SendRequest{Target: "agent-1", Text: "run it", ExpectResult: true})
		intakeFailure(t, err)
		if !strings.Contains(err.Error(), "receipt") {
			t.Fatalf("error %q does not name the receipt write", err)
		}
		ids := f.store.taskIDs(t)
		if len(ids) != 1 || f.store.task(t, ids[0]).State != "failed" {
			t.Fatalf("tasks %v; want the new Task failed", ids)
		}
	})
	t.Run("accepted-delivery", func(t *testing.T) {
		f := newSendFixture(t)
		f.store.refuseReceiptWrites(t)
		res, err := Send(context.Background(), f.env(), SendRequest{Target: "agent-1", Text: "run it", ExpectResult: true})
		if err != nil {
			t.Fatalf("Send of a delivered Message = %v; want success", err)
		}
		if res.Task == nil || res.Receipt.State != comms.ReceiptTransportAccepted || f.adapter.count() != 1 {
			t.Fatalf("result %+v after one delivery", res)
		}
	})
}
