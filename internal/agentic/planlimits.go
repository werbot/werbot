package agentic

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/agentic/dbq"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/sdk"
)

// insertAgent inserts an agent when org has room for one more. The limit is
// checked before the insert in every creation, so two creations of one name
// never wait for each other. A taken name is pgx.ErrNoRows. Support sponsors no
// agent, whoever asks for one: it would take a place of the plan.
func insertAgent(ctx context.Context, st *dbq.Queries, tx pgx.Tx, org limits.Org, arg dbq.InsertAgentParams) (dbq.Agent, error) {
	if err := org.Check(ctx, tx, sdk.LimitActiveAgents); err != nil {
		return dbq.Agent{}, err
	}
	row, err := st.InsertAgent(ctx, arg)
	if err == nil && row.Support {
		err = errSupportSponsor
	}
	return row.Agent, err
}

// insertOrGetAgent is insertAgent that returns the agent of a taken name.
// The name may have come, and taken the last place, while the check waited.
func insertOrGetAgent(ctx context.Context, st *dbq.Queries, tx pgx.Tx, org limits.Org, arg dbq.InsertAgentParams) (row dbq.Agent, created bool, err error) {
	row, err = insertAgent(ctx, st, tx, org, arg)
	if !errors.Is(err, pgx.ErrNoRows) && !errors.Is(err, sdk.ErrLimitReached) {
		return row, err == nil, err
	}
	found, getErr := getAgent(ctx, st, dbq.GetAgentByNameParams{OrgID: arg.OrgID, SponsorUserID: arg.SponsorUserID, Name: arg.Name})
	if errors.Is(getErr, pgx.ErrNoRows) {
		return row, false, err
	}
	return found, false, getErr
}

// getAgent returns the agent of a name. One of support, from before, is refused.
func getAgent(ctx context.Context, st *dbq.Queries, arg dbq.GetAgentByNameParams) (dbq.Agent, error) {
	row, err := st.GetAgentByName(ctx, arg)
	if err == nil && row.Support {
		err = errSupportSponsor
	}
	return row.Agent, err
}

// statusLimits are the limits for checkUnfreeze of a change to status. Only
// an unfreeze needs them: a freeze never waits for the source of plans.
func (s *Service) statusLimits(ctx context.Context, orgID uuid.UUID, status string) limits.Org {
	if status != "active" {
		return limits.Org{}
	}
	return s.cfg.PlanLimits.For(ctx, orgID)
}

// checkUnfreeze refuses to make the frozen agent row active when org has no
// place for it; one active in the last 30 days still holds its place. row is
// locked before the limit: no creation locks an agent that exists.
func checkUnfreeze(ctx context.Context, tx pgx.Tx, org limits.Org, row dbq.Agent, status string) error {
	if row.Status != "frozen" || status != "active" {
		return nil
	}
	return org.CheckSubject(ctx, tx, sdk.LimitActiveAgents, row.ID)
}
