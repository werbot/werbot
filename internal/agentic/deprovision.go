package agentic

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/agentic/dbq"
)

// EndSponsorRuns ends, in tx, every running or paused run sponsored by
// sponsorID in orgID with reason, each audited agent.run.end by the system,
// and returns how many it ended. The status change rebuilds the snapshot,
// whose blocked runs cut the runs' sessions. A second call ends nothing.
func (s *Service) EndSponsorRuns(ctx context.Context, tx pgx.Tx, orgID, sponsorID uuid.UUID, reason string) (int64, error) {
	ids, err := dbq.New(tx).EndSponsorRuns(ctx, dbq.EndSponsorRunsParams{OrgID: orgID, SponsorUserID: sponsorID, EndReason: reason})
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := audit(ctx, tx, orgID, "system", nil, "agent.run.end", "agent_run", id, map[string]any{"reason": reason}); err != nil {
			return 0, err
		}
	}
	return int64(len(ids)), nil
}
