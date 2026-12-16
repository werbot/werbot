package agentic

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/agentic/dbq"
)

// EndSponsorRuns ends, in tx, every running or paused run sponsored by
// sponsorID in orgID with the reason sponsor_disabled, each audited
// agent.run.end by the system. The status change rebuilds the snapshot,
// whose blocked runs cut the runs' sessions. A second call ends nothing.
func (s *Service) EndSponsorRuns(ctx context.Context, tx pgx.Tx, orgID, sponsorID uuid.UUID) error {
	const reason = "sponsor_disabled"
	ids, err := dbq.New(tx).EndSponsorRuns(ctx, dbq.EndSponsorRunsParams{OrgID: orgID, SponsorUserID: sponsorID, EndReason: reason})
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := audit(ctx, tx, orgID, "system", nil, "agent.run.end", "agent_run", id, map[string]any{"reason": reason}); err != nil {
			return err
		}
	}
	return nil
}

// EndSessionRuns ends, in tx, every running or paused run opened by one of
// the CLI sessions ids (MCP clients, or token exchange subjects such as
// agent profiles), which the caller revoked for revokeReason:
// end_reason cli_session_revoked, each audited agent.run.end by the system
// with the session and the revoke. As with EndSponsorRuns, the snapshot
// rebuilt on the status change blocks the runs, so the gateways close
// their sessions (warm db_query and MCP streams too) without waiting for
// WarmIdle. A session that opened no run ends nothing.
func (s *Service) EndSessionRuns(ctx context.Context, tx pgx.Tx, ids []uuid.UUID, revokeReason string) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := dbq.New(tx).EndSessionRuns(ctx, ids)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := audit(ctx, tx, r.OrgID, "system", nil, "agent.run.end", "agent_run", r.ID, map[string]any{
			"reason": "cli_session_revoked", "cli_session_id": r.CliSessionID.String(), "revoke_reason": revokeReason}); err != nil {
			return err
		}
	}
	return nil
}
