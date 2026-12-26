package orgstate

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// requesterQueue ("WSUP") and a person make the advisory lock in which whoever decides about
// support access of that person, or signs them in, stands before their account is locked:
// decisions, new requests and sign-ins (SignIn) with others, the removal of the right of an
// instance admin alone. Nobody passes a
// waiter there, as they can at the row of the account, so the removal waits for those only
// that came before it. PostgreSQL keeps keys of two parts apart from those of one
// (support_end_queue), and no other lock has this first part. Two people whose second part
// is the same wait for each other and no more: a transaction stands in one such queue.
//
// It is the first lock of its transaction, before LockInstallation: whoever waits in it
// holds nothing. What was read before the wait has to be read again.
const requesterQueue = 0x57535550

// QueueDecision makes tx stand in the queue of requester with others.
func QueueDecision(ctx context.Context, tx pgx.Tx, requester uuid.UUID) error {
	return queueRequester(ctx, tx, "SELECT pg_advisory_xact_lock_shared($1, hashtext($2::uuid::text))", requester)
}

// QueueRemoval makes tx stand in the queue of requester alone.
func QueueRemoval(ctx context.Context, tx pgx.Tx, requester uuid.UUID) error {
	return queueRequester(ctx, tx, "SELECT pg_advisory_xact_lock($1, hashtext($2::uuid::text))", requester)
}

func queueRequester(ctx context.Context, tx pgx.Tx, lock string, requester uuid.UUID) error {
	if _, err := tx.Exec(ctx, lock, requesterQueue, requester); err != nil {
		return fmt.Errorf("orgstate: queue of a support requester: %w", err)
	}
	return nil
}
