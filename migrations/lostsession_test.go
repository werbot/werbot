package migrations_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrationLostSession: 00870 marks the sessions that the server ended and whose
// gateway instance is still there, no others. Down keeps every session and the pending
// requests to end one.
func TestMigrationLostSession(t *testing.T) {
	d := newRLSDB(t)
	sys, owner := dbtest.SystemPool(t, d.login), dbtest.OwnerPool(t, d.login)
	pr := provider22(t, owner)
	_, err := pr.DownTo(t.Context(), 869)
	require.NoError(t, err)
	org := dbtest.Org(t, sys)
	user := dbtest.User(t, sys, org, "member")
	instance := dbtest.Instance(t, sys, org, dbtest.Gateway(t, sys, org, "gw"))
	add := func(reason string, instance *uuid.UUID) uuid.UUID {
		return one[uuid.UUID](t, sys, `INSERT INTO session (org_id, user_id, client_ip, gateway_instance_id, end_reason, ended_at)
			VALUES ($1, $2, '10.0.0.1', $3, nullif($4, ''), CASE WHEN $4 <> '' THEN now() - interval '1 hour' END) RETURNING id`, org, user, instance, reason)
	}
	lost := add("gateway_lost", &instance)
	add("gateway_lost", nil)
	add("closed", &instance)
	add("", &instance)
	const marked = "SELECT array_agg(id) FROM session WHERE lost_at = ended_at"
	const rows = "SELECT string_agg((to_jsonb(s) - 'lost_at')::text, ',' ORDER BY id) FROM session s"
	before := one[string](t, sys, rows)

	_, err = pr.UpTo(t.Context(), 870) // later migrations add columns to the rows
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{lost}, one[[]uuid.UUID](t, sys, marked))
	assert.Equal(t, 3, count22(t, sys, "SELECT count(*) FROM session WHERE lost_at IS NULL"))
	assert.Equal(t, before, one[string](t, sys, rows))

	_, err = pr.DownTo(t.Context(), 869)
	require.NoError(t, err)
	assert.Equal(t, before, one[string](t, sys, rows))
	assert.Equal(t, 1, count22(t, owner, "SELECT count(*) FROM pg_indexes WHERE indexname = 'session_terminate_pending_idx' AND indexdef NOT LIKE '%lost_at%'"))
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
}
