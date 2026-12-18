package migrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// auditColumns are the audit_event columns before 00400 added xid.
const auditColumns = "id, org_id, actor_user_id, actor_kind, action, target_type, target_id, ip, data, created_at"

// headAuditIndexes are the audit_event indexes of 00002 and 00163.
var headAuditIndexes = map[string]string{
	"audit_event_pkey":            "CREATE UNIQUE INDEX audit_event_pkey ON public.audit_event USING btree (id)",
	"audit_event_org_created_idx": "CREATE INDEX audit_event_org_created_idx ON public.audit_event USING btree (org_id, created_at DESC)",
	"audit_event_agent_run_idx": "CREATE INDEX audit_event_agent_run_idx ON public.audit_event USING btree (org_id, ((data ->> 'agent_run_id'::text)), created_at)" +
		" WHERE ((action = 'session.deny'::text) AND (data ? 'agent_run_id'::text))",
}

// tableIndexes returns the definitions of the indexes on the table itself (not its partitions), by name.
func tableIndexes(t *testing.T, pool *pgxpool.Pool, table string) map[string]string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT indexname, replace(indexdef, ' ON ONLY ', ' ON ') FROM pg_indexes
		WHERE schemaname = 'public' AND tablename = $1`, table)
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, def string
		require.NoError(t, rows.Scan(&name, &def))
		out[name] = def
	}
	require.NoError(t, rows.Err())
	return out
}

// partitions returns the partition names of parent in order.
func partitions(t *testing.T, pool *pgxpool.Pool, parent string) (names []string) {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = to_regclass($1) ORDER BY 1`, parent)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var n string
		require.NoError(t, rows.Scan(&n))
		names = append(names, n)
	}
	require.NoError(t, rows.Err())
	return names
}

// monthNames returns <parent>_YYYYMM for each UTC month from the month of from through months after the current one.
func monthNames(parent string, from time.Time, months int) (names []string) {
	from, now := from.UTC(), time.Now().UTC()
	last := time.Date(now.Year(), now.Month()+time.Month(months), 1, 0, 0, 0, 0, time.UTC)
	for m := time.Date(from.Year(), from.Month(), 1, 0, 0, 0, 0, time.UTC); !m.After(last); m = m.AddDate(0, 1, 0) {
		names = append(names, parent+"_"+m.Format("200601"))
	}
	return names
}

// snapshotAudit copies the pre-00400 columns of audit_event into audit_snap:
// owner creates the table, pool copies the rows (ownerDB, rowsPool).
func snapshotAudit(t *testing.T, owner, pool *pgxpool.Pool) {
	t.Helper()
	_, err := owner.Exec(context.Background(), "DROP TABLE IF EXISTS audit_snap; CREATE TABLE audit_snap AS SELECT "+auditColumns+" FROM audit_event WITH NO DATA")
	require.NoError(t, err)
	_, err = pool.Exec(context.Background(), "INSERT INTO audit_snap SELECT "+auditColumns+" FROM audit_event")
	require.NoError(t, err)
}

// assertAuditMatchesSnapshot: audit_event holds exactly the rows of audit_snap, column by column.
func assertAuditMatchesSnapshot(t *testing.T, pool *pgxpool.Pool, rows int) {
	t.Helper()
	assert.Equal(t, rows, count22(t, pool, "SELECT count(*) FROM audit_event"))
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM (SELECT "+auditColumns+" FROM audit_event EXCEPT SELECT * FROM audit_snap) d"))
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM (SELECT * FROM audit_snap EXCEPT SELECT "+auditColumns+" FROM audit_event) d"))
}

func relkind(t *testing.T, pool *pgxpool.Pool, table string) (k string) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(), "SELECT relkind::text FROM pg_class WHERE oid = to_regclass($1)", table).Scan(&k))
	return k
}

// TestAuditEventPartitionMigration: 00400 keeps every row and column, stamps
// one xid, partitions by month from the first data month to now + 3 months,
// keeps both HEAD indexes and adds the (org_id, xid, id) index.
func TestAuditEventPartitionMigration(t *testing.T) {
	pool := ownerDB(t)
	ctx := context.Background()
	pr := provider22(t, pool)
	_, err := pr.DownTo(ctx, 399)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO audit_event (org_id, actor_user_id, actor_kind, action, target_type, target_id, ip, data, created_at)
		SELECT CASE WHEN g <= 10 THEN NULL ELSE $1::uuid END, CASE WHEN g % 2 = 0 THEN gen_random_uuid() END, 'user', 'session.start',
			'session', g::text, '10.0.0.0'::inet + g, jsonb_build_object('pad', repeat('x', 4000), 'g', g),
			now() - make_interval(months => (g % 3) * 6 + 1, secs => g)
		FROM generate_series(1, 1000) g`, dbtest.Org(t, pool))
	require.NoError(t, err)
	var first time.Time
	require.NoError(t, pool.QueryRow(ctx, "SELECT min(created_at) FROM audit_event").Scan(&first))
	snapshotAudit(t, pool, pool)

	_, err = pr.UpTo(ctx, 400)
	require.NoError(t, err)
	assertAuditMatchesSnapshot(t, pool, 1000)
	assert.Equal(t, 1, count22(t, pool, "SELECT count(DISTINCT xid) FROM audit_event"), "every copied row has the migration's xid")
	assert.Equal(t, "p", relkind(t, pool, "audit_event"))
	assert.Equal(t, monthNames("audit_event", first, 3), partitions(t, pool, "audit_event"))
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM pg_class WHERE relname LIKE '%legacy%'"))

	idx := tableIndexes(t, pool, "audit_event")
	assert.Len(t, idx, 4)
	assert.Equal(t, headAuditIndexes["audit_event_org_created_idx"], idx["audit_event_org_created_idx"])
	assert.Equal(t, headAuditIndexes["audit_event_agent_run_idx"], idx["audit_event_agent_run_idx"])
	assert.Equal(t, "CREATE INDEX audit_event_org_xid_idx ON public.audit_event USING btree (org_id, xid, id)", idx["audit_event_org_xid_idx"])
	assert.Equal(t, "CREATE UNIQUE INDEX audit_event_pkey ON public.audit_event USING btree (id, created_at)", idx["audit_event_pkey"])
}

// TestAuditEventPartitionMigrationEmpty: an empty table gets the partitions of the current month … +3.
func TestAuditEventPartitionMigrationEmpty(t *testing.T) {
	pool := ownerDB(t)
	ctx := context.Background()
	pr := provider22(t, pool)
	_, err := pr.DownTo(ctx, 399)
	require.NoError(t, err)
	require.Zero(t, count22(t, pool, "SELECT count(*) FROM audit_event"))
	_, err = pr.UpTo(ctx, 400)
	require.NoError(t, err)
	assert.Equal(t, monthNames("audit_event", time.Now(), 3), partitions(t, pool, "audit_event"))
}

// TestAuditEventPartitionDown: Down restores the plain 00002 table with its
// rows and both HEAD indexes; 00163 Down finds its index and Up partitions again.
func TestAuditEventPartitionDown(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	pr := provider22(t, owner)
	_, err := pool.Exec(ctx, `SELECT werbot_month_partitions('audit_event', now() - interval '100 days', now());
		INSERT INTO audit_event (actor_kind, action, data, created_at)
		SELECT 'system', 'test.down', jsonb_build_object('g', g), now() - make_interval(days => g * 20) FROM generate_series(1, 5) g`)
	require.NoError(t, err)
	snapshotAudit(t, owner, pool)

	_, err = pr.DownTo(ctx, 399)
	require.NoError(t, err)
	assert.Equal(t, "r", relkind(t, pool, "audit_event"))
	assertAuditMatchesSnapshot(t, pool, 5)
	assert.Equal(t, headAuditIndexes, tableIndexes(t, pool, "audit_event"))
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM pg_proc WHERE proname = 'werbot_month_partitions'"))

	_, err = pr.DownTo(ctx, 162)
	require.NoError(t, err)
	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, "p", relkind(t, pool, "audit_event"))
	assertAuditMatchesSnapshot(t, pool, 5)
}

// TestAuditlogWriteAfterPartitioning: auditlog.Write lands in the current
// month's partition with its transaction's xid; the journal reads it unchanged.
func TestAuditlogWriteAfterPartitioning(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	var part, want string
	var sameXID bool
	require.NoError(t, dbx.InOrg(ctx, pool, f.OrgID, f.OwnerID, func(tx pgx.Tx) error {
		if err := auditlog.Write(ctx, tx, auditlog.Event{OrgID: &f.OrgID, ActorUserID: &f.OwnerID, ActorKind: "user",
			Action: "session.start", TargetType: "session", TargetID: "s1"}); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT tableoid::regclass::text, 'audit_event_' || to_char(now() AT TIME ZONE 'UTC', 'YYYYMM'),
			xid = pg_current_xact_id() FROM audit_event WHERE org_id = $1 AND action = 'session.start'`, f.OrgID).Scan(&part, &want, &sameXID)
	}))
	assert.Equal(t, want, part)
	assert.True(t, sameXID, "xid is the writing transaction's")

	svc := audit.New(audit.NewPostgres(pool))
	p := principal.Principal{UserID: f.OwnerID, OrgID: f.OrgID, Role: principal.RoleOwner}
	events, _, err := svc.ListEvents(ctx, p, audit.Filter{Action: "session"})
	require.NoError(t, err)
	require.Len(t, events, 1)
	e, err := svc.GetEvent(ctx, p, events[0].ID)
	require.NoError(t, err)
	assert.Equal(t, "s1", e.TargetID)
}

// TestMonthPartitionsUTC: months are UTC whatever the session time zone, and a repeated call is a no-op.
func TestMonthPartitionsUTC(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	conn, err := dbtest.SystemPool(t, pool).Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(ctx, "SET TimeZone = 'Asia/Tokyo'")
	require.NoError(t, err)
	for range 2 {
		_, err = conn.Exec(ctx, "SELECT werbot_month_partitions('audit_event', '2031-01-31 23:30+00', '2031-01-31 23:30+00')")
		require.NoError(t, err)
	}
	var bound string
	_, err = conn.Exec(ctx, "SET TimeZone = 'UTC'")
	require.NoError(t, err)
	require.NoError(t, conn.QueryRow(ctx, "SELECT pg_get_expr(relpartbound, oid) FROM pg_class WHERE relname = 'audit_event_203101'").Scan(&bound))
	assert.Equal(t, "FOR VALUES FROM ('2031-01-01 00:00:00+00') TO ('2031-02-01 00:00:00+00')", bound)
	assert.Zero(t, count22(t, sys, "SELECT count(*) FROM pg_class WHERE relname = 'audit_event_203102'"))
}

// TestMonthPartitionsDoNotBlockWrites: creating a partition waits for no
// reader and blocks no writer of audit_event while its transaction is open.
func TestMonthPartitionsDoNotBlockWrites(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	reader, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = reader.Rollback(ctx) }()
	_, err = reader.Exec(ctx, "SELECT 1 FROM audit_event LIMIT 1") // ACCESS SHARE until rollback
	require.NoError(t, err)

	creator, err := dbtest.SystemPool(t, pool).Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = creator.Rollback(ctx) }()
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err = creator.Exec(cctx, "SELECT werbot_month_partitions('audit_event', '2032-06-15+00', '2032-06-15+00')")
	require.NoError(t, err, "partition creation must not wait for a reader")

	ictx, icancel := context.WithTimeout(ctx, time.Second)
	defer icancel()
	_, err = sys.Exec(ictx, "INSERT INTO audit_event (actor_kind, action) VALUES ('system', 'test.write')")
	require.NoError(t, err, "a write must not wait for partition creation")
	require.NoError(t, creator.Commit(ctx))
	assert.Equal(t, 1, count22(t, sys, "SELECT count(*) FROM pg_inherits WHERE inhrelid = to_regclass('audit_event_203206')"))
}
