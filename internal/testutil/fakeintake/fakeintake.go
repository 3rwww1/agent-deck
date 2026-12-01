// Package fakeintake installs stand-in tool binaries so no end-to-end test runs a real model CLI.
package fakeintake

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Each fake is a copy, not a symlink: agent-deck resolves symlinks before a probe, and fakes dispatch on their name.
const (
	ClaudeName   = "claude"
	OpenCodeName = "opencode"
	CodexName    = "codex"
	PushName     = "fake-push"
)

// A start is a long-running launch, a call a one-shot command, a line one read from the Claude socket.
const (
	KindStart = "start"
	KindCall  = "call"
	KindLine  = "line"
)

const ConfigFile = "fakeintake.json"

const binaryPackage = "github.com/asheshgoplani/agent-deck/internal/testutil/fakeintake/cmd/fakeintake"

// Event is one logged invocation or socket line; Input is a call's stdin or a line's text.
type Event struct {
	Kind  string   `json:"kind"`
	Argv  []string `json:"argv,omitempty"`
	Input string   `json:"input,omitempty"`
}

// Config shapes the answers; OpenCodeVersion defaults to 2.0.0, the first with the session-bound queue.
type Config struct {
	OpenCodeVersion  string `json:"opencode_version,omitempty"`
	OpenCodeAPIFails bool   `json:"opencode_api_fails,omitempty"`
	PushExitCode     int    `json:"push_exit_code,omitempty"`
}

// Fakes is one installed set; Dir goes first on the PATH of the sessions under test.
type Fakes struct {
	Dir string
}

func (f Fakes) Claude() string   { return filepath.Join(f.Dir, ClaudeName) }
func (f Fakes) OpenCode() string { return filepath.Join(f.Dir, OpenCodeName) }
func (f Fakes) Codex() string    { return filepath.Join(f.Dir, CodexName) }
func (f Fakes) Push() string     { return filepath.Join(f.Dir, PushName) }

// Install builds the fakes into a temp dir of t and writes cfg next to them.
func Install(t testing.TB, cfg Config) Fakes {
	t.Helper()
	dir := t.TempDir()
	built := filepath.Join(t.TempDir(), "fakeintake")
	build := exec.Command("go", "build", "-o", built, binaryPackage)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the fake intake binary: %v\n%s", err, out)
	}
	data, err := os.ReadFile(built)
	if err != nil {
		t.Fatalf("reading the fake intake binary: %v", err)
	}
	for _, name := range []string{ClaudeName, OpenCodeName, CodexName, PushName} {
		// #nosec G306 -- the fakes must be executable.
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o755); err != nil {
			t.Fatalf("installing fake %s: %v", name, err)
		}
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("encoding the fake intake config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ConfigFile), raw, 0o600); err != nil {
		t.Fatalf("writing the fake intake config: %v", err)
	}
	return Fakes{Dir: dir}
}

// Events returns what the fake name logged, oldest first.
func (f Fakes) Events(t testing.TB, name string) []Event {
	t.Helper()
	file, err := os.Open(filepath.Join(f.Dir, name+".log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("opening the %s log: %v", name, err)
	}
	defer file.Close()
	var out []Event
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		var e Event
		if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
			t.Fatalf("decoding a %s log line: %v", name, err)
		}
		out = append(out, e)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("reading the %s log: %v", name, err)
	}
	return out
}

// EventsOfKind returns the events of name whose kind is kind.
func (f Fakes) EventsOfKind(t testing.TB, name, kind string) []Event {
	t.Helper()
	var out []Event
	for _, e := range f.Events(t, name) {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}
