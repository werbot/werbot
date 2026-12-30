package app

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// ownBucketConnect bounds the connection to an own recording bucket and the wait
// for the start of its answer.
const ownBucketConnect = 5 * time.Second

// allowOwnStorage is sdk.ErrLimitReached when the plan of orgID has no own
// recording bucket. It asks the source of plans, so nobody calls it in a
// transaction.
func (s *services) allowOwnStorage(ctx context.Context, orgID uuid.UUID) error {
	limits := s.Limits.For(ctx, orgID)
	return dbx.InOrgReadOnly(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		return limits.Check(ctx, tx, sdk.LimitOwnStorage)
	})
}
