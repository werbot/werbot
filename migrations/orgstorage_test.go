package migrations_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

const insertOrgStorage = `INSERT INTO org_storage (org_id, endpoint, bucket, prefix, region, access_key, secret_ciphertext, secret_key_id, verified_at)
	VALUES ($1, 'https://s3.example.test', 'bucket-1', 'a/b/', 'eu-1', 'AK', '\x01', 'org:00000000', now())`

// v12Recording inserts a recording of a new session the way v1.2.0 does.
func v12Recording(t *testing.T, sys *pgxpool.Pool, f dbtest.Fixture, store string) (session uuid.UUID) {
	t.Helper()
	session = f.StartSession(t, sys, f.MemberID)
	_, err := sys.Exec(t.Context(), "INSERT INTO recording (session_id, org_id, store) VALUES ($1, $2, $3)", session, f.OrgID, store)
	require.NoError(t, err)
	return session
}

// TestMigrationOrgStorage: a recording of v1.2.0 stays plain in its store
// through 00862, also one that v1.2.0 code writes after it. The store of an own
// bucket names its place, and a recording has the id of a key exactly when it is
// encrypted. Down goes back with plain recordings, to the checks of 00861, and
// refuses, changing nothing, while one is encrypted or lies in the bucket of an
// organization.
func TestMigrationOrgStorage(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	pr := provider22(t, owner)
	f := dbtest.Seed(t, pool)
	exists := func() bool { return one[bool](t, pool, "SELECT to_regclass('org_storage') IS NOT NULL") }

	_, err := pr.DownTo(t.Context(), 861)
	require.NoError(t, err)
	require.False(t, exists())
	old := v12Recording(t, pool, f, "s3")
	const own, sealed = "store = 'org:0123456789abcdef0123456789abcdef'", "enc_version = 1, enc_key = 'org:00000000'"
	refused := func(set, state string) {
		t.Helper()
		_, err := pool.Exec(t.Context(), "UPDATE recording SET "+set)
		assert.Equal(t, state, sqlState(err), set)
	}
	refused(own, "23514")
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	later := v12Recording(t, pool, f, "fs")
	for id, store := range map[uuid.UUID]string{old: "s3", later: "fs"} {
		assert.Equal(t, store+" 0", one[string](t, pool, "SELECT store || ' ' || enc_version FROM recording WHERE session_id = $1", id))
	}
	for _, set := range []string{"enc_version = 2", "enc_version = 2, enc_key = 'org:00000000'", "enc_version = 1", "enc_key = 'org:00000000'",
		"store = 'gcs'", "store = ''", "store = 'org'", "store = 'org:'", "store = 'org:0123456789abcdef0123456789abcde'",
		"store = 'org:0123456789abcdef0123456789abcdef0'", "store = 'org:0123456789ABCDEF0123456789ABCDEF'", "store = 'xorg:0123456789abcdef0123456789abcdef'"} {
		refused(set, "23514")
	}

	for _, set := range []string{sealed, own, sealed + ", " + own} {
		_, err = pool.Exec(t.Context(), "UPDATE recording SET "+set+" WHERE session_id = $1", later)
		require.NoError(t, err)
		_, err = pr.DownTo(t.Context(), 861)
		require.ErrorContains(t, err, "recording: encrypted recordings exist; downgrade is not supported", set)
		assert.True(t, exists(), set)
		_, err = pool.Exec(t.Context(), "UPDATE recording SET enc_version = 0, enc_key = NULL, store = 'fs' WHERE session_id = $1", later)
		require.NoError(t, err)
	}
	_, err = pr.DownTo(t.Context(), 861)
	require.NoError(t, err, "control: only plain recordings")
	refused(own, "23514")
	refused("store = 'gcs'", "23514")
	refused("enc_key = NULL", "42703") // the column is gone
	refused("enc_version = 0", "42703")
	assert.Equal(t, 2, one[int](t, pool, "SELECT count(*) FROM recording"))
}

// TestOrgStorageChecks: the table refuses what the server must never send a
// request to, and a secret under the key of the installation.
func TestOrgStorageChecks(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	org := dbtest.Org(t, sys)
	_, err := sys.Exec(t.Context(), insertOrgStorage, org)
	require.NoError(t, err)
	for _, tt := range []struct {
		column    string
		good, bad []string
	}{
		{"endpoint", []string{"https://s3.example.test:8443"}, []string{"http://s3.example.test", "https://", "https://s3.example.test/x", "https://s3.example.test?x", "s3.example.test"}},
		{"bucket", []string{"abc", "a.b-c"}, []string{"ab", "Abc", "-abc", "abc-", "a/b/c", strings.Repeat("a", 64)}},
		{"prefix", []string{"", "a/", "it's/(b)/"}, []string{"a", "/", "/a/", "a/../b/", "a b/", strings.Repeat("a", 256) + "/"}},
		{"region", []string{"auto"}, []string{"", strings.Repeat("a", 65)}},
		{"access_key", []string{"k"}, []string{"", strings.Repeat("a", 129)}},
		{"secret_key_id", []string{"org:12345678"}, []string{"", "12345678"}},
	} {
		sql := "UPDATE org_storage SET " + tt.column + " = $1"
		for _, v := range tt.good {
			_, err := sys.Exec(t.Context(), sql, v)
			assert.NoError(t, err, "%s %q", tt.column, v)
		}
		for _, v := range tt.bad {
			_, err := sys.Exec(t.Context(), sql, v)
			assert.Equal(t, "23514", sqlState(err), "%s %q", tt.column, v)
		}
	}
}

// TestOrgStorageIsolation: organization A reads, writes and removes only its
// own storage; the row goes with its organization, that of B stays.
func TestOrgStorageIsolation(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a, b := dbtest.Org(t, sys), dbtest.Org(t, sys)
	for _, org := range []uuid.UUID{a, b} {
		n, err := d.inOrg(t, org, uuid.Nil, insertOrgStorage, org)
		require.NoError(t, err)
		require.EqualValues(t, 1, n, "control: an organization writes its own row")
	}
	ofB := func() string {
		t.Helper()
		return one[string](t, sys, "SELECT org_storage::text FROM org_storage WHERE org_id = $1", b)
	}
	before := ofB()
	assert.Equal(t, 1, d.countInOrg(t, a, uuid.Nil, "SELECT count(*) FROM org_storage"))
	for _, sql := range []string{"UPDATE org_storage SET bucket = 'other' WHERE org_id = $1", "DELETE FROM org_storage WHERE org_id = $1"} {
		n, err := d.inOrg(t, a, uuid.Nil, sql, b)
		require.NoError(t, err)
		assert.Zero(t, n, sql)
		n, err = d.inOrg(t, a, uuid.Nil, sql, a)
		require.NoError(t, err)
		assert.EqualValues(t, 1, n, "control: %s", sql)
	}
	_, err := d.inOrg(t, a, uuid.Nil, insertOrgStorage, dbtest.Org(t, sys))
	assert.Equal(t, "42501", sqlState(err))
	_, err = d.inOrg(t, a, uuid.Nil, insertOrgStorage, a)
	require.NoError(t, err)
	_, err = sys.Exec(t.Context(), "DELETE FROM organization WHERE id = $1", a)
	require.NoError(t, err)
	assert.Equal(t, b, one[uuid.UUID](t, sys, "SELECT org_id FROM org_storage"))
	assert.Equal(t, before, ofB())
}
