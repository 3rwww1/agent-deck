package messaging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/comms"
	"github.com/asheshgoplani/agent-deck/internal/intake"
	"github.com/asheshgoplani/agent-deck/internal/logging"
	"github.com/asheshgoplani/agent-deck/internal/session"
	"github.com/asheshgoplani/agent-deck/internal/statedb"
)

// MaxMessageBytes caps the UTF-8 size of a Message's text.
const MaxMessageBytes = 64 << 10

var messagingLog = logging.ForComponent(logging.CompMessaging)

// startWait bounds the start of a stopped target under --start-if-stopped.
const startWait = 60 * time.Second

// SendRequest is one `message send`. ETA and PushCmd are the raw flag values,
// empty when unset.
type SendRequest struct {
	Target         string
	Text           string
	ExpectResult   bool
	TaskID         string
	ContextID      string
	ETA            string
	PushCmd        string
	StartIfStopped bool
}

// Sender is the caller's AGENTDECK_INSTANCE_ID and AGENTDECK_PROFILE.
type Sender struct {
	InstanceID string
	Profile    string
}

// SendEnv is the store and the seams Send calls. Resolve returns an
// *Error with CodeNotFound or CodeAmbiguous when the target names no single session.
type SendEnv struct {
	DB                *statedb.StateDB
	Profile           string
	Sender            Sender
	Resolve           func(target string) (*session.Instance, error)
	Running           func(*session.Instance) bool
	Start             func(context.Context, *session.Instance) error
	CoreDaemonRunning func() bool
	Intake            func(*session.Instance) (intake.Adapter, bool)
	Now               func() time.Time
	NewID             func() string
}

// SendResult is what a send stored and reached; Task is nil for a plain Message.
type SendResult struct {
	Message statedb.MessageRow
	Task    *statedb.TaskRow
	Receipt intake.Receipt
}

// checkedSend is a request that passed every check, with its flags parsed.
type checkedSend struct {
	target  *session.Instance
	adapter intake.Adapter
	reply   *statedb.TaskRow
	eta     time.Time
	argv    []byte
	running bool
}

// Send runs the checks of contracts/cli.md in order, records the Message and
// any Task, starts the target when asked and delivers through its Native intake.
func Send(ctx context.Context, env *SendEnv, req SendRequest) (*SendResult, error) {
	now := env.Now()
	c, err := checkSend(env, req, now)
	if err != nil {
		return nil, err
	}
	from := ""
	if env.Sender.Profile == env.Profile {
		from = env.Sender.InstanceID
	}
	m, task, targets, err := sendRows(env, req, c, from, now)
	if err != nil {
		return nil, err
	}
	if err := env.DB.InsertMessageWithTask(&m, task, targets); err != nil {
		return nil, fmt.Errorf("recording the message to %s: %w", c.target.ID, err)
	}
	via := "intake"
	session.SpoolCommsSend(from, c.target.ID, req.Text, via, m.ID)

	receipt, failure := deliver(ctx, env, c, req.Text)
	m.Receipt, m.ReceiptDetail = receipt.State, receipt.Detail
	// A lost receipt write never undoes a delivery or leaves a new Task open.
	receiptErr := env.DB.UpdateMessageReceipt(m.ID, receipt.State, receipt.Detail, env.Now())
	if receiptErr != nil {
		receiptErr = fmt.Errorf("recording the receipt of message %s: %w", m.ID, receiptErr)
	}
	session.SpoolCommsDelivery(from, c.target.ID, m.ID, ledgerState(receipt), via, receipt.Detail, false)

	res := &SendResult{Message: m, Receipt: receipt}
	if failure != nil {
		if task != nil {
			moved, err := failNewTask(env, task.ID, failure.taskReason)
			if err != nil {
				return nil, errors.Join(err, receiptErr)
			}
			res.Task = moved.Task
			if moved.Applied {
				notifyAfterCommit(ctx, env.notifyEnv(), task.ID, moved.Seq)
			}
		}
		failed := &Error{Code: CodeIntakeFailed, Message: fmt.Sprintf("delivering to %s: %s", c.target.ID, failure.message), Data: res}
		if receiptErr != nil {
			return nil, errors.Join(failed, receiptErr)
		}
		return nil, failed
	}
	if receiptErr != nil {
		messagingLog.Warn("message_receipt_write_failed", slog.String("message_id", m.ID), slog.String("error", receiptErr.Error()))
	}
	switch {
	case task != nil:
		res.Task, err = env.DB.GetTask(task.ID)
	case c.reply != nil:
		res.Task, err = resumeReplyTask(env, c.reply)
	}
	if err != nil {
		return nil, fmt.Errorf("reading the task of message %s: %w", m.ID, err)
	}
	return res, nil
}

func checkSend(env *SendEnv, req SendRequest, now time.Time) (*checkedSend, error) {
	c := &checkedSend{}
	if req.Text == "" {
		return nil, errorf(CodeInvalidInput, "message text is empty")
	}
	if n := len(req.Text); n > MaxMessageBytes {
		return nil, errorf(CodeMessageTooLarge, "message text is %d bytes, past the %d byte limit: write it to a file and send its path", n, MaxMessageBytes)
	}
	if req.TaskID != "" && (req.ETA != "" || req.PushCmd != "") {
		return nil, errorf(CodeInvalidInput, "--task cannot be combined with --eta or --push-cmd")
	}
	if (req.ETA != "" || req.PushCmd != "") && !req.ExpectResult && req.TaskID == "" {
		return nil, errorf(CodeInvalidInput, "--eta and --push-cmd need --expect-result")
	}
	var err error
	if c.eta, err = parseETA(req.ETA, now); err != nil {
		return nil, err
	}
	if c.argv, err = parsePushCmd(req.PushCmd); err != nil {
		return nil, err
	}

	if c.target, err = env.Resolve(req.Target); err != nil {
		return nil, err
	}
	if c.target.Tool == "shell" || c.target.Tool == "pi" {
		return nil, errorf(CodeNotAnAgentSession, "session %s runs %s, which is not an agent", c.target.ID, c.target.Tool)
	}
	adapter, ok := env.Intake(c.target)
	if !ok {
		return nil, errorf(CodeNotAnAgentSession, "session %s has no native intake", c.target.ID)
	}
	c.adapter = adapter

	if err := checkTaskAndContext(env, req, c); err != nil {
		return nil, err
	}
	if (req.ETA != "" || req.PushCmd != "") && !env.CoreDaemonRunning() {
		return nil, errorf(CodeCoreDaemonRequired, "--eta and --push-cmd need a running Core daemon: start agent-deck daemon serve")
	}
	c.running = env.Running(c.target)
	if !c.running && !req.StartIfStopped {
		return nil, errorf(CodeSessionStopped, "session stopped")
	}
	return c, nil
}

func checkTaskAndContext(env *SendEnv, req SendRequest, c *checkedSend) error {
	if req.TaskID != "" {
		t, err := env.DB.GetTask(req.TaskID)
		if errors.Is(err, sql.ErrNoRows) {
			return errorf(CodeNotFound, "task %s not found", req.TaskID)
		}
		if err != nil {
			return fmt.Errorf("reading task %s: %w", req.TaskID, err)
		}
		if statedb.IsTerminalTaskState(t.State) {
			return errorf(CodeTaskTerminal, "task %s is already %s", t.ID, t.State)
		}
		if t.AgentSession != c.target.ID {
			return errorf(CodeInvalidInput, "task %s belongs to session %s, not %s", t.ID, t.AgentSession, c.target.ID)
		}
		c.reply = t
	}
	if req.ContextID == "" {
		return nil
	}
	known, err := env.DB.ContextExists(req.ContextID)
	if err != nil {
		return fmt.Errorf("checking context %s: %w", req.ContextID, err)
	}
	if !known {
		return errorf(CodeContextUnknown, "context %s was never issued", req.ContextID)
	}
	if c.reply != nil && c.reply.ContextID != req.ContextID {
		return errorf(CodeInvalidInput, "task %s is in context %s, not %s", c.reply.ID, c.reply.ContextID, req.ContextID)
	}
	return nil
}

func parseETA(raw string, now time.Time) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return time.Time{}, errorf(CodeInvalidInput, "--eta %s is neither an RFC 3339 time nor a positive duration", raw)
	}
	return now.Add(d), nil
}

func parsePushCmd(raw string) ([]byte, error) {
	if raw == "" {
		return nil, nil
	}
	var argv []string
	if err := json.Unmarshal([]byte(raw), &argv); err != nil || len(argv) == 0 || argv[0] == "" {
		return nil, errorf(CodeInvalidInput, "--push-cmd must be a JSON array of strings naming a command")
	}
	out, err := json.Marshal(argv)
	if err != nil {
		return nil, fmt.Errorf("encoding --push-cmd: %w", err)
	}
	return out, nil
}

func sendRows(env *SendEnv, req SendRequest, c *checkedSend, from string, now time.Time) (statedb.MessageRow, *statedb.TaskRow, []statedb.PushTargetRow, error) {
	contextID := req.ContextID
	if contextID == "" && c.reply != nil {
		contextID = c.reply.ContextID
	}
	if contextID == "" {
		contextID = env.NewID()
	}
	ext := map[string]any{}
	if req.ExpectResult {
		ext["expectsResult"] = true
	}
	if !c.eta.IsZero() {
		ext["eta"] = c.eta.UTC().Format(time.RFC3339Nano)
	}
	var extJSON []byte
	if len(ext) > 0 {
		var err error
		if extJSON, err = json.Marshal(ext); err != nil {
			return statedb.MessageRow{}, nil, nil, fmt.Errorf("encoding the message extension: %w", err)
		}
	}
	m := statedb.MessageRow{
		ID: env.NewID(), Kind: statedb.MessageKindMessage, Role: statedb.MessageRoleUser,
		FromSession: from, ToSession: c.target.ID, TaskID: req.TaskID, ContextID: contextID,
		Text: req.Text, ExtJSON: extJSON, Receipt: comms.ReceiptAttempted, CreatedAt: now, UpdatedAt: now,
	}
	if !req.ExpectResult || c.reply != nil {
		return m, nil, nil, nil
	}
	task := &statedb.TaskRow{
		ID: env.NewID(), ContextID: contextID, State: "submitted", CreatedByMessageID: m.ID,
		AgentSession: c.target.ID, ClientSession: from, ETA: c.eta, CreatedAt: now, UpdatedAt: now,
	}
	var targets []statedb.PushTargetRow
	if c.argv != nil {
		targets = append(targets, statedb.PushTargetRow{ID: env.NewID(), TaskID: task.ID, ArgvJSON: c.argv, CreatedAt: now})
	}
	return m, task, targets, nil
}

// deliveryFailure keeps the contract's fixed Task reason apart from the cause shown to the caller.
type deliveryFailure struct {
	taskReason string
	message    string
}

// deliver starts the target when it is stopped, then hands the text to its
// Native intake once. The failure is nil on success.
func deliver(ctx context.Context, env *SendEnv, c *checkedSend, text string) (intake.Receipt, *deliveryFailure) {
	if !c.running {
		startCtx, cancel := context.WithTimeout(ctx, startWait)
		err := env.Start(startCtx, c.target)
		cancel()
		if err != nil {
			const reason = "agent session did not start"
			return intake.Receipt{State: comms.ReceiptFailed, Detail: err.Error()}, &deliveryFailure{taskReason: reason, message: reason + ": " + err.Error()}
		}
	}
	receipt, err := intake.DeliverVia(ctx, c.adapter, c.target, text)
	if err == nil && receipt.State != comms.ReceiptFailed {
		return receipt, nil
	}
	if receipt.State != comms.ReceiptFailed {
		receipt = intake.Receipt{State: comms.ReceiptFailed, Detail: err.Error()}
	}
	if receipt.Detail == "" && err != nil {
		receipt.Detail = err.Error()
	}
	reason := "delivery failed: " + receipt.Detail
	return receipt, &deliveryFailure{taskReason: reason, message: reason}
}

func ledgerState(r intake.Receipt) string {
	if r.State == comms.ReceiptFailed {
		return comms.StateFailed
	}
	return comms.StateTyped
}

// failNewTask fails the Task this send created, only on the seq its insert
// wrote, so a state the Agent session reported in between stands.
func failNewTask(env *SendEnv, taskID, reason string) (*TransitionResult, error) {
	var created int64
	res, err := Transition(env.DB, taskID, "failed", TransitionOpts{Reason: reason, ExpectSeq: &created, Now: env.Now, NewID: env.NewID})
	if err != nil {
		return nil, fmt.Errorf("failing task %s after its delivery failed: %w", taskID, err)
	}
	return res, nil
}

func (env *SendEnv) notifyEnv() *NotifyEnv {
	return &NotifyEnv{DB: env.DB, Resolve: env.Resolve, Running: env.Running, Intake: env.Intake, Now: env.Now}
}

// resumeReplyTask moves an input_required Task back to working once its reply
// was accepted, only on the seq the checks read.
func resumeReplyTask(env *SendEnv, t *statedb.TaskRow) (*statedb.TaskRow, error) {
	if t.State != "input_required" {
		return env.DB.GetTask(t.ID)
	}
	seen := t.StateSeq
	res, err := Transition(env.DB, t.ID, "working", TransitionOpts{ExpectSeq: &seen, Now: env.Now, NewID: env.NewID})
	if err != nil {
		return nil, fmt.Errorf("resuming task %s after its reply: %w", t.ID, err)
	}
	return res.Task, nil
}
