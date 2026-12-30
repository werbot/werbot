package migrations_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigration00784: CLI codes from before name no approving session and stay.
// A code goes with the session it names, also when werbot_app, which has no
// policy on the codes, deletes the session. Down drops the columns and keeps
// the codes.
func TestMigration00784(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	pr := provider22(t, d.owner)
	_, err := pr.DownTo(t.Context(), 783)
	require.NoError(t, err)
	a := dbtest.Org(t, d.login) // NewTenant needs the tables of today
	owner := dbtest.User(t, d.login, a, "owner")
	session := func() uuid.UUID {
		return one[uuid.UUID](t, sys, `INSERT INTO user_session (token_hash, org_id, user_id, expires_at)
			VALUES (uuid_send(gen_random_uuid()), $1, $2, now() + interval '1 day') RETURNING id`, a, owner)
	}
	tables := map[string]string{
		"oauth_auth_request": `INSERT INTO oauth_auth_request (org_id, user_id, client_id, redirect_uri, code_challenge, scopes, expires_at)
			VALUES ($1, $2, 'c', 'http://127.0.0.1/cb', 'x', '{}', now() + interval '1 hour') RETURNING id`,
		"oauth_device_code": `INSERT INTO oauth_device_code (device_code_hash, org_id, user_id, user_code, client_id, scopes, status, expires_at)
			VALUES (uuid_send(gen_random_uuid()), $1, $2, gen_random_uuid()::text, 'c', '{}', 'approved', now() + interval '1 hour') RETURNING id`,
	}
	old := map[string]uuid.UUID{}
	for tbl, insert := range tables {
		_, err := sys.Exec(t.Context(), "DELETE FROM "+tbl)
		require.NoError(t, err)
		old[tbl] = one[uuid.UUID](t, sys, insert, a, owner)
	}

	_, err = pr.UpTo(t.Context(), 784)
	require.NoError(t, err)
	ended, stays := session(), session()
	kept := map[string][]uuid.UUID{}
	for tbl, insert := range tables {
		assert.True(t, one[bool](t, sys, "SELECT approved_session IS NULL FROM "+tbl), tbl)
		set := "UPDATE " + tbl + " SET approved_session = $1 WHERE id = $2"
		_, err := sys.Exec(t.Context(), set, uuid.New(), old[tbl])
		assert.Equal(t, "23503", sqlState(err), "%s: no such session", tbl)
		kept[tbl] = []uuid.UUID{old[tbl]}
		for _, s := range []uuid.UUID{ended, stays} {
			id := one[uuid.UUID](t, sys, insert, a, owner)
			_, err := sys.Exec(t.Context(), set, s, id)
			require.NoError(t, err)
			if s == stays {
				kept[tbl] = append(kept[tbl], id)
			}
		}
		n, err := d.inOrg(t, a, owner, "DELETE FROM "+tbl)
		require.NoError(t, err)
		assert.Zero(t, n, "control: werbot_app sees no row of %s", tbl)
		assert.True(t, one[bool](t, sys, "SELECT relrowsecurity AND relforcerowsecurity FROM pg_class WHERE relname = $1", tbl), tbl)
		assert.Equal(t, 1, one[int](t, sys, "SELECT count(*) FROM pg_indexes WHERE indexname = $1", tbl+"_approved_session_idx"))
	}
	n, err := d.inOrg(t, a, uuid.Nil, "DELETE FROM user_session WHERE id = $1", ended)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	ids := func(tbl string) []uuid.UUID { return one[[]uuid.UUID](t, sys, "SELECT array_agg(id) FROM "+tbl) }
	for tbl := range tables {
		assert.ElementsMatch(t, kept[tbl], ids(tbl), tbl)
	}
	assert.Equal(t, []string{"table membership: policies [org_isolation system_all], want [org_isolation support_end system_all]"},
		catalogProblems(t, sys), "support_end comes with 00867")

	_, err = pr.DownTo(t.Context(), 783)
	require.NoError(t, err)
	const columns = "SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public' AND column_name = 'approved_session'"
	assert.Zero(t, one[int](t, sys, columns))
	for tbl := range tables {
		assert.ElementsMatch(t, kept[tbl], ids(tbl), tbl)
	}
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, one[int](t, sys, columns))
}
