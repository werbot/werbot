package identity

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
)

// revokeOrgState is the revoke_reason of the CLI sessions of an organization that
// stopped being active.
const revokeOrgState = "org_state"

// RevokeOrgSessions signs everybody out of orgID in the caller's tx, which runs as
// werbot_system and holds the row of the organization: it ends the cookie sessions
// with the CLI codes they approved, then the CLI sessions, agent profiles and
// MCP clients, and the agent runs these opened. Sessions of the same people in
// other organizations go on. The CLI sessions come after the codes, as in
// revokeSessions.
func (s *Service) RevokeOrgSessions(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	st := newStore(tx)
	if err := st.DeleteOrgSessions(ctx, orgID); err != nil {
		return err
	}
	cli, err := st.RevokeOrgCLISessions(ctx, dbq.RevokeOrgCLISessionsParams{Reason: revokeOrgState, OrgID: orgID})
	if err != nil {
		return err
	}
	return s.endSessionRuns(ctx, tx, cli, revokeOrgState)
}
