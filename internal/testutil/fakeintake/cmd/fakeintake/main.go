// Command fakeintake is every fake tool of package fakeintake; it acts as the tool its file is named after.
package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type config struct {
	OpenCodeVersion  string `json:"opencode_version"`
	OpenCodeAPIFails bool   `json:"opencode_api_fails"`
	PushExitCode     int    `json:"push_exit_code"`
}

type event struct {
	Kind  string   `json:"kind"`
	Argv  []string `json:"argv,omitempty"`
	Input string   `json:"input,omitempty"`
}

type fake struct {
	dir  string
	name string
	cfg  config
}

func main() {
	os.Exit(run(filepath.Base(os.Args[0]), os.Args[1:]))
}

func run(name string, args []string) int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "fakeintake: locating own binary: %v\n", err)
		return 2
	}
	f := &fake{dir: filepath.Dir(exe), name: name}
	if data, err := os.ReadFile(filepath.Join(f.dir, "fakeintake.json")); err == nil {
		if err := json.Unmarshal(data, &f.cfg); err != nil {
			fmt.Fprintf(os.Stderr, "fakeintake: decoding config: %v\n", err)
			return 2
		}
	}
	switch name {
	case "claude":
		return f.claude(args)
	case "opencode":
		return f.opencode(args)
	case "codex":
		return f.codex(args)
	case "fake-push":
		return f.call(args, f.stdin(), f.cfg.PushExitCode)
	default:
		fmt.Fprintf(os.Stderr, "fakeintake: unknown tool name %q\n", name)
		return 2
	}
}

// One write per event keeps concurrent fakes' lines whole under O_APPEND.
func (f *fake) log(e event) {
	line, err := json.Marshal(e)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fakeintake: encoding event: %v\n", err)
		return
	}
	file, err := os.OpenFile(filepath.Join(f.dir, f.name+".log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fakeintake: opening log: %v\n", err)
		return
	}
	defer file.Close()
	if _, err := file.Write(append(line, '\n')); err != nil {
		fmt.Fprintf(os.Stderr, "fakeintake: writing log: %v\n", err)
	}
}

func (f *fake) stdin() string {
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fakeintake: reading stdin: %v\n", err)
	}
	return string(data)
}

func (f *fake) call(args []string, input string, code int) int {
	f.log(event{Kind: "call", Argv: args, Input: input})
	return code
}

func (f *fake) answer(args []string, out string) int {
	f.log(event{Kind: "call", Argv: args})
	fmt.Println(out)
	return 0
}

func (f *fake) idle(args []string) int {
	f.log(event{Kind: "start", Argv: args})
	waitForSignal()
	return 0
}

func waitForSignal() {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	<-sig
}

func (f *fake) opencode(args []string) int {
	if len(args) > 0 && args[0] == "--version" {
		version := f.cfg.OpenCodeVersion
		if version == "" {
			version = "2.0.0"
		}
		return f.answer(args, version)
	}
	if len(args) == 0 || args[0] != "api" {
		return f.idle(args)
	}
	if f.cfg.OpenCodeAPIFails {
		f.log(event{Kind: "call", Argv: args})
		fmt.Fprintln(os.Stderr, "fake opencode api failure")
		return 1
	}
	var op, sessionID string
	if len(args) > 1 {
		op = args[1]
	}
	for i := 2; i+1 < len(args); i++ {
		if args[i] == "--param" {
			if v, ok := strings.CutPrefix(args[i+1], "sessionID="); ok {
				sessionID = v
			}
		}
	}
	switch op {
	case "session.prompt":
		return f.answer(args, jsonLine(map[string]any{"data": map[string]string{"id": "msg_" + randomHex(8), "sessionID": sessionID, "delivery": "queue"}}))
	case "session.get":
		return f.answer(args, jsonLine(map[string]any{"data": map[string]string{"id": sessionID}}))
	default:
		return f.answer(args, `{"data":{}}`)
	}
}

func (f *fake) codex(args []string) int {
	if len(args) > 0 && args[0] == "--version" {
		return f.answer(args, "codex-cli 0.0.0-fake")
	}
	if len(args) > 0 && args[0] == "queue" {
		return f.call(args, f.stdin(), 0)
	}
	return f.idle(args)
}

func (f *fake) claude(args []string) int {
	if len(args) > 0 && args[0] == "--version" {
		return f.answer(args, "2.1.200 (Claude Code)")
	}
	f.log(event{Kind: "start", Argv: args})
	sessionID := flagValue(args, "--session-id")
	if sessionID == "" {
		sessionID = flagValue(args, "--resume")
	}
	if sessionID == "" {
		sessionID = randomHex(16)
	}
	claudeDir := os.Getenv("CLAUDE_CONFIG_DIR")
	if claudeDir == "" {
		claudeDir = filepath.Join(os.Getenv("HOME"), ".claude")
	}
	// A short socket dir: a unix socket path is capped near 104 bytes.
	sockDir, err := os.MkdirTemp("", "fi")
	if err != nil {
		fmt.Fprintf(os.Stderr, "fakeintake: creating socket dir: %v\n", err)
		return 1
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "s")
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fakeintake: listening on %s: %v\n", sockPath, err)
		return 1
	}
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go f.readLines(conn)
		}
	}()
	record, err := writeRecord(claudeDir, sessionID, sockPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fakeintake: writing session record: %v\n", err)
		_ = listener.Close()
		<-accepted
		return 1
	}
	defer os.Remove(record)
	waitForSignal()
	_ = listener.Close()
	<-accepted
	return 0
}

func (f *fake) readLines(conn net.Conn) {
	defer conn.Close()
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		f.log(event{Kind: "line", Input: scanner.Text()})
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "fakeintake: reading socket: %v\n", err)
	}
}

// The rename makes the record appear whole, so a reader never sees a partial file.
func writeRecord(claudeDir, sessionID, sockPath string) (string, error) {
	dir := filepath.Join(claudeDir, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	cwd, _ := os.Getwd()
	data, err := json.Marshal(map[string]any{
		"sessionId":           sessionID,
		"pid":                 os.Getpid(),
		"peerProtocol":        1,
		"messagingSocketPath": sockPath,
		"updatedAt":           time.Now().UnixMilli(),
		"cwd":                 cwd,
	})
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, fmt.Sprintf("%d.json", os.Getpid()))
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return "", err
	}
	return path, os.Rename(tmp, path)
}

func flagValue(args []string, name string) string {
	for i, a := range args {
		if a == name && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(a, name+"="); ok {
			return v
		}
	}
	return ""
}

func jsonLine(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(data)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
