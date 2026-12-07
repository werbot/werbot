package app

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/sdk"
)

// accessChannels is the channel queue of access: it hands an event to the
// approval channels of the modules. It reads s.modules at call time: access
// is built before the module host (initModules sets it); without one, or
// without channels, nothing is queued.
type accessChannels struct{ s *services }

func (a accessChannels) EnqueueTx(ctx context.Context, tx pgx.Tx, ev access.ChannelEvent) error {
	if a.s.modules == nil {
		return nil
	}
	return a.s.modules.EnqueueChannels(ctx, tx, sdk.Notification{OrgID: ev.OrgID, Kind: ev.Kind, Recipients: ev.Recipients,
		Approval: &sdk.Approval{ID: ev.ApprovalID, OrgID: ev.OrgID, Step: ev.Step}})
}
