package session

import (
	"errors"
	"fmt"
	"strings"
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
	if home := inst.getCodexHomeDir(); home != "" && !hasEnvKey(env, "CODEX_HOME") {
		env = append(env, "CODEX_HOME="+home)
	}
	return probeBinaryFromCommand(command, "codex"), env, nil
}

func hasEnvKey(env []string, key string) bool {
	for _, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			return true
		}
	}
	return false
}
