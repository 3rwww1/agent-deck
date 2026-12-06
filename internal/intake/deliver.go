package intake

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/session"
)

// DeliverTimeout bounds one delivery: the claim leases are sized from it.
const DeliverTimeout = 15 * time.Second

// Deliver hands text to inst's Native intake within DeliverTimeout. Every
// failure, the deadline included, comes back as a failed Receipt.
func Deliver(ctx context.Context, inst *session.Instance, text string) (Receipt, error) {
	a, ok := For(inst)
	if !ok {
		return failed(ErrNoAdapter), ErrNoAdapter
	}
	return DeliverVia(ctx, a, inst, text)
}

// DeliverVia is Deliver through an adapter the caller already resolved.
func DeliverVia(ctx context.Context, a Adapter, inst *session.Instance, text string) (Receipt, error) {
	return deliverWithin(ctx, a, inst, text, DeliverTimeout)
}

func deliverWithin(ctx context.Context, a Adapter, inst *session.Instance, text string, limit time.Duration) (Receipt, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	r, err := a.Deliver(ctx, inst, text)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("delivery timed out after %s: %w", limit, err)
		return failed(err), err
	}
	return r, err
}
