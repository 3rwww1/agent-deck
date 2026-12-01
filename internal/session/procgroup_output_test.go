package session

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// groupStub writes a shell script that starts a background sleep holding
// standard output, records its pid, prints ok, then runs tail.
func groupStub(t *testing.T, tail string) (script, pidFile string) {
	t.Helper()
	dir := t.TempDir()
	script, pidFile = filepath.Join(dir, "stub"), filepath.Join(dir, "child.pid")
	body := "#!/bin/sh\nsleep 30 &\necho $! > \"$1\"\necho ok\n" + tail + "\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return script, pidFile
}

// processGone treats a zombie as gone: an orphan's reaper may never wait on it.
func processGone(pid int) bool {
	if data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		fields := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
		return len(fields) > 0 && fields[0] == "Z"
	} else if errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Stat("/proc/self"); statErr == nil {
			return true
		}
	}
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

func requirePidFileGone(t *testing.T, pidFile string) {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("reading the child pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("child pid %q: %v", data, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if processGone(pid) {
			return
		}
	}
	t.Fatalf("child %d still runs after the command returned", pid)
}

func TestOutputInOwnGroup_CleanExit(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", "echo ok")
	out, err := OutputInOwnGroup(cmd)
	if err != nil || string(out) != "ok\n" {
		t.Fatalf("OutputInOwnGroup = %q, %v; want ok", out, err)
	}
}

func TestOutputInOwnGroup_KillsAChildLeftHoldingStdout(t *testing.T) {
	script, pidFile := groupStub(t, "exit 0")
	start := time.Now()
	out, err := OutputInOwnGroup(exec.CommandContext(context.Background(), script, pidFile))
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("returned after %s; a child holding stdout kept Wait open", waited)
	}
	if !errors.Is(err, exec.ErrWaitDelay) || string(out) != "ok\n" {
		t.Fatalf("OutputInOwnGroup = %q, %v; want ok and exec.ErrWaitDelay", out, err)
	}
	requirePidFileGone(t, pidFile)
}

func TestOutputInOwnGroup_DeadlineKillsTheWholeGroup(t *testing.T) {
	script, pidFile := groupStub(t, "sleep 30")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := OutputInOwnGroup(exec.CommandContext(ctx, script, pidFile))
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("returned after %s for a 300ms deadline", waited)
	}
	if err == nil {
		t.Fatal("OutputInOwnGroup past its deadline returned no error")
	}
	requirePidFileGone(t, pidFile)
}
