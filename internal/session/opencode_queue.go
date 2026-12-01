package session

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// QueueOpenCodePrompt admits one queued input through the selected launcher's
// session API, never through terminal keystrokes. A missing session identity or
// unconfirmed response fails closed; ambiguous outcomes are not retried.
func (i *Instance) QueueOpenCodePrompt(ctx context.Context, text string) error {
	id, project, err := i.openCodeQueueTarget()
	if err != nil {
		return fmt.Errorf("message not queued: %w", err)
	}
	body, err := json.Marshal(struct {
		Text     string `json:"text"`
		Delivery string `json:"delivery"`
	}{text, "queue"})
	if err != nil {
		return err
	}
	binary, ok := i.openCodeLaunchBinary()
	if !ok {
		return fmt.Errorf("message not queued: configured OpenCode binary is unavailable")
	}
	cmd := exec.CommandContext(ctx, binary, "api", "session.prompt", "--param", "sessionID="+id, "--data", string(body))
	cmd.Dir = project
	cmd.WaitDelay = 500 * time.Millisecond
	// Do not include stdout/stderr in errors: server responses can contain drafts.
	output, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("queue acceptance unconfirmed (not retried): %w", err)
	}
	var response struct {
		Data struct {
			ID        string `json:"id"`
			SessionID string `json:"sessionID"`
			Delivery  string `json:"delivery"`
		} `json:"data"`
	}
	if err := json.Unmarshal(output, &response); err != nil ||
		!strings.HasPrefix(response.Data.ID, "msg_") || response.Data.SessionID != id || response.Data.Delivery != "queue" {
		return fmt.Errorf("queue acceptance unconfirmed (not retried): unexpected session API response")
	}
	return nil
}

// OpenCodeIntakeReady reports whether the session API answers for this
// session's identity, so a message is only queued once it can be accepted.
func (i *Instance) OpenCodeIntakeReady(ctx context.Context) error {
	id, project, err := i.openCodeQueueTarget()
	if err != nil {
		return err
	}
	binary, ok := i.openCodeLaunchBinary()
	if !ok {
		return fmt.Errorf("configured OpenCode binary is unavailable")
	}
	if _, err := runOpenCodeServiceCallContext(ctx, binary, project, "session.get", id, ""); err != nil {
		return fmt.Errorf("asking the OpenCode session API about session %s: %w", id, err)
	}
	return nil
}

func (i *Instance) openCodeQueueTarget() (id, project string, err error) {
	if i == nil || i.Tool != "opencode" {
		return "", "", fmt.Errorf("native queue requires an OpenCode session")
	}
	i.mu.RLock()
	id, project = i.OpenCodeSessionID, i.ProjectPath
	i.mu.RUnlock()
	if !strings.HasPrefix(id, "ses_") || strings.ContainsAny(id, " \t\r\n") {
		return "", "", fmt.Errorf("OpenCode session identity is unavailable")
	}
	return id, project, nil
}
