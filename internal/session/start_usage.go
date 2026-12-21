package session

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/usage"
)

// recordStart marks who the session of p shows to be active: its person, or the
// agent of its run. The sponsor of a run never stands in for the agent: a run
// that was not found counts nobody.
func recordStart(ctx context.Context, tx pgx.Tx, p Start, agent *uuid.UUID) error {
	switch {
	case p.AgentRunID == nil:
		return usage.Record(ctx, tx, p.OrgID, usage.KindHuman, p.UserID)
	case agent != nil:
		return usage.Record(ctx, tx, p.OrgID, usage.KindAgent, *agent)
	}
	return nil
}
