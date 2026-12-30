package oauth_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

const setState = "UPDATE organization SET state = $2, purge_after = CASE $2 WHEN 'pending_deletion' THEN now() + interval '30 days' END WHERE id = $1"

// grantRefusals are the answers of cliGrants in a state: an approval and a
// profile name it, an exchange tells the client that its code is not good.
func grantRefusals(state error) map[string]string {
	out := map[string]string{}
	for name := range cliGrants {
		out[name] = state.Error()
	}
	maps.Copy(out, map[string]string{"code exchange": "invalid_grant", "MCP code exchange": "invalid_grant", "device code exchange": "invalid_grant"})
	return out
}

// TestCLIGrantInactiveOrg: an organization that is not active gives no CLI
// session, code or agent profile, also to a caller whose session is still there;
// the code is not spent and works once the organization is active again.
func TestCLIGrantInactiveOrg(t *testing.T) {
	for state, refusal := range map[string]error{orgstate.Suspended: orgstate.ErrSuspended, orgstate.Blocked: orgstate.ErrBlocked, orgstate.PendingDeletion: orgstate.ErrPendingDeletion} {
		want := grantRefusals(refusal)
		for name, g := range cliGrants {
			t.Run(name+", "+state, func(t *testing.T) {
				s := newPasswordStand(t)
				grant := g.prepare(t, s)
				live := func() (n int) {
					require.NoError(t, s.pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM cli_session) + (SELECT count(*) FROM oauth_auth_request WHERE user_id IS NOT NULL)
						+ (SELECT count(*) FROM oauth_device_code WHERE status = 'approved')`).Scan(&n))
					return n
				}
				before := live()
				exec(t, s.stand, setState, s.fx.OrgID, state)
				require.EqualError(t, grant(), want[name])
				assert.Equal(t, before, live())
				exec(t, s.stand, setState, s.fx.OrgID, orgstate.Active)
				exec(t, s.stand, "UPDATE oauth_device_code SET last_poll_at = NULL")
				require.NoError(t, grant(), "active again")
			})
		}
	}
}

// TestCLIGrantDuringSuspension: a grant that meets a suspension leaves no CLI
// session, code or profile, whichever commits first, and neither deadlocks.
func TestCLIGrantDuringSuspension(t *testing.T) {
	const gate = "SELECT 1 FROM organization WHERE id = $1 FOR UPDATE"
	want := grantRefusals(orgstate.ErrSuspended)
	for name, g := range cliGrants {
		s := newPasswordStand(t)
		suspend := func() error {
			return dbx.System(t.Context(), s.app, dbx.ReasonInstance, func(tx pgx.Tx) error {
				if _, err := tx.Exec(t.Context(), setState, s.fx.OrgID, orgstate.Suspended); err != nil {
					return err
				}
				return s.svc.RevokeOrgSessions(t.Context(), tx, s.fx.OrgID)
			})
		}
		t.Run(name+" before a suspension", func(t *testing.T) {
			first, second := dbtest.InOrder(t, s.pool, g.prepare(t, s), suspend, gate, s.fx.OrgID)
			require.NoError(t, first, "control: it succeeds")
			require.NoError(t, second)
			s.requireNothingLeft(t)
		})
		t.Run(name+" after a suspension", func(t *testing.T) {
			s = newPasswordStand(t)
			first, second := dbtest.InOrder(t, s.pool, suspend, g.prepare(t, s), gate, s.fx.OrgID)
			require.NoError(t, first)
			require.EqualError(t, second, want[name])
			s.requireNothingLeft(t)
		})
	}
}

// TestCodeExchangeBusyOrg: an exchange that waits too long for a change of its
// organization answers that the server is busy, not that the code is spent or the
// organization not active, and the same code works afterwards.
func TestCodeExchangeBusyOrg(t *testing.T) {
	for name, busy := range busyGrants {
		t.Run(name, func(t *testing.T) {
			s := newPasswordStand(t)
			grant := cliGrants[name].prepare(t, s)
			tx, err := s.pool.Begin(t.Context())
			require.NoError(t, err)
			defer tx.Rollback(context.Background()) //nolint:errcheck // a no-op after the rollback below
			_, err = tx.Exec(t.Context(), "SELECT 1 FROM organization WHERE id = $1 FOR UPDATE", s.fx.OrgID)
			require.NoError(t, err)
			require.EqualError(t, grant(), busy)
			require.NoError(t, tx.Rollback(t.Context()))
			exec(t, s.stand, "UPDATE oauth_device_code SET last_poll_at = NULL")
			require.NoError(t, grant(), "the same code")
		})
	}
}

// TestTokenExchangeInactiveOrg: a client whose organization stopped being active
// while the run started is told so and gets no token.
func TestTokenExchangeInactiveOrg(t *testing.T) {
	ag := newAgents(time.Hour)
	s := newAgentStand(t, ag)
	form := exchangeForm(sponsorToken(t, s, s.fx.MemberID))
	require.Equal(t, http.StatusOK, postToken(t, s, form, "").Status, "positive control")
	for _, refusal := range []error{orgstate.ErrSuspended, orgstate.ErrBlocked, orgstate.ErrPendingDeletion, orgstate.ErrPurging} {
		ag.err = fmt.Errorf("start: %w", refusal)
		res := postToken(t, s, form, "")
		assert.Equal(t, "invalid_grant", res.Error, refusal)
		assert.Equal(t, "organization is not active", res.Description, refusal)
		assert.Empty(t, res.AccessToken, refusal)
	}
}
