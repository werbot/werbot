package migrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

const insertOrgKey = "INSERT INTO org_key (org_id, wrapped, wrap_key_id) VALUES ($1, '\\x01', 'k')"

// TestMigrationOrgKey: 00861 goes down without keys and up again; while a key
// exists Down refuses and changes nothing, since the key is the only copy.
func TestMigrationOrgKey(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	pr := provider22(t, owner)
	objects := func() [2]bool {
		t.Helper()
		return [2]bool{
			one[bool](t, pool, "SELECT to_regclass('org_key') IS NOT NULL"),
			one[bool](t, pool, "SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'installation' AND column_name = 'resealed_key_id')"),
		}
	}
	org := dbtest.Org(t, pool)
	require.Equal(t, [2]bool{true, true}, objects())

	_, err := pr.DownTo(t.Context(), 860)
	require.NoError(t, err)
	assert.Equal(t, [2]bool{false, false}, objects())
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.Equal(t, [2]bool{true, true}, objects(), "up again")

	_, err = pool.Exec(t.Context(), insertOrgKey, org)
	require.NoError(t, err)
	_, err = pr.DownTo(t.Context(), 860)
	require.ErrorContains(t, err, "org_key: organization keys exist; downgrade is not supported")
	assert.Equal(t, [2]bool{true, true}, objects())
	assert.Equal(t, org, one[uuid.UUID](t, pool, "SELECT org_id FROM org_key"), "the key stays")
}

// TestOrgKeyIsolation: a transaction of organization A sees, changes and
// writes only the key of A and deletes none; without an organization it sees
// none. The key goes with its organization or by werbot_system, that of B stays.
func TestOrgKeyIsolation(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a, b := dbtest.Org(t, sys), dbtest.Org(t, sys)
	for _, org := range []uuid.UUID{a, b} {
		n, err := d.inOrg(t, org, uuid.Nil, insertOrgKey, org)
		require.NoError(t, err)
		require.EqualValues(t, 1, n, "control: an organization writes its own key")
	}
	ofB := func() string {
		t.Helper()
		return one[string](t, sys, "SELECT org_key::text FROM org_key WHERE org_id = $1", b)
	}
	before := ofB()

	assert.Equal(t, 1, d.countInOrg(t, a, uuid.Nil, "SELECT count(*) FROM org_key"))
	assert.Equal(t, 0, d.countInOrg(t, a, uuid.Nil, "SELECT count(*) FROM org_key WHERE org_id = $1", b))
	assert.Zero(t, one[int](t, d.login, "SELECT count(*) FROM org_key"), "no organization in the transaction")
	n, err := d.inOrg(t, a, uuid.Nil, "UPDATE org_key SET wrap_key_id = 'x' WHERE org_id = $1", b)
	require.NoError(t, err)
	assert.Zero(t, n)
	for _, org := range []uuid.UUID{a, b} {
		_, err = d.inOrg(t, a, uuid.Nil, "DELETE FROM org_key WHERE org_id = $1", org)
		assert.Equal(t, "42501", sqlState(err), "no transaction of an organization deletes a key, not even its own")
	}
	_, err = d.inOrg(t, a, uuid.Nil, insertOrgKey, dbtest.Org(t, sys))
	assert.Equal(t, "42501", sqlState(err), "a key for another organization")
	assert.Equal(t, before, ofB())

	_, err = sys.Exec(t.Context(), "DELETE FROM organization WHERE id = $1", a)
	require.NoError(t, err)
	assert.Equal(t, b, one[uuid.UUID](t, sys, "SELECT org_id FROM org_key"))
	assert.Equal(t, before, ofB())

	c := dbtest.Org(t, sys)
	for _, sql := range []string{insertOrgKey, "DELETE FROM org_key WHERE org_id = $1"} {
		tag, err := sys.Exec(t.Context(), sql, c)
		require.NoError(t, err)
		assert.EqualValues(t, 1, tag.RowsAffected(), sql)
	}
	assert.Equal(t, before, ofB())
}

// TestOrgKeyDownWaits: Down waits for a transaction that is storing a key and
// then refuses: the key is not dropped with the table.
func TestOrgKeyDownWaits(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	pr := provider22(t, owner)
	org := dbtest.Org(t, pool)
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), insertOrgKey, org)
	require.NoError(t, err)
	down := make(chan error, 1)
	go func() {
		_, err := pr.DownTo(t.Context(), 860)
		down <- err
	}()
	require.Eventually(t, func() bool {
		return one[bool](t, pool, `SELECT EXISTS (SELECT 1 FROM pg_locks l JOIN pg_stat_activity a USING (pid)
			WHERE NOT l.granted AND a.datname = current_database())`)
	}, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, tx.Commit(t.Context()))
	require.ErrorContains(t, <-down, "org_key: organization keys exist")
	assert.Equal(t, org, one[uuid.UUID](t, pool, "SELECT org_id FROM org_key"))
}
