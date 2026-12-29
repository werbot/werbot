package modules

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/usage"
	"github.com/werbot/werbot/sdk"
)

func (m *module) Usage() sdk.Usage { return hostUsage{m: m} }

// hostUsage is sdk.Usage over usage_daily.
type hostUsage struct {
	sdk.Implemented
	m *module
}

func (u hostUsage) Active(ctx context.Context, orgID uuid.UUID, from, to time.Time) (sdk.UsageCounts, error) {
	var c usage.Counts
	err := u.m.InOrg(ctx, orgID, func(tx pgx.Tx) (err error) {
		c, err = usage.Active(ctx, tx, orgID, from, to)
		return err
	})
	return sdk.UsageCounts(c), err
}

func (m *module) Limits() sdk.Limits { return hostLimits{m: m} }

// hostLimits is sdk.Limits over the limit service.
type hostLimits struct {
	sdk.Implemented
	m *module
}

// Check asks for the plan before its transaction takes a connection. The
// transaction is its own, so its lock ends before the module creates
// anything: the answer is advice, not a reservation.
func (l hostLimits) Check(ctx context.Context, orgID uuid.UUID, limit sdk.Limit) error {
	if orgID == uuid.Nil {
		return dbx.ErrNoOrg
	}
	org := l.m.host.cfg.Limits.For(ctx, orgID)
	check := func(tx pgx.Tx) error { return org.Check(ctx, tx, limit) }
	if limit == sdk.LimitChildOrganizations { // orgID does not see its children
		return l.m.onPool(ctx, orgID, func(pool *pgxpool.Pool) error { return dbx.System(ctx, pool, dbx.ReasonModule, check) })
	}
	return l.m.InOrg(ctx, orgID, check)
}

// AuditRetention asks for the plan before its transaction, like Check, but
// takes only an answer of now (ForDeletion): the caller deletes or reports by it.
func (l hostLimits) AuditRetention(ctx context.Context, orgID uuid.UUID) (keep time.Duration, err error) {
	if orgID == uuid.Nil {
		return 0, dbx.ErrNoOrg
	}
	org, err := l.m.host.cfg.Limits.ForDeletion(ctx, orgID)
	if err != nil {
		return 0, err
	}
	err = l.m.InOrg(ctx, orgID, func(tx pgx.Tx) (err error) {
		keep, err = org.Retention(ctx, tx, sdk.LimitAuditRetentionDays, l.m.host.cfg.AuditRetention)
		return err
	})
	return keep, err
}
