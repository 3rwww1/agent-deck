package intake

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/mattn/go-runewidth"

	"github.com/asheshgoplani/agent-deck/internal/childenv"
	"github.com/asheshgoplani/agent-deck/internal/session"
)

type codexAdapter struct {
	command    func(*session.Instance) (string, []string, error)
	liveThread func(*session.Instance) string
	lockWait   time.Duration
}

func newCodexAdapter() *codexAdapter {
	return &codexAdapter{
		command:    session.CodexQueueCommand,
		liveThread: (*session.Instance).LiveCodexUserThreadID,
		lockWait:   session.SendTargetLockWait,
	}
}

// thread is the stored Codex thread, only while the pane's live TUI owns it:
// a thread nobody drains would take the message and never show it.
func (a *codexAdapter) thread(inst *session.Instance) (string, error) {
	stored := strings.TrimSpace(inst.CodexSessionID)
	live := a.liveThread(inst)
	switch {
	case live == "":
		return "", fmt.Errorf("no live Codex TUI owns a thread in session %s yet", inst.ID)
	case stored == "":
		return "", fmt.Errorf("session %s has no Codex thread bound yet", inst.ID)
	case live != stored:
		return "", fmt.Errorf("the Codex TUI of session %s moved from thread %s to %s", inst.ID, stored, live)
	}
	return stored, nil
}

func (a *codexAdapter) Ready(_ context.Context, inst *session.Instance) error {
	if _, err := a.thread(inst); err != nil {
		return err
	}
	_, _, err := a.command(inst)
	return err
}

// Deliver runs `codex queue` once; exit 0 is the only acceptance it reads.
func (a *codexAdapter) Deliver(ctx context.Context, inst *session.Instance, text string) (Receipt, error) {
	var thread, bin string
	var env []string
	prepare := func() error {
		var err error
		if thread, err = a.thread(inst); err != nil {
			return err
		}
		bin, env, err = a.command(inst)
		return err
	}
	return withSendLock(ctx, inst, a.lockWait, prepare, func() error {
		if err := runCodexQueue(ctx, bin, env, thread, text); err != nil {
			return fmt.Errorf("queueing on the Codex thread of %s: %w", inst.ID, err)
		}
		return nil
	})
}

func runCodexQueue(ctx context.Context, bin string, env []string, thread, text string) error {
	cmd := exec.CommandContext(ctx, bin, "queue", "--thread="+thread, "--message="+text) //nolint:gosec // G204: the session's own codex binary, argv with no shell
	cmd.Env = append(childenv.ForLaunch(""), env...)
	_, err := session.OutputInOwnGroup(cmd)
	// A child left holding stdout past exit 0 does not undo the queueing.
	if err == nil || errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState.Success() {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if reason := codexFailureLine(exitErr.Stderr, text); reason != "" {
			return fmt.Errorf("%w: %s", err, reason)
		}
	}
	return err
}

// codexFailureLine is the last stderr line, where clap and Codex put the
// error, without the message text an argument error echoes back.
func codexFailureLine(stderr []byte, text string) string {
	lines := strings.Split(strings.TrimSpace(string(stderr)), "\n")
	line := strings.TrimSpace(lines[len(lines)-1])
	if text != "" {
		line = strings.ReplaceAll(line, text, "<message>")
	}
	return runewidth.Truncate(line, 200, "...")
}
