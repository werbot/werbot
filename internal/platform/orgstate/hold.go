package orgstate

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/dbx"
)

// holdFor is how long a job of a blocked organization waits before it looks again.
const holdFor = 10 * time.Minute

// HoldWhileBlocked is for a job that is about to tell a person or another system something
// of orgID: while the organization is blocked nothing leaves it, and the error puts the job
// back into the queue (river.JobSnooze), which is no attempt.
func HoldWhileBlocked(ctx context.Context, pool *pgxpool.Pool, orgID uuid.UUID) error {
	var blocked bool
	if err := dbx.InOrg(ctx, pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM organization WHERE id = $1 AND state = $2)", orgID, Blocked).Scan(&blocked)
	}); err != nil {
		return fmt.Errorf("orgstate: is the organization blocked: %w", err)
	}
	if blocked {
		return river.JobSnooze(holdFor)
	}
	return nil
}
