package migrations_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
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
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)

	require.NoError(t, trackSession(pool, f, "ssh", "terminal"), "positive control: an old pair")
	require.NoError(t, trackSession(pool, f, "https", "http"))
	require.NoError(t, trackSession(pool, f, "web", "desktop"))
	require.NoError(t, trackSession(pool, f, "https", "stream"), "front https alone")
	require.NoError(t, trackSession(pool, f, "web", "http"), "kind http alone")
	pgCode(t, trackSession(pool, f, "bogus", "http"), "23514")
	pgCode(t, trackSession(pool, f, "https", "bogus"), "23514")

	_, err := provider22(t, pool).DownTo(ctx, 1000)
	require.NoError(t, err)
	assert.Equal(t, 2, count22(t, pool, "SELECT count(*) FROM session"), "rows with front https or kind http are gone, the others stay")
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM session WHERE front = 'https' OR kind = 'http'"))
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM pg_class WHERE relname IN ('app_session', 'app_login_code')"))
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM information_schema.columns WHERE table_name = 'session' AND column_name = 'app_session_id'"))
	require.NoError(t, trackSession(pool, f, "https", "http"), "the CHECKs keep the track lists")
}

func TestMigrationCredentialKindHTTP(t *testing.T) {
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)

	for _, kind := range []string{"password", "basic", "cookie", "keytab"} {
		require.NoError(t, trackCredential(t, pool, f, kind), kind)
	}
	for _, kind := range []string{"token", "tls_client"} {
		pgCode(t, trackCredential(t, pool, f, kind), "23514")
	}

	_, err := provider22(t, pool).DownTo(context.Background(), 1001)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM credential WHERE kind IN ('basic', 'cookie')"))
	assert.Equal(t, 2, count22(t, pool, "SELECT count(*) FROM credential WHERE kind IN ('password', 'keytab')"), "other kinds stay")
	for _, kind := range []string{"basic", "api_key", "kubeconfig"} {
		require.NoError(t, trackCredential(t, pool, f, kind), "the CHECK keeps the track list: "+kind)
	}
}

// The roles of the isolation stage exist cluster-wide while the test login is
// not a member of them: the guarded role switch of down must be skipped.
func TestTrackDownWithoutRoleMembership(t *testing.T) {
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	// The marker of a database the isolation stage prepared: without it the
	// guard skips the role switch whatever the membership.
	_, err := pool.Exec(context.Background(), `CREATE FUNCTION werbot_org_rls(t regclass) RETURNS void LANGUAGE sql AS 'SELECT'`)
	require.NoError(t, err)

	var roles int
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_roles WHERE rolname IN ('werbot_system', 'werbot_owner')`).Scan(&roles))
	if roles == 0 {
		t.Skip("the cluster has no werbot_* roles")
	}
	assert.Zero(t, count22(t, pool, `SELECT count(*) FROM pg_roles r WHERE r.rolname IN ('werbot_system', 'werbot_owner') AND pg_has_role(session_user, r.rolname, 'SET')`),
		"precondition: the login is not a member")

	require.NoError(t, trackSession(pool, f, "https", "http"))
	require.NoError(t, trackCredential(t, pool, f, "basic"))
	_, err = provider22(t, pool).DownTo(context.Background(), 1000)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM session WHERE front = 'https'"))
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM credential WHERE kind = 'basic'"))
}
