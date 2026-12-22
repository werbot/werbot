package modules

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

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
	return l.m.InOrg(ctx, orgID, func(tx pgx.Tx) error { return org.Check(ctx, tx, limit) })
}
