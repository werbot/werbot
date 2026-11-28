package dbquery

import (
	"context"
	"time"
)

// approvalPoll is how often a query that waits for an approval runs again on
// a gateway in retry mode.
const approvalPoll = 5 * time.Second

// pollApproval runs try until it answers other than pending_approval, every
// approvalPoll for up to pendingAfter, then answers the last
// pending_approval. A gateway in retry mode refuses a query that needs an
// approval at once and lets the same text through once it is approved. A
// call that ends while it waits answers the last pending_approval too.
func pollApproval(ctx context.Context, try func(ctx context.Context) (Result, error)) (Result, error) {
	deadline := time.Now().Add(pendingAfter)
	for {
		res, err := try(ctx)
		if err != nil || res.Status != StatusPending || time.Now().Add(approvalPoll).After(deadline) {
			return res, err
		}
		select {
		case <-ctx.Done():
			return res, nil
		case <-time.After(approvalPoll):
		}
	}
}
