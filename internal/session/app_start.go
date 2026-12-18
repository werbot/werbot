package session

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session/dbq"
)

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
