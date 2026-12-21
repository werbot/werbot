package migrations_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// usageRow is a row of usage_daily, day as YYYY-MM-DD.
type usageRow struct {
	Org     uuid.UUID
	Day     string
	Kind    string
	Subject uuid.UUID
}

func usageRows(t *testing.T, pool *pgxpool.Pool) []usageRow {
	t.Helper()
	rows, err := pool.Query(t.Context(), "SELECT org_id, to_char(day, 'YYYY-MM-DD'), kind, subject_id FROM usage_daily")
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[usageRow])
	require.NoError(t, err)
	return out
}

// TestUsageBackfill: 00820 carries over who acted in the last 30 days, one
// row per UTC day whatever the time zone of the connection, by the rules of
// the running server: no failed MFA, no password reset, no system event, the
// agent of a run and not its sponsor, no instance admin who is no member.
// Down drops the table.
func TestUsageBackfill(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	cfg := owner.Config()
	cfg.ConnConfig.RuntimeParams["timezone"] = "Pacific/Kiritimati" // UTC+14: noon UTC is the next day there
	far, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(far.Close)
	require.Equal(t, "Pacific/Kiritimati", one[string](t, far, "SELECT current_setting('timezone')"))
	pr := provider22(t, far)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := pool.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	noon := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	ago := func(days int) time.Time { return noon.AddDate(0, 0, -days) }
	exec("SELECT werbot_month_partitions('audit_event', $1, now())", ago(40))
	a, b := dbtest.Org(t, pool), dbtest.Org(t, pool)
	user := func() uuid.UUID { return dbtest.User(t, pool, a, "member") }
	member, idle, old, left, memberAdmin, sponsor := user(), user(), user(), user(), user(), user()
	strangerAdmin := dbtest.User(t, pool, b, "member")
	exec("UPDATE users SET instance_admin = true WHERE id = ANY($1)", []uuid.UUID{memberAdmin, strangerAdmin})
	exec("DELETE FROM membership WHERE user_id = $1", left)
	event := func(org *uuid.UUID, user uuid.UUID, kind, action string, at time.Time) {
		t.Helper()
		exec("INSERT INTO audit_event (org_id, actor_user_id, actor_kind, action, created_at) VALUES ($1, $2, $3, $4, $5)", org, user, kind, action, at)
	}
	agent := dbtest.Agent(t, pool, a, member, "bot45")
	run := func(at time.Time) uuid.UUID {
		t.Helper()
		id := dbtest.AgentRun(t, pool, a, agent, 10, 2)
		exec("UPDATE agent_run SET started_at = $2 WHERE id = $1", id, at)
		return id
	}
	f := dbtest.Fixture{OrgID: a, ResourceID: dbtest.Resource(t, pool, a, "r45", nil), GatewayID: dbtest.Gateway(t, pool, a, "gw45")}
	f.InstanceID = dbtest.Instance(t, pool, a, f.GatewayID)
	start := func(user uuid.UUID, sessionID string, at time.Time) {
		t.Helper()
		exec(`INSERT INTO audit_event (org_id, actor_user_id, actor_kind, action, data, created_at)
			VALUES ($1, $2, 'user', 'session.start', jsonb_build_object('session_id', $3::text), $4)`, a, user, sessionID, at)
	}

	_, err = pr.DownTo(t.Context(), 801)
	require.NoError(t, err)
	event(&a, member, "user", "x.y", ago(3))
	event(&a, member, "user", "x.z", ago(3))
	event(&a, member, "user", "x.y", ago(5))
	event(&a, left, "user", "x.y", ago(4))
	event(&a, memberAdmin, "user", "x.y", ago(4))
	event(&a, strangerAdmin, "user", "x.y", ago(4))
	event(&b, strangerAdmin, "user", "x.y", ago(4))
	event(&a, idle, "user", "auth.mfa.fail", ago(1))
	event(&a, idle, "user", "auth.password_reset_request", ago(1))
	event(&a, idle, "user", "auth.password_reset", ago(1))
	event(&a, idle, "system", "x.y", ago(1))
	event(&a, idle, "gateway", "x.y", ago(1))
	event(nil, idle, "user", "x.y", ago(1))
	event(&a, old, "user", "x.y", ago(31))
	run(ago(2))
	run(ago(31))
	event(&a, sponsor, "user", "agent.run.start", ago(2))
	runSession := f.StartSession(t, pool, sponsor)
	exec("UPDATE session SET agent_run_id = $2 WHERE id = $1", runSession, run(ago(2)))
	start(sponsor, runSession.String(), ago(2))
	start(sponsor, f.StartSession(t, pool, sponsor).String(), ago(6)) // a session of its own
	start(sponsor, uuid.NewString(), ago(7))                          // of a session that is gone
	start(sponsor, "not a uuid", ago(8))

	_, err = pr.UpTo(t.Context(), 820)
	require.NoError(t, err)
	day := func(days int) string { return ago(days).Format(time.DateOnly) }
	assert.ElementsMatch(t, []usageRow{
		{a, day(3), "human", member}, {a, day(5), "human", member}, {a, day(4), "human", left}, {a, day(4), "human", memberAdmin},
		{b, day(4), "human", strangerAdmin}, {a, day(2), "agent", agent},
		{a, day(6), "human", sponsor}, {a, day(7), "human", sponsor}, {a, day(8), "human", sponsor},
	}, usageRows(t, pool))

	_, err = pr.DownTo(t.Context(), 801)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM pg_class WHERE relname LIKE 'usage\\_daily%'"))
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.Len(t, usageRows(t, pool), 9, "up again")
}

// TestMigrationUsageDaily: usage_daily takes only people and agents, a
// transaction of B neither sees nor writes a row of A, and the rows go with
// their organization.
func TestMigrationUsageDaily(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.Org(t, pool), dbtest.Org(t, pool)
	insert := func(in, org uuid.UUID, kind string) error {
		return dbx.InOrg(t.Context(), pool, in, uuid.Nil, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), "INSERT INTO usage_daily (org_id, day, kind, subject_id) VALUES ($1, '2027-03-14', $2, $3)", org, kind, uuid.New())
			return err
		})
	}
	count := func(in uuid.UUID) (n int) {
		require.NoError(t, dbx.InOrg(t.Context(), pool, in, uuid.Nil, func(tx pgx.Tx) error {
			return tx.QueryRow(t.Context(), "SELECT count(*) FROM usage_daily").Scan(&n)
		}))
		return n
	}
	change := func(in uuid.UUID, sql string) (n int64) {
		require.NoError(t, dbx.InOrg(t.Context(), pool, in, uuid.Nil, func(tx pgx.Tx) error {
			tag, err := tx.Exec(t.Context(), sql)
			n = tag.RowsAffected()
			return err
		}))
		return n
	}
	require.NoError(t, insert(a, a, "human"))
	require.NoError(t, insert(a, a, "agent"))
	violates(t, insert(a, a, "bot"), "23514", "usage_daily_kind_check")
	assert.Equal(t, 2, count(a))
	assert.Zero(t, count(b))
	assert.Equal(t, "42501", sqlState(insert(b, a, "human")), "B writes no row of A")
	assert.Zero(t, change(b, "UPDATE usage_daily SET day = day + 1"))
	assert.Zero(t, change(b, "DELETE FROM usage_daily"))
	assert.Equal(t, 2, count(a))

	require.NoError(t, insert(b, b, "human"))
	_, err := sys.Exec(t.Context(), "DELETE FROM organization WHERE id = $1", a)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, sys, "SELECT count(*) FROM usage_daily"), "only the row of B")
}
