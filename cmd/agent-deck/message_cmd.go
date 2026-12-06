package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/comms"
	"github.com/asheshgoplani/agent-deck/internal/core/daemon"
	"github.com/asheshgoplani/agent-deck/internal/intake"
	"github.com/asheshgoplani/agent-deck/internal/messaging"
	"github.com/asheshgoplani/agent-deck/internal/session"
	"github.com/asheshgoplani/agent-deck/internal/statedb"
)

func handleMessage(profile string, args []string) {
	if len(args) == 0 || helpRequested(args[:1]) {
		printMessageUsage(os.Stdout)
		return
	}
	switch args[0] {
	case "send":
		if code := runMessageSend(profile, args[1:]); code != 0 {
			exitCLI(code)
		}
	default:
		printMessageUsage(os.Stderr)
		fmt.Fprintf(os.Stderr, "Error: unknown message verb %q\n", args[0])
		exitCLI(1)
	}
}

func printMessageUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: agent-deck message send <session> [<text> | --message-file <path>]")
	fmt.Fprintln(w, "           [--expect-result] [--task <id>] [--context <id>]")
	fmt.Fprintln(w, "           [--eta <time>] [--push-cmd <argv-json>] [--start-if-stopped] [--json]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Send a Message to an Agent session through its native intake.")
	fmt.Fprintln(w, "--expect-result makes the Message create a Task; follow it with agent-deck task get.")
}

func runMessageSend(profile string, args []string) int {
	fs := flag.NewFlagSet("message send", flag.ContinueOnError)
	var req messaging.SendRequest
	fs.BoolVar(&req.ExpectResult, "expect-result", false, "Create a Task the Agent session reports on")
	fs.StringVar(&req.TaskID, "task", "", "Reply to this Task")
	fs.StringVar(&req.ContextID, "context", "", "Join this Context")
	fs.StringVar(&req.ETA, "eta", "", "Expected end: an RFC 3339 time or a duration such as 30m")
	fs.StringVar(&req.PushCmd, "push-cmd", "", "Push target command as a JSON array of strings")
	fs.BoolVar(&req.StartIfStopped, "start-if-stopped", false, "Start a stopped Agent session, then deliver")
	messageFile := fs.String("message-file", "", "Read the text from this file, - for stdin")
	jsonOutput := fs.Bool("json", false, "Output as JSON")
	fs.Usage = func() {
		printMessageUsage(os.Stdout)
		fs.PrintDefaults()
	}
	if err := parseCLIFlags(fs, normalizeArgs(fs, args)); err != nil {
		return 2
	}
	out := NewCLIOutput(*jsonOutput, false)
	if fs.NArg() > 2 {
		out.Error("message send takes one session and at most one text argument", ErrCodeInvalidInput)
		return 1
	}
	req.Target = fs.Arg(0)
	text, err := resolveMessageInput(fs.Arg(1), *messageFile, os.Stdin)
	if err != nil {
		out.Error(err.Error(), ErrCodeInvalidInput)
		return 1
	}
	req.Text = text

	resolved, err := session.ResolveProfileForStorage(profile)
	if err != nil {
		out.Error(fmt.Sprintf("resolving profile: %v", err), ErrCodeInvalidOperation)
		return 1
	}
	storage, instances, groups, err := loadSessionData(resolved)
	if err != nil {
		out.Error(err.Error(), ErrCodeInvalidOperation)
		return 1
	}
	defer func() { _ = storage.Close() }()

	env := &messaging.SendEnv{
		DB:      storage.GetDB(),
		Profile: resolved,
		Sender: messaging.Sender{
			InstanceID: strings.TrimSpace(os.Getenv("AGENTDECK_INSTANCE_ID")),
			Profile:    strings.TrimSpace(os.Getenv("AGENTDECK_PROFILE")),
		},
		Resolve: resolveMessagingSession(instances),
		Running: (*session.Instance).Exists,
		Start: func(ctx context.Context, inst *session.Instance) error {
			return startForMessage(ctx, storage, instances, groups, inst)
		},
		CoreDaemonRunning: func() bool { return coreDaemonRunning(resolved) },
		Intake:            intake.For,
		Now:               time.Now,
		NewID:             func() string { return comms.NewID(time.Now()) },
	}
	res, err := messaging.Send(context.Background(), env, req)
	return printSendOutcome(out, env.DB, res, err)
}

// resolveMessagingSession resolves a target the way every session command does, as a typed refusal.
func resolveMessagingSession(instances []*session.Instance) func(string) (*session.Instance, error) {
	return func(target string) (*session.Instance, error) {
		inst, msg, code := ResolveSession(target, instances)
		if inst == nil {
			return nil, &messaging.Error{Code: code, Message: msg}
		}
		return inst, nil
	}
}

func coreDaemonRunning(profile string) bool {
	_, paths, err := daemonPaths(profile)
	return err == nil && daemon.Probe(paths).State == daemon.StateRunning
}

// startForMessage starts a stopped target the way `session start` does, then waits for its intake.
func startForMessage(ctx context.Context, storage *session.Storage, instances []*session.Instance, groups []*session.GroupData, inst *session.Instance) error {
	var spawnErr error
	_, err := session.UnarchiveAround(inst, "start", storage.PersistArchived, func() error {
		if err := inst.Start(); err != nil {
			return err
		}
		spawnErr = inst.VerifySpawned(spawnVerifyWait)
		return spawnErr
	})
	if err != nil {
		return err
	}
	inst.PostStartSync(3 * time.Second)
	if err := saveSessionData(storage, instances, groups); err != nil {
		return fmt.Errorf("saving session %s after its start: %w", inst.ID, err)
	}
	return intake.WaitReady(ctx, inst)
}

// printSendOutcome prints a send result, or the stored state of an INTAKE_FAILED refusal.
func printSendOutcome(out *CLIOutput, db *statedb.StateDB, res *messaging.SendResult, err error) int {
	if err != nil {
		var e *messaging.Error
		if errors.As(err, &e) && e.Code == messaging.CodeIntakeFailed {
			if failed, ok := e.Data.(*messaging.SendResult); ok && failed != nil {
				data, encErr := sendOutcomeData(db, failed)
				if encErr != nil {
					out.Error(errors.Join(err, encErr).Error(), ErrCodeIntakeFailed)
					return 1
				}
				out.ErrorWithData(err.Error(), ErrCodeIntakeFailed, data)
				return 1
			}
		}
		return printMessagingFailure(out, err)
	}
	data, err := sendOutcomeData(db, res)
	if err != nil {
		out.Error(err.Error(), ErrCodeInvalidOperation)
		return 1
	}
	data["success"] = true
	human := fmt.Sprintf("Sent message %s to %s", res.Message.ID, res.Message.ToSession)
	if res.Task != nil {
		human += fmt.Sprintf(", task %s (agent-deck task get %s)", res.Task.ID, res.Task.ID)
	}
	out.Success(human, data)
	return 0
}

func sendOutcomeData(db *statedb.StateDB, res *messaging.SendResult) (map[string]any, error) {
	msg, err := messaging.EncodeMessage(&res.Message)
	if err != nil {
		return nil, fmt.Errorf("encoding message %s: %w", res.Message.ID, err)
	}
	receipt := map[string]any{"state": res.Receipt.State}
	if res.Receipt.Detail != "" {
		receipt["detail"] = res.Receipt.Detail
	}
	data := map[string]any{"message": msg, "receipt": receipt}
	if res.Task != nil {
		task, err := encodeStoredTask(db, res.Task.ID)
		if err != nil {
			return nil, err
		}
		data["task"] = task
	}
	return data, nil
}

// encodeStoredTask encodes a stored Task as an A2A Task, its question and Push targets included.
func encodeStoredTask(db *statedb.StateDB, taskID string) (messaging.A2ATask, error) {
	t, err := db.GetTask(taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return messaging.A2ATask{}, &messaging.Error{Code: messaging.CodeNotFound, Message: fmt.Sprintf("task %s not found", taskID)}
	}
	if err != nil {
		return messaging.A2ATask{}, fmt.Errorf("reading task %s: %w", taskID, err)
	}
	view := messaging.TaskView{Task: *t}
	if view.Artifacts, err = db.ListTaskArtifacts(taskID); err != nil {
		return messaging.A2ATask{}, fmt.Errorf("reading the artifacts of task %s: %w", taskID, err)
	}
	targets, err := db.ListPushTargets(taskID)
	if err != nil {
		return messaging.A2ATask{}, fmt.Errorf("reading the push targets of task %s: %w", taskID, err)
	}
	for _, target := range targets {
		view.PushTargets = append(view.PushTargets, messaging.PushTargetView{Target: target})
	}
	if t.State == "input_required" {
		history, err := db.ListTaskMessages(taskID)
		if err != nil {
			return messaging.A2ATask{}, fmt.Errorf("reading the history of task %s: %w", taskID, err)
		}
		for i := len(history) - 1; i >= 0; i-- {
			if history[i].Role == statedb.MessageRoleAgent {
				view.Question = &history[i]
				break
			}
		}
	}
	task, err := messaging.EncodeTask(view, time.Now())
	if err != nil {
		return messaging.A2ATask{}, fmt.Errorf("encoding task %s: %w", taskID, err)
	}
	return task, nil
}

// printMessagingFailure prints a messaging error with its contract code and returns the exit code.
func printMessagingFailure(out *CLIOutput, err error) int {
	code, msg := messagingErrorCode(err)
	out.Error(msg, code)
	if code == ErrCodeNotFound {
		return 2
	}
	return 1
}

func messagingErrorCode(err error) (code, msg string) {
	var contended *messaging.TransitionContendedError
	if errors.As(err, &contended) {
		return ErrCodeTaskContended, err.Error()
	}
	var tooLarge *statedb.ArtifactsTooLargeError
	if errors.As(err, &tooLarge) {
		return ErrCodeArtifactsTooLarge, fmt.Sprintf(
			"artifacts of task %s reach %d inline bytes, past the %d byte limit: write them to a file and attach it with --artifact-file or --artifact-link",
			tooLarge.TaskID, tooLarge.InlineBytes, tooLarge.Limit)
	}
	if c := messaging.CodeOf(err); c != "" {
		return c, err.Error()
	}
	return ErrCodeInvalidOperation, err.Error()
}
