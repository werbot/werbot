package session_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestTerminateSupportSessionsInPortions: a call asks 2000 sessions of the access to end
// and says that there are more, until none is left. Each gets one event and one NOTIFY. A
// session that somebody else is changing is passed over and comes with a later call.
// Sessions of another access, of a member and of B stay.
func TestTerminateSupportSessionsInPortions(t *testing.T) {
	e := newTermEnv(t)
	ctx, request, other := t.Context(), uuid.New(), uuid.New()
	add := func(org, user, instance, request uuid.UUID, n int) {
		t.Helper()
		_, err := e.sys.Exec(ctx, `INSERT INTO session (org_id, user_id, gateway_instance_id, client_ip, support_request_id)
			SELECT $1, $2, $3, '10.0.0.1', $4 FROM generate_series(1, $5::int)`, org, user, instance, request, n)
		require.NoError(t, err)
	}
	add(e.a.OrgID, e.a.MemberID, e.a.InstanceID, request, 2500)
	add(e.a.OrgID, e.a.MemberID, e.a.InstanceID, other, 1)
	add(e.b.OrgID, e.b.MemberID, e.b.InstanceID, request, 1)
	count := func(sql string, args ...any) (n int) {
		t.Helper()
		require.NoError(t, e.sys.QueryRow(ctx, sql, args...).Scan(&n))
		return n
	}
	asked := func() int { return count("SELECT count(*) FROM session WHERE terminate_requested_at IS NOT NULL") }
	call := func() (more bool) {
		t.Helper()
		require.NoError(t, dbx.System(ctx, e.pool, dbx.ReasonSupport, func(tx pgx.Tx) (err error) {
			more, err = e.svc.TerminateSupportSessions(ctx, tx, e.a.OrgID, request, "support_access")
			return err
		}))
		return more
	}

	held, err := e.sys.Begin(ctx)
	require.NoError(t, err)
	defer held.Rollback(ctx) //nolint:errcheck // ends the lock
	_, err = held.Exec(ctx, "SELECT FROM session WHERE id = (SELECT id FROM session WHERE org_id = $1 AND support_request_id = $2 LIMIT 1) FOR UPDATE", e.a.OrgID, request)
	require.NoError(t, err)
	assert.True(t, call())
	assert.Equal(t, 2000, asked())
	assert.False(t, call(), "without a wait for the session that is held")
	assert.Equal(t, 2499, asked())
	require.NoError(t, held.Rollback(ctx))
	assert.False(t, call())
	assert.Equal(t, 2500, asked())
	assert.False(t, call())

	const mine = "org_id = $1 AND support_request_id = $2 AND terminate_reason = 'support_access'"
	assert.Equal(t, 2500, count("SELECT count(*) FROM session WHERE "+mine, e.a.OrgID, request))
	assert.Equal(t, 2500, count(`SELECT count(DISTINCT target_id) FROM audit_event WHERE action = 'session.terminate' AND org_id = $1
		AND data = jsonb_build_object('reason', 'support_access', 'support_request_id', $2::text)`, e.a.OrgID, request.String()))
	assert.Equal(t, 2500, count("SELECT count(*) FROM audit_event WHERE action = 'session.terminate'"), "one for each")
	assert.Len(t, e.sent(t), 2500)
}
