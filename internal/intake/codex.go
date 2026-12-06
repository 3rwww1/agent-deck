package intake

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/childenv"
	"github.com/asheshgoplani/agent-deck/internal/session"
)

type codexAdapter struct {
	command  func(*session.Instance) (string, []string, error)
	lockWait time.Duration
}

func newCodexAdapter() *codexAdapter {
	return &codexAdapter{command: session.CodexQueueCommand, lockWait: session.SendTargetLockWait}
}

func codexThread(inst *session.Instance) (string, error) {
	if thread := strings.TrimSpace(inst.CodexSessionID); thread != "" {
		return thread, nil
	}
	return "", fmt.Errorf("Codex thread of session %s not known yet", inst.ID)
}

func (a *codexAdapter) Ready(_ context.Context, inst *session.Instance) error {
	if _, err := codexThread(inst); err != nil {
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
		if thread, err = codexThread(inst); err != nil {
			return err
		}
		bin, env, err = a.command(inst)
		return err
	}
	return withSendLock(ctx, inst, a.lockWait, prepare, func() error {
		cmd := exec.CommandContext(ctx, bin, "queue", "--thread="+thread, "--message="+text)
		cmd.Env = append(childenv.ForLaunch(""), env...)
		_, err := session.OutputInOwnGroup(cmd)
		// A child left holding stdout past exit 0 does not undo the queueing.
		if err == nil || errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState.Success() {
			return nil
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if stderr := strings.TrimSpace(string(exitErr.Stderr)); stderr != "" {
				err = fmt.Errorf("%w: %s", err, stderr)
			}
		}
		return fmt.Errorf("queueing on the Codex thread of %s: %w", inst.ID, err)
	})
}
