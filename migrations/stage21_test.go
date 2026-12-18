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

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/migrations"
)

// TestMigrations21: remote MCP columns, composite same-org keys, plan approvals
// and internal stream tickets; 00340–00342 go down to 00320 and up again.
func TestMigrations21(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	agent := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "a21")
	run := dbtest.AgentRun(t, pool, f.OrgID, agent, 10, 2)
	sess := f.MCPSession(t, pool, f.MemberID, agent)
	otherOrg := dbtest.Org(t, pool)
	otherUser := dbtest.User(t, pool, otherOrg, "member")
	otherAgent := dbtest.Agent(t, pool, otherOrg, otherUser, "a21")
	otherSess := dbtest.Fixture{OrgID: otherOrg}.MCPSession(t, pool, otherUser, otherAgent)

	t.Run("oauth and settings columns", func(t *testing.T) {
		var kind string
		var domains []string
		var source string
		var agentCol, resCol *string
		require.NoError(t, pool.QueryRow(ctx, `SELECT s.mcp_allowed_client_domains FROM org_setting s WHERE s.org_id = $1`, f.OrgID).Scan(&domains))
		assert.Empty(t, domains)
		_, err := pool.Exec(ctx, `INSERT INTO oauth_auth_request (client_id, redirect_uri, code_challenge, scopes, expires_at)
			VALUES ('werbot-cli', 'http://127.0.0.1/cb', 'c', '{}', now() + interval '1 minute')`)
		require.NoError(t, err)
		require.NoError(t, pool.QueryRow(ctx, `SELECT client_kind, agent_id::text, resource FROM oauth_auth_request`).Scan(&kind, &agentCol, &resCol))
		assert.Equal(t, "cli", kind)
		assert.Nil(t, agentCol)
		assert.Nil(t, resCol)
		_, err = pool.Exec(ctx, `UPDATE oauth_auth_request SET client_kind = 'bogus'`)
		pgCode(t, err, "23514")
		_, err = pool.Exec(ctx, `INSERT INTO oauth_client_metadata (client_id, expires_at) VALUES ('https://c.example/m.json', now())`)
		require.NoError(t, err)

		call := insertRow(t, pool, `INSERT INTO agent_tool_call (org_id, run_id, tool, status) VALUES ($1, $2, 't', 'ok') RETURNING id`, f.OrgID, run)
		require.NoError(t, pool.QueryRow(ctx, `SELECT source FROM agent_tool_call WHERE id = $1`, call).Scan(&source))
		assert.Equal(t, "client", source)
		_, err = pool.Exec(ctx, `UPDATE agent_tool_call SET source = 'x'`)
		pgCode(t, err, "23514")
	})

	t.Run("composite same-org keys", func(t *testing.T) {
		_, err := pool.Exec(ctx, `UPDATE agent_run SET cli_session_id = $1 WHERE id = $2`, otherSess, run)
		pgCode(t, err, "23503")
		_, err = pool.Exec(ctx, `INSERT INTO oauth_auth_request (client_id, redirect_uri, code_challenge, scopes, expires_at, org_id, agent_id)
			VALUES ('c', 'http://x/cb', 'c', '{}', now() + interval '1 minute', $1, $2)`, f.OrgID, otherAgent)
		pgCode(t, err, "23503")

		_, err = pool.Exec(ctx, `UPDATE agent_run SET cli_session_id = $1 WHERE id = $2`, sess, run)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `DELETE FROM cli_session WHERE id = $1`, sess)
		require.NoError(t, err)
		var link *string
		var org uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT cli_session_id::text, org_id FROM agent_run WHERE id = $1`, run).Scan(&link, &org))
		assert.Nil(t, link)
		assert.Equal(t, f.OrgID, org)

		sess = f.MCPSession(t, pool, f.MemberID, agent)
		_, err = pool.Exec(ctx, `INSERT INTO oauth_auth_request (client_id, redirect_uri, code_challenge, scopes, expires_at, org_id, agent_id)
			VALUES ('c', 'http://x/cb', 'c', '{}', now() + interval '1 minute', $1, $2)`, f.OrgID, agent)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `DELETE FROM agent WHERE id = $1`, otherAgent)
		require.NoError(t, err)
		var n int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM cli_session WHERE id = $1`, otherSess).Scan(&n))
		assert.Zero(t, n, "the agent's session goes with it")
		_, err = pool.Exec(ctx, `DELETE FROM agent WHERE id = $1`, agent)
		require.NoError(t, err)
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM oauth_auth_request WHERE agent_id IS NOT NULL`).Scan(&n))
		assert.Zero(t, n, "requests of the agent go with it")
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM cli_session WHERE id = $1`, sess).Scan(&n))
		assert.Zero(t, n)

		var key int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'cli_session'::regclass AND contype = 'u'
			AND conkey = (SELECT array_agg(attnum ORDER BY attnum) FROM pg_attribute WHERE attrelid = 'cli_session'::regclass AND attname IN ('id', 'org_id'))`).Scan(&key))
		assert.Equal(t, 1, key, "cli_session UNIQUE (id, org_id)")
	})

	t.Run("plan approvals", func(t *testing.T) {
		approval := func(kind string) error {
			_, err := pool.Exec(ctx, `INSERT INTO approval (org_id, kind, requester_user_id, status, expires_at)
				VALUES ($1, $2, $3, 'pending', now() + interval '1 hour')`, f.OrgID, kind, f.MemberID)
			return err
		}
		require.NoError(t, approval("plan"))
		pgCode(t, approval("bogus"), "23514")
		id := insertRow(t, pool, `SELECT id FROM approval WHERE kind = 'plan'`)

		step := func(idx int, sha []byte, decision string) error {
			_, err := pool.Exec(ctx, `INSERT INTO approval_plan_step (approval_id, idx, org_id, resource_id, text, sha256, classes, decision)
				VALUES ($1, $2, $3, $4, 'ls', $5, '{}', $6)`, id, idx, f.OrgID, f.ResourceID, sha, decision)
			return err
		}
		sha := make([]byte, 32)
		require.NoError(t, step(0, sha, "approval"))
		pgCode(t, step(1, sha[:31], "allow"), "23514")
		pgCode(t, step(1, sha, "maybe"), "23514")
		pgCode(t, step(50, sha, "allow"), "23514")
		pgCode(t, step(0, sha, "allow"), "23505")
		_, err := pool.Exec(ctx, `INSERT INTO approval_plan_step (approval_id, idx, org_id, resource_id, text, sha256, classes, decision)
			VALUES ($1, 1, $2, $3, 'ls', $4, '{}', 'allow')`, id, otherOrg, f.ResourceID, sha)
		pgCode(t, err, "23503")
	})

	t.Run("internal stream tickets", func(t *testing.T) {
		agent := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "a21b")
		run := dbtest.AgentRun(t, pool, f.OrgID, agent, 10, 2)
		ticket := func(mode string, resource, runID *uuid.UUID, command *string) error {
			_, err := pool.Exec(ctx, `INSERT INTO stream_ticket (org_id, mode, resource_id, user_id, gateway_instance_id, target_server_id, expires_at, agent_run_id, command)
				VALUES ($1, $2, $3, $4, $5, $6, now() + interval '30 seconds', $7, $8)`,
				f.OrgID, mode, resource, f.MemberID, f.InstanceID, uuid.New(), runID, command)
			return err
		}
		res, ls := &f.ResourceID, "ls"
		pgCode(t, ticket("exec", res, &run, nil), "23514")
		pgCode(t, ticket("exec", res, nil, &ls), "23514")
		pgCode(t, ticket("web", res, &run, nil), "23514")
		pgCode(t, ticket("stream", nil, &run, nil), "23514")
		pgCode(t, ticket("bogus", res, nil, nil), "23514")
		require.NoError(t, ticket("exec", res, &run, &ls))
		require.NoError(t, ticket("stream", res, &run, nil))
		require.NoError(t, ticket("web", res, nil, nil))
		other := uuid.New()
		pgCode(t, ticket("stream", res, &other, nil), "23503")
	})

	t.Run("goose down and up", func(t *testing.T) {
		sqlDB := stdlib.OpenDBFromPool(owner)
		defer func() { _ = sqlDB.Close() }()
		p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
		require.NoError(t, err)
		count := func(sql string) (n int) {
			require.NoError(t, pool.QueryRow(ctx, sql).Scan(&n))
			return n
		}
		// rows the down migrations must delete: seeded by the subtests above
		require.Positive(t, count(`SELECT count(*) FROM approval_plan_step`))
		require.Positive(t, count(`SELECT count(*) FROM approval WHERE kind = 'plan'`))
		require.Positive(t, count(`SELECT count(*) FROM stream_ticket WHERE mode = 'exec'`))
		_, err = p.DownTo(ctx, 320)
		require.NoError(t, err)
		assert.Zero(t, count(`SELECT count(*) FROM approval WHERE kind = 'plan'`))
		assert.Zero(t, count(`SELECT count(*) FROM stream_ticket WHERE mode IN ('exec', 'stream')`))
		_, err = pool.Exec(ctx, `SELECT approval_plan_step FROM approval_plan_step LIMIT 0`)
		require.Error(t, err)
		_, err = p.Up(ctx)
		require.NoError(t, err)
	})
}

func insertRow(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(context.Background(), sql, args...).Scan(&id))
	return id
}
