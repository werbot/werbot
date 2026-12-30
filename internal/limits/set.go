package limits

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/limits/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/sdk"
)

// The functions of this file work in the caller's tx, which runs as werbot_system. The
// caller checks who may run them and which limits, and audits who did it.

// errNotSet refuses to take away what Set did not give.
var errNotSet = fmt.Errorf("quota not set: %w", apperr.ErrNotFound)

// Set gives orgID the limit l beside its plan; a value below 0 takes it away, without one
// that is apperr.ErrNotFound. It can only lower the limit of the plan, and it counts from
// the next check after tx (Org.Value).
// While the plan is not known no limit is checked, this one neither (Service.For).
// setBy names who sets it, in 1 to 128 characters.
func Set(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, l sdk.Limit, value int64, setBy string) error {
	q := dbq.New(tx)
	var n int64
	var err error
	if value < 0 {
		n, err = q.DeleteOrgLimit(ctx, dbq.DeleteOrgLimitParams{OrgID: orgID, LimitKey: string(l)})
	} else {
		n, err = q.SetOrgLimit(ctx, dbq.SetOrgLimitParams{OrgID: orgID, LimitKey: string(l), Value: value, SetBy: setBy})
	}
	if err == nil && n == 0 {
		return errNotSet
	}
	if err == nil {
		_, err = tx.Exec(ctx, "SELECT pg_notify($1, $2)", pgnotify.OrgPlanChanged, orgID.String())
	}
	if err != nil {
		return fmt.Errorf("limits: set %s: %w", l, err)
	}
	return nil
}

// List returns the limits that Set gave the organizations orgIDs, not those of their
// plans. An organization without one is missing.
func List(ctx context.Context, tx pgx.Tx, orgIDs []uuid.UUID) (map[uuid.UUID]map[sdk.Limit]int64, error) {
	rows, err := dbq.New(tx).ListLimitsOfOrgs(ctx, orgIDs)
	if err != nil {
		return nil, fmt.Errorf("limits: list: %w", err)
	}
	out := map[uuid.UUID]map[sdk.Limit]int64{}
	for _, r := range rows {
		if out[r.OrgID] == nil {
			out[r.OrgID] = map[sdk.Limit]int64{}
		}
		out[r.OrgID][sdk.Limit(r.Limit)] = r.Value
	}
	return out, nil
}
