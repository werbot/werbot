package app

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/supportaccess"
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
	if ev.Channel != "" {
		return a.s.modules.EnqueueChannel(ctx, tx, ev.Channel, ev.RequesterID, sdk.Notification{OrgID: ev.OrgID, Kind: ev.Kind, Recipients: ev.Recipients})
	}
	return a.s.modules.EnqueueChannels(ctx, tx, sdk.Notification{OrgID: ev.OrgID, Kind: ev.Kind, Recipients: ev.Recipients,
		Approval: &sdk.Approval{ID: ev.ApprovalID, OrgID: ev.OrgID, Step: ev.Step}})
}

// agenticChannels is the channel queue of agentic: its events carry their
// texts, so the job keeps them. Like accessChannels it reads s.modules at
// call time.
type agenticChannels struct{ s *services }

func (a agenticChannels) EnqueueTx(ctx context.Context, tx pgx.Tx, ev agentic.ChannelEvent) error {
	if a.s.modules == nil {
		return nil
	}
	return a.s.modules.EnqueueChannels(ctx, tx, sdk.Notification{OrgID: ev.OrgID, Kind: ev.Kind, Recipients: ev.Recipients,
		Title: ev.Title, Text: ev.Text, URL: ev.URL})
}

// supportChannels is the channel queue of supportaccess. Its events carry their texts,
// as those of agenticChannels. Like accessChannels it reads s.modules at call time.
type supportChannels struct{ s *services }

func (c supportChannels) EnqueueTx(ctx context.Context, tx pgx.Tx, ev supportaccess.ChannelEvent) error {
	if c.s.modules == nil {
		return nil
	}
	return c.s.modules.EnqueueChannels(ctx, tx, sdk.Notification{OrgID: ev.OrgID, Kind: ev.Kind, Recipients: ev.Recipients,
		Title: ev.Title, Text: ev.Text, URL: ev.URL})
}
