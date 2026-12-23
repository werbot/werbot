package migrations_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrationSupportSession: 00867 adds the column of session without writing its
// rows again, and every session there is has no request. Down keeps the sessions,
// those of support too.
func TestMigrationSupportSession(t *testing.T) {
	d := newRLSDB(t)
	sys, owner := dbtest.SystemPool(t, d.login), dbtest.OwnerPool(t, d.login)
	pr := provider22(t, owner)
	_, err := pr.DownTo(t.Context(), 866)
	require.NoError(t, err)
	org := dbtest.Org(t, sys)
	user := dbtest.User(t, sys, org, "member")
	const add = "INSERT INTO session (org_id, user_id, client_ip) VALUES ($1, $2, '10.0.0.1') RETURNING id"
	old := one[uuid.UUID](t, sys, add, org, user)
	const file = "SELECT pg_relation_filenode('session')::bigint"
	const rows = "SELECT string_agg(concat_ws(' ', id, org_id, user_id, started_at, xmin), ',' ORDER BY id) FROM session"
	filenode, before := one[int64](t, sys, file), one[string](t, sys, rows)

	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.Equal(t, filenode, one[int64](t, sys, file), "the table is not written again")
	assert.Equal(t, before, one[string](t, sys, rows))
	assert.Nil(t, one[*uuid.UUID](t, sys, "SELECT support_request_id FROM session WHERE id = $1", old))

	a := dbtest.NewTenant(t, d.login, "a")
	requester, request := dbtest.NewSupport(t, d.login, a)
	dbtest.GrantSupport(t, d.login, request)
	ofSupport := one[uuid.UUID](t, sys, add, a.ID, requester)
	_, err = sys.Exec(t.Context(), "UPDATE session SET support_request_id = $2 WHERE id = $1", ofSupport, request)
	require.NoError(t, err)
	before = one[string](t, sys, rows)

	_, err = pr.DownTo(t.Context(), 866)
	require.NoError(t, err)
	assert.Equal(t, before, one[string](t, sys, rows))
	assert.Zero(t, count22(t, owner, "SELECT count(*) FROM information_schema.columns WHERE table_name = 'session' AND column_name = 'support_request_id'"))
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.Nil(t, one[*uuid.UUID](t, sys, "SELECT support_request_id FROM session WHERE id = $1", ofSupport))
}
