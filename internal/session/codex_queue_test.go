package session

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestCodexQueueCommand(t *testing.T) {
	home := filepath.Join(t.TempDir(), "codex-home")
	t.Setenv("CODEX_HOME", home)
	for _, tc := range []struct {
		name, command, wantBin string
		wantEnv                []string
	}{
		{"default", "", "codex", []string{"CODEX_HOME=" + home}},
		{"flags", "codex --yolo", "codex", []string{"CODEX_HOME=" + home}},
		{"wrapper-with-home", "CODEX_HOME=/acct FOO=bar codex-nightly --yolo", "codex-nightly", []string{"CODEX_HOME=/acct", "FOO=bar"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, env, err := CodexQueueCommand(&Instance{ID: "cx-1", Tool: "codex", Command: tc.command})
			if err != nil || bin != tc.wantBin || !slices.Equal(env, tc.wantEnv) {
				t.Fatalf("CodexQueueCommand = %q, %q, %v; want %q, %q", bin, env, err, tc.wantBin, tc.wantEnv)
			}
		})
	}
}

func TestCodexQueueCommand_RefusesWhatItCannotReach(t *testing.T) {
	for _, inst := range []*Instance{
		nil,
		{ID: "gm-1", Tool: "gemini"},
		{ID: "cx-remote", Tool: "codex", SSHHost: "build-host"},
		{ID: "cx-sandbox", Tool: "codex", Sandbox: &SandboxConfig{Enabled: true}},
	} {
		if bin, env, err := CodexQueueCommand(inst); err == nil {
			t.Fatalf("CodexQueueCommand(%+v) = %q, %q, nil; want an error", inst, bin, env)
		}
	}
}
