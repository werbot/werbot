package migrations_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

func TestMigrationAppsDomainCheck(t *testing.T) {
	pool := rowsPool(t, ownerDB(t))
	f := dbtest.Seed(t, pool)
	set := func(domain string) error {
		_, err := pool.Exec(context.Background(), "UPDATE gateway SET apps_domain = $1 WHERE id = $2", domain, f.GatewayID)
		return err
	}
	require.NoError(t, set("apps.example.test"), "positive control: a valid domain")
	require.NoError(t, set(""))
	for _, bad := range []string{"Apps.Example.com", "-a.example.com", "a..b", "example", strings.Repeat(strings.Repeat("a", 63)+".", 4) + "test"} {
		pgCode(t, set(bad), "23514")
	}
}

// appSessionFixture seeds a user session and returns an insert of an
// app_session of the member on the fixture's resource and pool.
func appSessionFixture(t *testing.T, pool *pgxpool.Pool, f dbtest.Fixture) (userSession uuid.UUID, insert func(tokenLen int, userSess, cliSess any, resource uuid.UUID) error) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO user_session (token_hash, user_id, org_id, expires_at)
		VALUES (decode(md5(random()::text), 'hex'), $1, $2, now() + interval '1 hour') RETURNING id`, f.MemberID, f.OrgID).Scan(&userSession))
	return userSession, func(tokenLen int, userSess, cliSess any, resource uuid.UUID) error {
		_, err := pool.Exec(ctx, `INSERT INTO app_session (org_id, user_id, resource_id, gateway_id, token_hash, user_session_id, cli_session_id, expires_at)
			VALUES ($1, $2, $3, $4, decode(substr(md5(random()::text) || md5(random()::text), 1, $5::int * 2), 'hex'), $6, $7, now() + interval '1 hour')`,
			f.OrgID, f.MemberID, resource, f.GatewayID, tokenLen, userSess, cliSess)
		return err
	}
}

func TestMigrationAppSession(t *testing.T) {
	pool := rowsPool(t, ownerDB(t))
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	userSess, insert := appSessionFixture(t, pool, f)

	var cliSess uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO cli_session (org_id, user_id, client_id, refresh_hash, expires_at, absolute_expires_at)
		VALUES ($1, $2, 'werbot', decode(md5(random()::text), 'hex'), now() + interval '1 hour', now() + interval '1 hour') RETURNING id`,
		f.OrgID, f.MemberID).Scan(&cliSess))

	require.NoError(t, insert(32, userSess, nil, f.ResourceID), "positive control: one parent, 32-byte hash")
	pgCode(t, insert(32, userSess, cliSess, f.ResourceID), "23514")
	pgCode(t, insert(32, nil, nil, f.ResourceID), "23514")
	pgCode(t, insert(31, userSess, nil, f.ResourceID), "23514")

	other := dbtest.Org(t, pool)
	foreign := dbtest.Resource(t, pool, other, "web", nil)
	pgCode(t, insert(32, userSess, nil, foreign), "23503")

	var appID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "SELECT id FROM app_session").Scan(&appID))
	var sessID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO session (org_id, user_id, resource_id, gateway_id, gateway_instance_id, client_ip, kind, front, app_session_id)
		VALUES ($1, $2, $3, $4, $5, '10.0.0.1', 'http', 'https', $6) RETURNING id`,
		f.OrgID, f.MemberID, f.ResourceID, f.GatewayID, f.InstanceID, appID).Scan(&sessID))
	_, err := pool.Exec(ctx, "DELETE FROM app_session WHERE id = $1", appID)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM session WHERE id = '"+sessID.String()+"' AND app_session_id IS NOT NULL"), "the session keeps its row, the link is cleared")
	assert.Equal(t, 1, count22(t, pool, "SELECT count(*) FROM session WHERE id = '"+sessID.String()+"'"))

	require.NoError(t, insert(32, userSess, nil, f.ResourceID))
	_, err = pool.Exec(ctx, "DELETE FROM user_session WHERE id = $1", userSess)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM app_session"), "an app session goes with its user session")
}

func TestMigrationResourceSubdomain(t *testing.T) {
	pool := rowsPool(t, ownerDB(t))
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	add := func(gw uuid.UUID, name, config string) error {
		_, err := pool.Exec(ctx, "INSERT INTO resource (org_id, name, type, category, gateway_id, config) VALUES ($1, $2, 'ssh', 'servers', $3, $4::jsonb)",
			f.OrgID, name, gw, config)
		return err
	}
	require.NoError(t, add(f.OtherGatewayID, "grafana", "{}"), "positive control")
	require.NoError(t, add(f.GatewayID, "grafana-too", `{"slug":"grafana"}`), "the same subdomain in another pool")
	pgCode(t, add(f.OtherGatewayID, "metrics", `{"slug":"grafana"}`), "23505")
	require.NoError(t, add(f.OtherGatewayID, "empty-slug", `{"slug":""}`), "an empty slug falls back to the name")
	pgCode(t, add(f.OtherGatewayID, "other", `{"slug":"empty-slug"}`), "23505")
}

// Every new FK column that a delete of its parent scans has an index.
func TestMigrationAppSessionFKIndexes(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	for _, idx := range []string{"session_app_session_idx", "app_session_user_session_idx", "app_session_cli_session_idx", "app_login_code_user_session_idx"} {
		assert.Equal(t, 1, count22(t, pool, "SELECT count(*) FROM pg_indexes WHERE indexname = '"+idx+"'"), idx)
	}
	_, err := provider22(t, owner).DownTo(context.Background(), 1000)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM pg_indexes WHERE indexname IN ('session_app_session_idx', 'app_session_user_session_idx', 'app_session_cli_session_idx', 'app_login_code_user_session_idx')"))
}
