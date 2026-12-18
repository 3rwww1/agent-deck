package messaging

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/asheshgoplani/agent-deck/internal/statedb"
)

func newTaskStore(t *testing.T) *testStore {
	t.Helper()
	s := newTestStore(t)
	s.addSession(t, "agent-1", "claude")
	s.addSession(t, "client-1", "claude")
	return s
}

func transitionOpts() TransitionOpts {
	return TransitionOpts{Now: fixedNow, NewID: idGen("01T")}
}

// hookTaskRead runs fn after every Task read inside Transition, for this test only.
func hookTaskRead(t *testing.T, fn func(taskID string)) {
	t.Helper()
	prev := afterTaskRead
	afterTaskRead = fn
	t.Cleanup(func() { afterTaskRead = prev })
}

type taskSnapshot struct {
	task                               statedb.TaskRow
	messages, notifications, artifacts int
}

func snapshot(t *testing.T, s *testStore, id string) taskSnapshot {
	t.Helper()
	return taskSnapshot{
		task:          *s.task(t, id),
		messages:      s.count(t, "messages"),
		notifications: s.count(t, "task_notifications"),
		artifacts:     s.count(t, "task_artifacts"),
	}
}

func TestTransition_AllowedMovesApply(t *testing.T) {
	allowed := map[string][]string{
		"submitted":      {"working", "input_required", "completed", "failed", "canceled"},
		"working":        {"input_required", "completed", "failed", "canceled"},
		"input_required": {"working", "completed", "failed", "canceled"},
	}
	for from, tos := range allowed {
		for _, to := range tos {
			t.Run(from+"-to-"+to, func(t *testing.T) {
				s := newTaskStore(t)
				s.addTask(t, "t-1", "c-1", "agent-1", "client-1", from)
				before := s.task(t, "t-1").StateSeq
				opts := transitionOpts()
				if to == "input_required" {
					opts.Question = "which branch?"
				}
				res, err := Transition(s.db, "t-1", to, opts)
				if err != nil {
					t.Fatalf("Transition %s -> %s: %v", from, to, err)
				}
				got := s.task(t, "t-1")
				if !res.Applied || got.State != to || got.StateSeq != before+1 || res.Seq != got.StateSeq {
					t.Fatalf("result %+v, stored %s at seq %d (was %d)", res, got.State, got.StateSeq, before)
				}
			})
		}
	}
}

func TestTransition_RefusedMovesChangeNothing(t *testing.T) {
	for _, tc := range []struct {
		from, to, want string
	}{
		{"completed", "working", CodeTaskTerminal},
		{"completed", "failed", CodeTaskTerminal},
		{"failed", "completed", CodeTaskTerminal},
		{"canceled", "input_required", CodeTaskTerminal},
		{"canceled", "canceled", CodeTaskTerminal},
		{"rejected", "working", CodeTaskTerminal},
		{"working", "submitted", CodeInvalidInput},
		{"input_required", "input_required", CodeInvalidInput},
		{"submitted", "submitted", CodeInvalidInput},
		{"working", "rejected", CodeInvalidInput},
		{"submitted", "auth_required", CodeInvalidInput},
		{"working", "no_such_state", CodeInvalidInput},
	} {
		t.Run(tc.from+"-to-"+tc.to, func(t *testing.T) {
			s := newTaskStore(t)
			s.addTask(t, "t-1", "c-1", "agent-1", "client-1", tc.from)
			before := snapshot(t, s, "t-1")
			opts := transitionOpts()
			opts.Artifacts = []statedb.TaskArtifactRow{{ID: "a-1", TaskID: "t-1", PartsJSON: []byte(`[{"text":"x"}]`), InlineBytes: 1, CreatedAt: t0}}
			res, err := Transition(s.db, "t-1", tc.to, opts)
			if got := CodeOf(err); got != tc.want {
				t.Fatalf("Transition = %+v, %v (code %q); want %q", res, err, got, tc.want)
			}
			if after := snapshot(t, s, "t-1"); after != before {
				t.Fatalf("a refused move changed %+v into %+v", before, after)
			}
		})
	}
}

func TestTransition_WorkingOnWorkingIsANoOp(t *testing.T) {
	s := newTaskStore(t)
	s.addTask(t, "t-1", "c-1", "agent-1", "client-1", "working")
	before := snapshot(t, s, "t-1")
	res, err := Transition(s.db, "t-1", "working", transitionOpts())
	if err != nil {
		t.Fatalf("working -> working: %v", err)
	}
	if res.Applied || res.Seq != before.task.StateSeq {
		t.Fatalf("result %+v; want no new seq past %d", res, before.task.StateSeq)
	}
	if after := snapshot(t, s, "t-1"); after != before {
		t.Fatalf("working -> working wrote %+v over %+v", after, before)
	}
}

func TestTransition_FirstTerminalReportWins(t *testing.T) {
	s := newTaskStore(t)
	s.addTask(t, "t-1", "c-1", "agent-1", "client-1", "working")
	if _, err := Transition(s.db, "t-1", "completed", transitionOpts()); err != nil {
		t.Fatalf("complete: %v", err)
	}
	opts := transitionOpts()
	opts.Reason = "too late"
	_, err := Transition(s.db, "t-1", "failed", opts)
	if CodeOf(err) != CodeTaskTerminal {
		t.Fatalf("second report = %v; want TASK_TERMINAL", err)
	}
	if got := s.task(t, "t-1"); got.State != "completed" || got.StateReason != "" {
		t.Fatalf("task %s %q after the losing report", got.State, got.StateReason)
	}
}

func TestTransition_ConcurrentTerminalReportsApplyOnce(t *testing.T) {
	s := newTaskStore(t)
	s.addTask(t, "t-1", "c-1", "agent-1", "client-1", "working")
	messagesBefore := s.count(t, "messages")
	fired := false
	var inner error
	// The second report lands between the first one's read and its write.
	hookTaskRead(t, func(id string) {
		if fired {
			return
		}
		fired = true
		_, inner = Transition(s.db, id, "failed", transitionOpts())
	})
	_, outer := Transition(s.db, "t-1", "completed", transitionOpts())
	if inner != nil {
		t.Fatalf("the report that won: %v", inner)
	}
	if CodeOf(outer) != CodeTaskTerminal {
		t.Fatalf("the report that lost = %v; want TASK_TERMINAL", outer)
	}
	if got := s.task(t, "t-1"); got.State != "failed" {
		t.Fatalf("task %s; want the failed that won", got.State)
	}
	if n := s.count(t, "task_notifications"); n != 1 {
		t.Fatalf("%d notification rows; want one for the one applied move", n)
	}
	if n := s.count(t, "messages") - messagesBefore; n != 1 {
		t.Fatalf("%d notification Messages; want one", n)
	}
}

func TestTransition_GivesUpAfterFiveRetries(t *testing.T) {
	s := newTaskStore(t)
	s.addTask(t, "t-1", "c-1", "agent-1", "client-1", "working")
	reads := 0
	hookTaskRead(t, func(id string) {
		reads++
		s.forceState(t, id, "working")
	})
	_, err := Transition(s.db, "t-1", "completed", transitionOpts())
	var contended *TransitionContendedError
	if !errors.As(err, &contended) || contended.TaskID != "t-1" {
		t.Fatalf("Transition = %v; want TransitionContendedError for t-1", err)
	}
	if reads != 6 {
		t.Fatalf("%d reads; want the first plus 5 retries", reads)
	}
	if got := s.task(t, "t-1"); got.State != "working" {
		t.Fatalf("task %s after giving up", got.State)
	}
}

func TestTransition_ExpectSeqAppliesOnlyOnThatSeq(t *testing.T) {
	s := newTaskStore(t)
	s.addTask(t, "t-1", "c-1", "agent-1", "client-1", "submitted")
	zero := int64(0)
	opts := transitionOpts()
	opts.ExpectSeq = &zero
	res, err := Transition(s.db, "t-1", "working", opts)
	if err != nil || !res.Applied || res.Seq != 1 {
		t.Fatalf("move on seq 0 = %+v, %v; want applied at seq 1", res, err)
	}

	reads := 0
	hookTaskRead(t, func(string) { reads++ })
	before := snapshot(t, s, "t-1")
	res, err = Transition(s.db, "t-1", "failed", opts)
	if err != nil {
		t.Fatalf("move on a moved seq: %v; want no error", err)
	}
	if res.Applied || res.Task == nil || res.Task.State != "working" || res.Task.StateSeq != 1 {
		t.Fatalf("move on a moved seq = %+v; want the current Task, not applied", res)
	}
	if after := snapshot(t, s, "t-1"); after != before {
		t.Fatalf("move on a moved seq wrote %+v over %+v", after, before)
	}
	if reads != 1 {
		t.Fatalf("%d reads; want no retry", reads)
	}
}

func TestTransition_SelfSessionCancelKeepsTheAgentNotice(t *testing.T) {
	s := newTaskStore(t)
	s.addTask(t, "t-1", "c-1", "agent-1", "agent-1", "working")
	messagesBefore := s.count(t, "messages")
	res, err := Transition(s.db, "t-1", "canceled", transitionOpts())
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	notes, err := s.db.ListPendingTaskNotificationsForTask("t-1", res.Seq)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0].RecipientSession != "agent-1" {
		t.Fatalf("notifications %+v; want one for agent-1", notes)
	}
	if n := s.count(t, "messages") - messagesBefore; n != 1 {
		t.Fatalf("%d notification Messages; want one", n)
	}
	msg, err := s.db.GetMessage(notes[0].MessageID)
	if err != nil {
		t.Fatal(err)
	}
	want := cancelNoticeForAgent("t-1")
	if want == "" || msg.Text != want {
		t.Fatalf("notice text %q; want the Agent session cancel text %q", msg.Text, want)
	}
}

func TestTransition_ArtifactsOverTheLimitAttachNothing(t *testing.T) {
	s := newTaskStore(t)
	s.addTask(t, "t-1", "c-1", "agent-1", "client-1", "working")
	before := snapshot(t, s, "t-1")
	text := strings.Repeat("a", statedb.MaxTaskInlineBytes/2+1)
	arts, err := BuildArtifacts("t-1", []ArtifactSpec{{Kind: ArtifactText, Value: text}, {Kind: ArtifactText, Value: text}}, t0, idGen("01A"))
	if err != nil {
		t.Fatalf("BuildArtifacts: %v", err)
	}
	opts := transitionOpts()
	opts.Artifacts = arts
	_, err = Transition(s.db, "t-1", "completed", opts)
	var tooLarge *statedb.ArtifactsTooLargeError
	if !errors.As(err, &tooLarge) {
		t.Fatalf("Transition = %v; want *statedb.ArtifactsTooLargeError", err)
	}
	if after := snapshot(t, s, "t-1"); after != before {
		t.Fatalf("a refused Artifact set changed %+v into %+v", before, after)
	}
}

func fileURL(path string) string { return (&url.URL{Scheme: "file", Path: path}).String() }

func TestBuildArtifacts_OnePerFlagInOrder(t *testing.T) {
	dir := t.TempDir()
	report := filepath.Join(dir, "report.txt")
	if err := os.WriteFile(report, []byte("results"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	relAbs, err := filepath.Abs("report.txt")
	if err != nil {
		t.Fatal(err)
	}
	specs := []ArtifactSpec{
		{Kind: ArtifactFile, Value: report},
		{Kind: ArtifactFile, Value: "report.txt"},
		{Kind: ArtifactLink, Value: "https://example.com/builds/42/log.txt"},
		{Kind: ArtifactLink, Value: "https://example.com"},
		{Kind: ArtifactText, Value: "all green, é"},
	}
	want := []struct {
		name, parts string
		inline      int
	}{
		{"report.txt", `[{"url":"` + fileURL(report) + `"}]`, 0},
		{"report.txt", `[{"url":"` + fileURL(relAbs) + `"}]`, 0},
		{"log.txt", `[{"url":"https://example.com/builds/42/log.txt"}]`, 0},
		{"example.com", `[{"url":"https://example.com"}]`, 0},
		{"", `[{"text":"all green, é"}]`, len("all green, é")},
	}
	got, err := BuildArtifacts("t-1", specs, t0, idGen("01A"))
	if err != nil {
		t.Fatalf("BuildArtifacts: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("%d Artifacts; want %d", len(got), len(want))
	}
	ids := map[string]bool{}
	for i, w := range want {
		a := got[i]
		if a.TaskID != "t-1" || a.Name != w.name || string(a.PartsJSON) != w.parts || a.InlineBytes != w.inline || !a.CreatedAt.Equal(t0) {
			t.Errorf("artifact %d = %+v (parts %s); want name %q, parts %s, inline %d", i, a, a.PartsJSON, w.name, w.parts, w.inline)
		}
		if a.ID == "" || ids[a.ID] {
			t.Errorf("artifact %d id %q is empty or repeated", i, a.ID)
		}
		ids[a.ID] = true
	}
}

func TestBuildArtifacts_RefusesBadSources(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		spec ArtifactSpec
	}{
		{"directory", ArtifactSpec{Kind: ArtifactFile, Value: dir}},
		{"missing-file", ArtifactSpec{Kind: ArtifactFile, Value: filepath.Join(dir, "absent.txt")}},
		{"empty-file-path", ArtifactSpec{Kind: ArtifactFile, Value: ""}},
		{"http-link", ArtifactSpec{Kind: ArtifactLink, Value: "http://example.com/log.txt"}},
		{"ftp-link", ArtifactSpec{Kind: ArtifactLink, Value: "ftp://example.com/log.txt"}},
		{"file-link", ArtifactSpec{Kind: ArtifactLink, Value: "file:///etc/hosts"}},
		{"unknown-kind", ArtifactSpec{Kind: "blob", Value: "x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BuildArtifacts("t-1", []ArtifactSpec{tc.spec}, t0, idGen("01A"))
			if CodeOf(err) != CodeInvalidInput {
				t.Fatalf("BuildArtifacts = %+v, %v; want INVALID_INPUT", got, err)
			}
		})
	}
}
