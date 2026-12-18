package migrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/migrations"
)

// provider22 opens a goose provider over pool for down and up runs.
func provider22(t *testing.T, pool *pgxpool.Pool) *goose.Provider {
	t.Helper()
	sqlDB := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = sqlDB.Close() })
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	require.NoError(t, err)
	return p
}

func count22(t *testing.T, pool *pgxpool.Pool, sql string) (n int) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(), sql).Scan(&n))
	return n
}

// TestMigrations22: mcp_upstream_token and mcp_tool_pin check their values,
// go with their resource and member, a pin change notifies the organization,
// and 00360–00362 go down to 00342 and up again.
func TestMigrations22(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	hash := make([]byte, 32)

	token := func(user any) error {
		_, err := pool.Exec(ctx, `INSERT INTO mcp_upstream_token (org_id, user_id, resource_id, client_id, issuer, access_ciphertext, key_id, expires_at)
			VALUES ($1, $2, $3, 'c', 'https://as.example', '\x00', 'k', now())`, f.OrgID, user, f.ResourceID)
		return err
	}
	pin := func(tool string, hash []byte, status string) error {
		_, err := pool.Exec(ctx, `INSERT INTO mcp_tool_pin (org_id, resource_id, tool, hash, status) VALUES ($1, $2, $3, $4, $5)`,
			f.OrgID, f.ResourceID, tool, hash, status)
		return err
	}

	t.Run("checks and keys", func(t *testing.T) {
		require.NoError(t, token(f.MemberID))
		pgCode(t, token(f.MemberID), "23505")
		pgCode(t, token(dbtest.User(t, pool, dbtest.Org(t, pool), "member")), "23503") // not a member of the organization
		var scopes []string
		require.NoError(t, pool.QueryRow(ctx, `SELECT scopes FROM mcp_upstream_token`).Scan(&scopes))
		assert.Empty(t, scopes)

		require.NoError(t, pin("get_issue", hash, "approved"))
		pgCode(t, pin("get_issue", hash, "approved"), "23505")
		pgCode(t, pin("x", hash, "x"), "23514")
		pgCode(t, pin("y", hash[:31], "approved"), "23514")
		pgCode(t, pin("a b", hash, "approved"), "23514")
		pgCode(t, pin("", hash, "approved"), "23514")
		var desc, schema string
		var hint bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT description, input_schema::text, read_only_hint FROM mcp_tool_pin`).Scan(&desc, &schema, &hint))
		assert.Empty(t, desc)
		assert.JSONEq(t, `{}`, schema)
		assert.False(t, hint)
		_, err := pool.Exec(ctx, `UPDATE mcp_tool_pin SET decided_by = $1, decided_at = now()`, f.AdminID)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, f.AdminID)
		require.NoError(t, err)
		assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM mcp_tool_pin WHERE decided_by IS NULL`), "the pin stays without its decider")
	})

	t.Run("cascades", func(t *testing.T) {
		_, err := pool.Exec(ctx, `DELETE FROM membership WHERE user_id = $1`, f.MemberID)
		require.NoError(t, err)
		assert.Zero(t, count22(t, pool, `SELECT count(*) FROM mcp_upstream_token`), "the token goes with the membership")
		require.NoError(t, token(f.OwnerID))
		_, err = pool.Exec(ctx, `DELETE FROM resource WHERE id = $1`, f.ResourceID)
		require.NoError(t, err)
		assert.Zero(t, count22(t, pool, `SELECT count(*) FROM mcp_upstream_token`), "tokens go with the resource")
		assert.Zero(t, count22(t, pool, `SELECT count(*) FROM mcp_tool_pin`), "pins go with the resource")
	})

	t.Run("pin change notifies", func(t *testing.T) {
		f.ResourceID = dbtest.Resource(t, pool, f.OrgID, "mcp-1", nil)
		conn, err := pool.Acquire(ctx)
		require.NoError(t, err)
		defer conn.Release()
		_, err = conn.Exec(ctx, "LISTEN werbot_org_changed")
		require.NoError(t, err)
		require.NoError(t, pin("t1", hash, "approved"))
		_, err = pool.Exec(ctx, `UPDATE mcp_tool_pin SET status = 'blocked'`)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `DELETE FROM mcp_tool_pin`)
		require.NoError(t, err)
		for range 3 {
			wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			n, err := conn.Conn().WaitForNotification(wctx)
			cancel()
			require.NoError(t, err)
			assert.Equal(t, f.OrgID.String(), n.Payload)
		}
	})

	t.Run("goose down and up", func(t *testing.T) {
		p := provider22(t, owner)
		_, err := p.DownTo(ctx, 342)
		require.NoError(t, err)
		assert.Zero(t, count22(t, pool, `SELECT count(*) FROM pg_class WHERE relname IN ('mcp_upstream_token', 'mcp_tool_pin')`))
		_, err = p.Up(ctx)
		require.NoError(t, err)
		require.NoError(t, pin("t2", hash, "approved"))
	})
}

// TestMigrationCredentialKindMCP: credential.kind accepts headers and
// oauth_client_secret; 00362 goes down dropping their rows and refusing the
// kinds, and up again.
func TestMigrationCredentialKindMCP(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	other := dbtest.Resource(t, pool, f.OrgID, "other", nil)

	insert := func(resource any, kind string) error {
		_, err := pool.Exec(ctx, `INSERT INTO credential (org_id, resource_id, kind, ciphertext, key_id, slot)
			VALUES ($1, $2, $3, '\x00', 'k', 'primary')`, f.OrgID, resource, kind)
		return err
	}
	require.NoError(t, insert(f.ResourceID, "headers"))
	require.NoError(t, insert(other, "oauth_client_secret"))
	third := dbtest.Resource(t, pool, f.OrgID, "third", nil)
	pgCode(t, insert(third, "bogus"), "23514")
	require.NoError(t, insert(third, "password"))

	p := provider22(t, owner)
	_, err := p.DownTo(ctx, 361)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM credential`), "rows of the two kinds are gone, others stay")
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM credential WHERE kind = 'password'`))
	require.NoError(t, insert(f.ResourceID, "api_key"))
	pgCode(t, insert(other, "headers"), "23514")
	pgCode(t, insert(other, "oauth_client_secret"), "23514")

	_, err = p.Up(ctx)
	require.NoError(t, err)
	require.NoError(t, insert(other, "headers"))
}

// TestMCPCrossOrgRejected: a token or a pin of one organization never
// references a resource of another.
func TestMCPCrossOrgRejected(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	other := dbtest.Org(t, pool)
	user := dbtest.User(t, pool, other, "member")

	_, err := sys.Exec(ctx, `INSERT INTO mcp_upstream_token (org_id, user_id, resource_id, client_id, issuer, access_ciphertext, key_id, expires_at)
		VALUES ($1, $2, $3, 'c', 'https://as.example', '\x00', 'k', now())`, other, user, f.ResourceID)
	pgCode(t, err, "23503")
	_, err = sys.Exec(ctx, `INSERT INTO mcp_tool_pin (org_id, resource_id, tool, hash, status) VALUES ($1, $2, 't', $3, 'approved')`,
		other, f.ResourceID, make([]byte, 32))
	pgCode(t, err, "23503")
}
