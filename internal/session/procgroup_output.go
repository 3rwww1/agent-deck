package session

import (
	"os/exec"
	"syscall"
	"time"
)

// groupWaitDelay bounds the wait on output a child that left the group still holds.
const groupWaitDelay = 500 * time.Millisecond

// OutputInOwnGroup is cmd.Output in a fresh process group killed whole; cmd must come from exec.CommandContext.
func OutputInOwnGroup(cmd *exec.Cmd) ([]byte, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = groupWaitDelay
	out, err := cmd.Output()
	if cmd.Process != nil {
		// The group id stays reserved while any member lives; an empty group is ESRCH.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return out, err
}
