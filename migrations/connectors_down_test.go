package migrations_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/migrations"
)

// trackSession inserts a session with the given front and kind.
func trackSession(pool *pgxpool.Pool, f dbtest.Fixture, front, kind string) error {
	_, err := pool.Exec(context.Background(), `INSERT INTO session (org_id, user_id, resource_id, gateway_id, gateway_instance_id, client_ip, front, kind)
		VALUES ($1, $2, $3, $4, $5, '10.0.0.1', $6, $7)`, f.OrgID, f.MemberID, f.ResourceID, f.GatewayID, f.InstanceID, front, kind)
	return err
}

// trackCredential inserts a credential of the given kind on a new resource.
func trackCredential(t *testing.T, pool *pgxpool.Pool, f dbtest.Fixture, kind string) error {
	t.Helper()
	_, err := pool.Exec(context.Background(), `INSERT INTO credential (org_id, resource_id, kind, ciphertext, key_id, slot)
		VALUES ($1, $2, $3, '\x00', 'k', 'primary')`, f.OrgID, dbtest.Resource(t, pool, f.OrgID, uuid.NewString(), nil), kind)
	return err
}

func TestMigrationSessionFrontKind(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)

	require.NoError(t, trackSession(pool, f, "ssh", "terminal"), "positive control: an old pair")
	require.NoError(t, trackSession(pool, f, "https", "http"))
	require.NoError(t, trackSession(pool, f, "web", "desktop"))
	require.NoError(t, trackSession(pool, f, "https", "stream"), "front https alone")
	require.NoError(t, trackSession(pool, f, "web", "http"), "kind http alone")
	pgCode(t, trackSession(pool, f, "bogus", "http"), "23514")
	pgCode(t, trackSession(pool, f, "https", "bogus"), "23514")

	_, err := provider22(t, owner).DownTo(ctx, 1000)
	require.NoError(t, err)
	assert.Equal(t, 2, count22(t, pool, "SELECT count(*) FROM session"), "rows with front https or kind http are gone, the others stay")
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM session WHERE front = 'https' OR kind = 'http'"))
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM pg_class WHERE relname IN ('app_session', 'app_login_code')"))
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM information_schema.columns WHERE table_name = 'session' AND column_name = 'app_session_id'"))
	require.NoError(t, trackSession(pool, f, "https", "http"), "the CHECKs keep the track lists")
}

func TestMigrationCredentialKindHTTP(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	f := dbtest.Seed(t, pool)

	for _, kind := range []string{"password", "basic", "cookie", "keytab"} {
		require.NoError(t, trackCredential(t, pool, f, kind), kind)
	}
	for _, kind := range []string{"token", "tls_client"} {
		pgCode(t, trackCredential(t, pool, f, kind), "23514")
	}

	_, err := provider22(t, owner).DownTo(context.Background(), 1001)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM credential WHERE kind IN ('basic', 'cookie')"))
	assert.Equal(t, 2, count22(t, pool, "SELECT count(*) FROM credential WHERE kind IN ('password', 'keytab')"), "other kinds stay")
	for _, kind := range []string{"basic", "api_key", "kubeconfig"} {
		require.NoError(t, trackCredential(t, pool, f, kind), "the CHECK keeps the track list: "+kind)
	}
}

// The roles of the isolation stage exist cluster-wide while the login of an
// older database is not a member of them: the guarded role switch of down must
// be skipped. Such a login cannot run the isolation stage, so its database has
// only the track, and a stand-in for the function that marks a prepared one.
func TestTrackDownWithoutRoleMembership(t *testing.T) {
	ctx := context.Background()
	login, password := dbtest.Role(t, "")
	_, url := dbtest.Database(t, login, password)
	pool, err := pgxpool.New(ctx, url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	sqlDB := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.Migrate(ctx, sqlDB, subset(t, func(v int) bool { return v <= 421 || v >= 1000 })))
	_, err = pool.Exec(ctx, "CREATE FUNCTION werbot_org_rls(t regclass) RETURNS void LANGUAGE sql AS 'SELECT'")
	require.NoError(t, err)

	assert.Equal(t, 2, count22(t, pool, "SELECT count(*) FROM pg_roles WHERE rolname IN ('werbot_system', 'werbot_owner')"), "precondition: the cluster has the roles")
	assert.Zero(t, count22(t, pool, `SELECT count(*) FROM pg_roles r WHERE r.rolname IN ('werbot_system', 'werbot_owner') AND pg_has_role(session_user, r.rolname, 'SET')`),
		"precondition: the login is not a member")

	_, err = pool.Exec(ctx, `WITH o AS (INSERT INTO organization (name) VALUES ('o') RETURNING id),
			u AS (INSERT INTO users (email, login, name, password_hash) VALUES ('u@example.com', 'user1', 'u', '') RETURNING id),
			r AS (INSERT INTO resource (org_id, name, type, category, config) SELECT id, 'r', 'ssh', 'servers', '{}' FROM o RETURNING id, org_id),
			s AS (INSERT INTO session (org_id, user_id, resource_id, client_ip, front, kind) SELECT r.org_id, u.id, r.id, '10.0.0.1', 'https', 'http' FROM r, u)
		INSERT INTO credential (org_id, resource_id, kind, ciphertext, key_id, slot) SELECT org_id, id, 'basic', '\x00', 'k', 'primary' FROM r`)
	require.NoError(t, err)
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	require.NoError(t, err)
	_, err = p.DownTo(ctx, 1000)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM session WHERE front = 'https'"))
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM credential WHERE kind = 'basic'"))
}
