package session

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/dbq"
	"github.com/werbot/werbot/sdk"
)

// endLostPerOrg is how long EndLost works on one organization. A blocked one
// (a hook that waits, a locked session row) comes first in every run, since its
// sessions stay the oldest: without a limit of its own it would use up each
// run, a minute at most, and no other session would end.
//
// ponytail: six blocked organizations fill a run; close them in parallel if
// that ever happens.
const endLostPerOrg = 10 * time.Second

// endLostBatch is how many sessions one transaction of EndLost ends. A batch
// has to fit into endLostPerOrg, else it is rolled back in every run and its
// sessions never end. A session costs about 10 statements, one after the
// other, so 100 of them leave 10 ms for each: enough for a remote database.
const endLostBatch = 100

// EndLost closes, across all organizations, the open sessions whose instance
// was deleted or has been silent for lostAfter and tells the session hooks
// about each. Every organization has its own transactions and endLostPerOrg,
// the one with the oldest such session first: an error in one does not stop
// the others. A blocked organization, and those a stopped run did not reach,
// are tried again in every run.
func (s *Service) EndLost(ctx context.Context, lostAfter time.Duration) (int64, error) {
	return s.endLost(ctx, lostAfter, func(uuid.UUID) time.Duration { return endLostPerOrg })
}

// endLost is EndLost with perOrg for the time of each organization.
func (s *Service) endLost(ctx context.Context, lostAfter time.Duration, perOrg func(orgID uuid.UUID) time.Duration) (int64, error) {
	var orgs []uuid.UUID
	err := dbx.System(ctx, s.pool, dbx.ReasonMaintenance, func(tx pgx.Tx) (err error) {
		orgs, err = newStore(tx).LostSessionOrgs(ctx, lostAfter.Seconds())
		return err
	})
	var n int64
	for _, org := range orgs {
		if ctx.Err() != nil {
			return n, errors.Join(err, ctx.Err())
		}
		orgCtx, cancel := context.WithTimeout(ctx, perOrg(org))
		ended, orgErr := s.endLostOf(orgCtx, org, lostAfter)
		cancel()
		n, err = n+ended, errors.Join(err, orgErr)
	}
	return n, err
}

// endLostOf is EndLost for orgID, in batches: what a deadline cuts off is only
// the last one, so an organization with many lost sessions gets on in every run.
func (s *Service) endLostOf(ctx context.Context, orgID uuid.UUID, lostAfter time.Duration) (int64, error) {
	hooks := s.activeHooks(ctx, orgID)
	for n := int64(0); ; {
		ended, err := s.endLostBatchOf(ctx, orgID, hooks, lostAfter)
		if err != nil {
			return n, err
		}
		if n += ended; ended < endLostBatch {
			return n, nil
		}
	}
}

// endLostBatchOf ends at most endLostBatch lost sessions of orgID in one
// transaction and tells hooks about each.
func (s *Service) endLostBatchOf(ctx context.Context, orgID uuid.UUID, hooks []sdk.SessionHook, lostAfter time.Duration) (int64, error) {
	var n int64
	err := dbx.InOrg(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		rows, err := newStore(tx).EndLostSessions(ctx, dbq.EndLostSessionsParams{OrgID: orgID, LostAfterSecs: lostAfter.Seconds(), Batch: endLostBatch})
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := auditEnd(ctx, tx, "system", orgID, r.ResourceID, r.ID, reasonGatewayLost); err != nil {
				return err
			}
			runEndHooks(ctx, tx, hooks, orgID, r.ID)
		}
		n = int64(len(rows))
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}
