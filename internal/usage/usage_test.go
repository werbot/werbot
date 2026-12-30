package usage

import (
	"context"
	"sync/atomic"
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

// env is a database with two organizations, each with members and an agent.
type env struct {
	pool, sys *pgxpool.Pool
	a, b      dbtest.Tenant
	queries   atomic.Int64 // statements of pool
}

func (e *env) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	e.queries.Add(1)
	return ctx
}

func (*env) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func newEnv(t testing.TB) *env {
	t.Helper()
	base, _ := dbtest.New(t)
	e := &env{sys: dbtest.SystemPool(t, base), a: dbtest.NewTenant(t, base, "a"), b: dbtest.NewTenant(t, base, "b")}
	cfg := base.Config()
	cfg.ConnConfig.Tracer = e
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	e.pool = pool
	return e
}

// row is a row of usage_daily, day as YYYY-MM-DD.
type row struct {
	Org     uuid.UUID
	Day     string
	Kind    Kind
	Subject uuid.UUID
}

func (e *env) rows(t *testing.T) []row {
	t.Helper()
	rows, err := e.sys.Query(t.Context(), "SELECT org_id, to_char(day, 'YYYY-MM-DD'), kind, subject_id FROM usage_daily ORDER BY day, kind")
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	require.NoError(t, err)
	return out
}

func (e *env) add(t *testing.T, org uuid.UUID, day time.Time, kind Kind, subject uuid.UUID) {
	t.Helper()
	_, err := e.sys.Exec(t.Context(), "INSERT INTO usage_daily (org_id, day, kind, subject_id) VALUES ($1, $2, $3, $4)",
		org, date(day), kind, subject)
	require.NoError(t, err)
}

func (e *env) inOrg(t *testing.T, org uuid.UUID, fn func(pgx.Tx) error) {
	t.Helper()
	require.NoError(t, dbx.InOrg(t.Context(), e.pool, org, uuid.Nil, fn))
}

func (e *env) system(t *testing.T, fn func(pgx.Tx) error) {
	t.Helper()
	require.NoError(t, dbx.System(t.Context(), e.pool, dbx.ReasonUsage, fn))
}

// lastMonth fills A with u1 on two days, u2 on the first day of the 30 days
// with today, u3 a day before it and an agent; B has a person of its own.
func (e *env) lastMonth(t *testing.T, now time.Time) {
	t.Helper()
	ago := func(days int) time.Time { return now.AddDate(0, 0, -days) }
	e.add(t, e.a.ID, ago(1), KindHuman, e.a.Owner)
	e.add(t, e.a.ID, ago(3), KindHuman, e.a.Owner)
	e.add(t, e.a.ID, ago(29), KindHuman, e.a.Admin)
	e.add(t, e.a.ID, ago(30), KindHuman, e.a.Member)
	e.add(t, e.a.ID, ago(2), KindAgent, e.a.Agent)
	e.add(t, e.b.ID, ago(1), KindHuman, e.b.Owner)
}

var (
	noon  = time.Date(2027, 3, 14, 12, 0, 0, 0, time.UTC)
	first = noon.AddDate(0, 0, -29) // 30 days with today
)

func TestActive(t *testing.T) {
	e := newEnv(t)
	e.lastMonth(t, noon)
	count := func(tx pgx.Tx, org uuid.UUID) Counts {
		n, err := Active(t.Context(), tx, org, first, noon)
		require.NoError(t, err)
		return n
	}
	e.inOrg(t, e.a.ID, func(tx pgx.Tx) error {
		assert.Equal(t, Counts{Humans: 2, Agents: 1}, count(tx, e.a.ID))
		assert.Equal(t, Counts{}, count(tx, e.b.ID), "a transaction of A sees nobody of B")
		return nil
	})
	e.system(t, func(tx pgx.Tx) error {
		assert.Equal(t, Counts{Humans: 1}, count(tx, e.b.ID), "a system transaction counts only the organization asked for")
		return nil
	})
}

func TestSubjects(t *testing.T) {
	e := newEnv(t)
	e.lastMonth(t, noon)
	_, err := e.sys.Exec(t.Context(), "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", e.a.ID, e.a.Admin)
	require.NoError(t, err)
	day := func(ago int) time.Time { return noon.Truncate(24*time.Hour).AddDate(0, 0, -ago) }
	want := []Subject{
		{Kind: KindHuman, ID: e.a.Owner, Name: e.a.Name, LastDay: day(1)},
		{Kind: KindHuman, ID: e.a.Admin, LastDay: day(29)}, // left the organization: no name
		{Kind: KindAgent, ID: e.a.Agent, Name: e.a.Name, LastDay: day(2)},
	}
	check := func(tx pgx.Tx) error {
		got, err := Subjects(t.Context(), tx, e.a.ID, first, noon)
		assert.Equal(t, want, got)
		return err
	}
	e.inOrg(t, e.a.ID, check)
	e.system(t, check)
}
