package session

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session/dbq"
)

// appSessionArgs refuses an http session or an https front without an app
// session, and an app session on any other kind (defence in depth: the
// gateway opens http sessions only from an app session). A child has rules of
// its own (childArgs).
func (p *Start) appSessionArgs() error {
	if p.ParentID != nil {
		return p.childArgs()
	}
	needs := p.Kind == "http" || p.Front == "https"
	if needs != (p.AppSessionID != nil) || p.AppSessionID != nil && p.Kind != "http" {
		return fmt.Errorf("app session required exactly for an http session: %w", apperr.ErrInvalidArgument)
	}
	return nil
}

var errAppSessionLink = fmt.Errorf("app session not live for this session: %w", apperr.ErrPermissionDenied)

// checkAppSession refuses p when it names an app session that is not live
// for its user, resource, pool and agent run; p without one checks nothing.
func checkAppSession(ctx context.Context, tx pgx.Tx, p Start) error {
	if p.AppSessionID == nil {
		return nil
	}
	live, err := dbq.New(tx).LiveAppSessionOf(ctx, dbq.LiveAppSessionOfParams{ID: *p.AppSessionID, OrgID: p.OrgID,
		UserID: p.UserID, ResourceID: p.ResourceID, GatewayID: p.GatewayID, AgentRunID: p.AgentRunID})
	if err != nil {
		return err
	}
	if !live {
		return errAppSessionLink
	}
	return nil
}
