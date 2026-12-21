package session

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/dbq"
)

// RecheckCapability is reported among the connectors of a gateway instance that
// decides a session again after Start recorded it.
const RecheckCapability = "session-recheck"

// Rechecks reports whether the last heartbeat of the instance had
// RecheckCapability. Only then may its start wait: an older gateway would run
// a session whose access ended meanwhile. A missing instance does not have it,
// and with an error the answer is false.
func (s *Service) Rechecks(ctx context.Context, orgID, instanceID uuid.UUID) (ok bool, err error) {
	err = dbx.InOrg(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) (err error) {
		ok, err = newStore(tx).InstanceReports(ctx, dbq.InstanceReportsParams{ID: instanceID, OrgID: orgID, Capability: RecheckCapability})
		return err
	})
	return ok, err
}
