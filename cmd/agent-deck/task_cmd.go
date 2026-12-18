package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/comms"
	"github.com/asheshgoplani/agent-deck/internal/intake"
	"github.com/asheshgoplani/agent-deck/internal/logging"
	"github.com/asheshgoplani/agent-deck/internal/messaging"
	"github.com/asheshgoplani/agent-deck/internal/session"
)

var taskCmdLog = logging.ForComponent(logging.CompMessaging)

func handleTask(profile string, args []string) {
	if len(args) == 0 || helpRequested(args[:1]) {
		printTaskUsage(os.Stdout)
		return
	}
	var to string
	switch args[0] {
	case "get":
	case "working":
		to = "working"
	case "complete":
		to = "completed"
	case "fail":
		to = "failed"
	default:
		printTaskUsage(os.Stderr)
		fmt.Fprintf(os.Stderr, "Error: unknown task verb %q\n", args[0])
		exitCLI(1)
	}
	if code := runTask(profile, args[0], to, args[1:]); code != 0 {
		exitCLI(code)
	}
}

func printTaskUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: agent-deck task get <id> [--json]")
	fmt.Fprintln(w, "       agent-deck task working <id> [--json]")
	fmt.Fprintln(w, "       agent-deck task complete <id> [--artifact-file <path>] [--artifact-link <url>] [--artifact-text <text>] [--json]")
	fmt.Fprintln(w, "       agent-deck task fail <id> [--reason <text>] [--json]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Read a Task or move it to a new state. Artifact flags repeat, one Artifact each, in order.")
}

// artifactFlag appends each occurrence to one shared list, so the order across kinds is kept.
type artifactFlag struct {
	kind  string
	specs *[]messaging.ArtifactSpec
}

func (f artifactFlag) String() string { return "" }

func (f artifactFlag) Set(v string) error {
	*f.specs = append(*f.specs, messaging.ArtifactSpec{Kind: f.kind, Value: v})
	return nil
}

func runTask(profile, verb, to string, args []string) int {
	fs := flag.NewFlagSet("task "+verb, flag.ContinueOnError)
	jsonOutput := fs.Bool("json", false, "Output as JSON")
	var reason string
	var specs []messaging.ArtifactSpec
	switch verb {
	case "fail":
		fs.StringVar(&reason, "reason", "", "Why the Task failed")
	case "complete":
		fs.Var(artifactFlag{messaging.ArtifactFile, &specs}, "artifact-file", "Attach a file by path (repeatable)")
		fs.Var(artifactFlag{messaging.ArtifactLink, &specs}, "artifact-link", "Attach an https URL (repeatable)")
		fs.Var(artifactFlag{messaging.ArtifactText, &specs}, "artifact-text", "Attach inline text (repeatable)")
	}
	fs.Usage = func() {
		printTaskUsage(os.Stdout)
		fs.PrintDefaults()
	}
	if err := parseCLIFlags(fs, normalizeArgs(fs, args)); err != nil {
		return 2
	}
	out := NewCLIOutput(*jsonOutput, false)
	if fs.NArg() != 1 {
		out.Error(fmt.Sprintf("task %s takes one task id", verb), ErrCodeInvalidInput)
		return 1
	}
	taskID := fs.Arg(0)

	resolved, err := session.ResolveProfileForStorage(profile)
	if err != nil {
		out.Error(fmt.Sprintf("resolving profile: %v", err), ErrCodeInvalidOperation)
		return 1
	}
	storage, instances, _, err := loadSessionData(resolved)
	if err != nil {
		out.Error(err.Error(), ErrCodeInvalidOperation)
		return 1
	}
	defer func() { _ = storage.Close() }()
	db := storage.GetDB()

	if to != "" {
		now := time.Now()
		newID := func() string { return comms.NewID(time.Now()) }
		artifacts, err := messaging.BuildArtifacts(taskID, specs, now, newID)
		if err != nil {
			return printTaskFailure(out, err)
		}
		res, err := messaging.Transition(db, taskID, to, messaging.TransitionOpts{
			Reason: reason, Artifacts: artifacts, Now: time.Now, NewID: newID,
		})
		if err != nil {
			return printTaskFailure(out, err)
		}
		if res.Applied {
			env := &messaging.NotifyEnv{
				DB: db, Resolve: resolveMessagingSession(instances), Running: (*session.Instance).Exists,
				Intake: intake.For, Now: time.Now,
			}
			if err := messaging.NotifyStateChange(context.Background(), env, taskID, res.Seq); err != nil {
				taskCmdLog.Warn("task_notify_failed", slog.String("task_id", taskID), slog.String("error", err.Error()))
			}
		}
	}

	task, err := encodeStoredTask(db, taskID)
	if err != nil {
		return printTaskFailure(out, err)
	}
	out.Success(fmt.Sprintf("Task %s is %s", taskID, task.Status.State), map[string]any{"success": true, "task": task})
	return 0
}

// printTaskFailure prints a task subcommand's error with its contract code and returns the exit code.
func printTaskFailure(out *CLIOutput, err error) int {
	return printMessagingFailure(out, err)
}
