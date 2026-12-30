package session

import (
	"net/netip"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

// setState puts the organization of e in state.
func (e env) setState(t *testing.T, state string) {
	t.Helper()
	e.exec(t, "UPDATE organization SET state = $2, purge_after = CASE $2 WHEN 'pending_deletion' THEN now() + interval '30 days' END WHERE id = $1", e.org, state)
}

// TestStartRejectsInactiveOrg: no session starts in an organization that is not
// active, and a refused start records nothing; another organization's sessions
// start. The sessions that were open go on counting and end.
func TestStartRejectsInactiveOrg(t *testing.T) {
	e := setup(t)
	orgB := dbtest.Org(t, e.pool)
	gwB := dbtest.Gateway(t, e.pool, orgB, "edge")
	ip := netip.MustParseAddr("10.0.0.1")
	a := Start{OrgID: e.org, UserID: e.user, ResourceID: e.res, GatewayID: e.gw, InstanceID: e.a, ClientIP: ip}
	b := Start{OrgID: orgB, UserID: dbtest.User(t, e.pool, orgB, "member"), ResourceID: dbtest.Resource(t, e.pool, orgB, "web", nil),
		GatewayID: gwB, InstanceID: dbtest.Instance(t, e.pool, orgB, gwB), ClientIP: ip}
	count := func(sql string) (n int) {
		require.NoError(t, e.sys.QueryRow(t.Context(), sql, e.org).Scan(&n))
		return n
	}
	const sessions, audits = "SELECT count(*) FROM session WHERE org_id = $1",
		"SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'session.start'"

	for state, want := range map[string]error{orgstate.Suspended: orgstate.ErrSuspended, orgstate.Blocked: orgstate.ErrBlocked, orgstate.PendingDeletion: orgstate.ErrPendingDeletion} {
		t.Run(state, func(t *testing.T) {
			e.setState(t, orgstate.Active)
			open, err := e.svc.Start(t.Context(), a)
			require.NoError(t, err)
			missing, err := e.svc.Start(t.Context(), a)
			require.NoError(t, err)
			e.exec(t, "UPDATE session SET started_at = now() - interval '1 hour' WHERE id = $1", missing)
			before := count(sessions)

			e.setState(t, state)
			_, err = e.svc.Start(t.Context(), a)
			require.ErrorIs(t, err, want)
			require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
			assert.Equal(t, before, count(sessions))
			assert.Equal(t, before, count(audits))
			_, err = e.svc.Start(t.Context(), b)
			require.NoError(t, err, "organization B")

			require.NoError(t, e.svc.UpdateCounters(t.Context(), e.org, e.a, []Counters{{SessionID: open, BytesUp: 7}}))
			var up int64
			require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT bytes_up FROM session WHERE id = $1", open).Scan(&up))
			assert.EqualValues(t, 7, up)
			n, err := e.svc.EndMissing(t.Context(), e.org, e.a, []uuid.UUID{open}, "gateway_lost")
			require.NoError(t, err)
			assert.EqualValues(t, 1, n)
			require.NoError(t, e.svc.End(t.Context(), e.org, e.a, open, "access_revoked", nil, nil))
			assert.Equal(t, "access_revoked", *e.ended(t, open))
		})
	}
	e.setState(t, orgstate.Active)
	_, err := e.svc.Start(t.Context(), a)
	require.NoError(t, err, "resumed")
}
