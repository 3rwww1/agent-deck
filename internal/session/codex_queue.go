package session

import (
	"errors"
	"fmt"
	"strings"
	"sync"
)

// CodexQueueCommand returns the binary and extra environment for running
// `codex queue` against inst's Codex home on this host. Remote and sandboxed
// sessions keep their threads where a host-side call cannot reach them.
func CodexQueueCommand(inst *Instance) (string, []string, error) {
	switch {
	case inst == nil:
		return "", nil, errors.New("no target session")
	case !IsCodexCompatible(inst.Tool):
		return "", nil, fmt.Errorf("session %s runs %s, not Codex", inst.ID, inst.Tool)
	case inst.IsSSH():
		return "", nil, fmt.Errorf("session %s runs on %s, out of reach of a local codex queue", inst.ID, inst.SSHHost)
	case inst.IsSandboxed():
		return "", nil, fmt.Errorf("session %s runs in a sandbox, out of reach of a local codex queue", inst.ID)
	}
	command := inst.resolveCodexCommand(inst.Command)
	env := probeEnvFromCommand(command)
	if _, set := envValueOf(env, "CODEX_HOME"); !set {
		if home := inst.getCodexHomeDir(); home != "" {
			env = append(env, "CODEX_HOME="+home)
		}
	}
	return probeBinaryFromCommand(command, "codex"), env, nil
}

// SupportsCodexQueue reports whether inst's Codex binary on this host has the
// `queue` subcommand.
func SupportsCodexQueue(inst *Instance) bool { return probeCodexQueue(inst) }

// probeCodexQueue is a var so TestMain can keep a developer's own codex from
// being exec'd.
var probeCodexQueue = probeInstalledCodexQueue

// codexQueueMemo maps modelProbeKey -> true for binaries whose help lists
// `queue --thread --message`. Misses are not kept, so an upgrade is seen at once.
var codexQueueMemo sync.Map

// probeInstalledCodexQueue reads `queue --help` rather than the version: a
// Codex without the subcommand takes "queue" as a prompt and still exits 0.
func probeInstalledCodexQueue(inst *Instance) bool {
	bin, env, err := CodexQueueCommand(inst)
	if err != nil {
		return false
	}
	key, err := modelProbeBinaryKey(bin)
	if err != nil {
		return false
	}
	if _, ok := codexQueueMemo.Load(key); ok {
		return true
	}
	out, err := runModelProbeCommandIn(modelProbeTimeout, "", env, key.Path, "queue", "--help")
	if err != nil || !strings.Contains(string(out), "--thread") || !strings.Contains(string(out), "--message") {
		return false
	}
	codexQueueMemo.Store(key, true)
	return true
}
