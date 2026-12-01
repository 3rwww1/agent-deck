package session

import "github.com/asheshgoplani/agent-deck/internal/send"

// ResolveClaudeSocketTarget finds the Claude messaging socket of inst for
// `session send`. It resolves against the INSTANCE, not a bare session ID:
// the config dir is the one this instance actually runs under
// (account, conductor, group, profile, worker scratch — not $HOME/.claude,
// which is a different account's records whenever the session selects one),
// and the record is disambiguated by membership in this session's own tmux
// pane process tree rather than by which per-PID file was written most
// recently. Both corrections come from the maintainer review of #2100: the
// old resolver could address a live process belonging to another account or
// another window on the same conversation id.
//
// Every failure here is a pre-write refusal (*send.Unavailable), so the
// caller falls back to tmux exactly as it does for a dead pid. In
// particular a pane-tree probe error is ReasonNotInPaneTree, not a silent
// pass: an incomplete forest cannot prove membership, and guessing is the
// failure mode this function exists to remove.
//
// ClaudeSessionRecordsIn returns send.ClaudeSocketRecord (a type
// alias, not a separate struct — see claude_title_reconcile.go), so no
// field-by-field conversion is needed.
func ResolveClaudeSocketTarget(inst *Instance) (send.ClaudeSocketTarget, error) {
	if inst == nil {
		return send.ClaudeSocketTarget{}, &send.Unavailable{Reason: send.ReasonNoRecord}
	}
	claudeDir := ClaudeConfigDirForSend(inst)
	if claudeDir == "" {
		return send.ClaudeSocketTarget{}, &send.Unavailable{Reason: send.ReasonNoRecord}
	}

	records := ClaudeSessionRecordsIn(claudeDir, inst.ClaudeSessionID)
	if len(records) == 0 {
		return send.ClaudeSocketTarget{}, &send.Unavailable{Reason: send.ReasonNoRecord}
	}

	panePIDs, err := inst.PaneProcessTreePIDs()
	if err != nil {
		return send.ClaudeSocketTarget{}, &send.Unavailable{Reason: send.ReasonNotInPaneTree, Err: err}
	}

	rec, err := send.SelectClaudeSocketRecord(records, panePIDs)
	if err != nil {
		return send.ClaudeSocketTarget{}, err
	}
	// Same claudeDir the records came from: liveness, procStart, uid and the
	// key file must all be keyed to the account this instance runs under.
	return send.ResolveClaudeSocketTarget(rec, claudeDir)
}
