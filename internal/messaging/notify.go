package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/comms"
	"github.com/asheshgoplani/agent-deck/internal/intake"
	"github.com/asheshgoplani/agent-deck/internal/session"
	"github.com/asheshgoplani/agent-deck/internal/statedb"
)

// NotifyEnv is the store and the seams Notify calls. Resolve looks a
// recipient up by its session id.
type NotifyEnv struct {
	DB      *statedb.StateDB
	Resolve func(id string) (*session.Instance, error)
	Running func(*session.Instance) bool
	Intake  func(*session.Instance) (intake.Adapter, bool)
	Now     func() time.Time
}

// NotifyClaimLease covers one delivery plus the socket tail after its deadline, so no claim outlives its attempt.
const NotifyClaimLease = intake.DeliverTimeout + 15*time.Second

// NotifyStateChange runs Notify over the pending rows one state change wrote,
// whatever their lease, so the command that made the change pushes at once.
func NotifyStateChange(ctx context.Context, env *NotifyEnv, taskID string, seq int64) error {
	rows, err := env.DB.ListPendingTaskNotificationsForTask(taskID, seq)
	if err != nil {
		return fmt.Errorf("listing the notifications of task %s: %w", taskID, err)
	}
	return Notify(ctx, env, rows)
}

// notifyAfterCommit runs NotifyStateChange for a move that already
// committed: a failed push leaves its row pending, so it only logs.
func notifyAfterCommit(ctx context.Context, env *NotifyEnv, taskID string, seq int64) {
	if err := NotifyStateChange(ctx, env, taskID, seq); err != nil {
		messagingLog.Warn("task_notify_failed", slog.String("task_id", taskID), slog.Int64("state_seq", seq), slog.String("error", err.Error()))
	}
}

// Notify pushes each row's Message to its running recipient, claiming the
// row first so two callers never push one attempt twice.
func Notify(ctx context.Context, env *NotifyEnv, rows []statedb.TaskNotificationRow) error {
	var errs []error
	for _, row := range rows {
		if err := notifyOne(ctx, env, row); err != nil {
			errs = append(errs, fmt.Errorf("notifying %s of task %s: %w", row.RecipientSession, row.TaskID, err))
		}
	}
	return errors.Join(errs...)
}

func notifyOne(ctx context.Context, env *NotifyEnv, row statedb.TaskNotificationRow) error {
	inst, err := env.Resolve(row.RecipientSession)
	if err != nil {
		return err
	}
	if !env.Running(inst) {
		return nil
	}
	adapter, ok := env.Intake(inst)
	if !ok {
		return nil
	}
	claimed, err := env.DB.ClaimTaskNotification(row.TaskID, row.RecipientSession, row.StateSeq, row.Attempts, env.Now().Add(NotifyClaimLease))
	if err != nil || !claimed {
		return err
	}
	attempt := row.Attempts + 1
	m, err := env.DB.GetMessage(row.MessageID)
	if err != nil {
		return errors.Join(fmt.Errorf("reading notification message %s: %w", row.MessageID, err), recordRefusal(env, row, attempt))
	}
	receipt, err := intake.DeliverVia(ctx, adapter, inst, m.Text)
	if err != nil && receipt.State != comms.ReceiptFailed {
		receipt = intake.Receipt{State: comms.ReceiptFailed, Detail: err.Error()}
	}
	if receiptErr := env.DB.UpdateMessageReceipt(m.ID, receipt.State, receipt.Detail, env.Now()); receiptErr != nil {
		messagingLog.Warn("notification_receipt_write_failed", slog.String("message_id", m.ID), slog.String("error", receiptErr.Error()))
	}
	if receipt.State == comms.ReceiptTransportAccepted {
		return env.DB.MarkTaskNotificationDelivered(row.TaskID, row.RecipientSession, row.StateSeq)
	}
	return recordRefusal(env, row, attempt)
}

// recordRefusal leaves the row pending for the Core daemon's next retry, or parks it once the window has passed.
func recordRefusal(env *NotifyEnv, row statedb.TaskNotificationRow, attempt int) error {
	next, _ := RetryAt(attempt, row.CreatedAt)
	_, err := env.DB.RecordTaskNotificationResult(row.TaskID, row.RecipientSession, row.StateSeq, attempt, statedb.NotificationPending, next)
	return err
}
