package identity

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestLeaveIsNotSupport: a regular member who had support access once leaves as a
// member. The event has no request, though they are no member any more when it is
// written. In organization B, whose access is only just over, nothing is written.
func TestLeaveIsNotSupport(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	for org, ago := range map[uuid.UUID]string{a.ID: "1 minute", b.ID: "2 minutes"} {
		_, err := sys.Exec(t.Context(), `INSERT INTO support_access_request (org_id, requested_by, requester_name, requester_email, reason,
				role, duration, status, started_at, expires_at)
			SELECT $1, id, 'Support', email, 'A session does not start', 'admin', '1 hour', 'ended', now() - interval '1 hour', now() - $3::interval
			FROM users WHERE id = $2`, org, a.Admin, ago)
		require.NoError(t, err)
	}
	ctx := principal.With(t.Context(), principal.Principal{UserID: a.Admin, OrgID: a.ID, Role: principal.RoleAdmin})
	svc := New(pool, nil, Config{})
	svc.SetDeprovisionDeps((&fakeDeps{}).deps())
	require.NoError(t, svc.RemoveMember(ctx, a.Admin))
	var events, marked int
	require.NoError(t, sys.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE org_id = $1), count(*) FILTER (WHERE data ? 'support_request_id' OR org_id <> $1)
		FROM audit_event WHERE action = 'member.remove'`, a.ID).Scan(&events, &marked))
	assert.Equal(t, 1, events)
	assert.Zero(t, marked)
}
