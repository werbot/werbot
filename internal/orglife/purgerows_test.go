package orglife

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// unnamed are the rows of the whole database that do not have the text name in
// any column, by table. With the id of an organization these are the rows of all
// others, those of accounts and those without an organization.
func (r *rig) unnamed(t *testing.T, name string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, table := range one[[]string](t, r, `SELECT array_agg(relname::text) FROM pg_class
		WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'p') AND NOT relispartition`) {
		out[table] = one[string](t, r, fmt.Sprintf(`SELECT coalesce(string_agg(x::text, E'\n' ORDER BY x::text), '') FROM %s x
			WHERE $1 = '' OR strpos(x::text, $1) = 0`, pgx.Identifier{table}.Sanitize()), name)
	}
	return out
}

// named counts the rows of the organization org by table, without empty tables.
func (r *rig) named(t *testing.T, org uuid.UUID) map[string]int {
	t.Helper()
	out := map[string]int{"organization": one[int](t, r, "SELECT count(*) FROM organization WHERE id = $1", org),
		"user_ssh_key": one[int](t, r, "SELECT count(*) FROM user_ssh_key WHERE bound_org_id = $1", org)}
	for _, table := range one[[]string](t, r, `SELECT array_agg(table_name::text) FROM information_schema.columns
		WHERE table_schema = 'public' AND column_name = 'org_id'`) {
		out[table] = one[int](t, r, fmt.Sprintf("SELECT count(*) FROM %s WHERE org_id = $1", table), org)
	}
	maps.DeleteFunc(out, func(_ string, n int) bool { return n == 0 })
	return out
}

// lastMonth adds a row of org to the partition of another month and returns its
// name.
func (r *rig) lastMonth(t *testing.T, table string, org uuid.UUID, rows int) string {
	t.Helper()
	now := time.Now().UTC()
	at := now.AddDate(0, 0, -now.Day()) // the last day of the month before; a month ago can be this month on the 29th to 31st
	r.exec(t, "SELECT werbot_month_partitions($1, $2::timestamptz, $2::timestamptz)", table, at)
	sql := "INSERT INTO audit_event (org_id, actor_kind, action, created_at) SELECT $1, 'system', 'test', $2 FROM generate_series(1, $3)"
	if table == "query_event" {
		sql = "INSERT INTO query_event (org_id, session_id, t, kind, created_at) SELECT $1, $1, $2, 'query', $2 FROM generate_series(1, $3)"
	}
	r.exec(t, sql, org, at, rows)
	return table + at.Format("_200601")
}

// TestPurgeRemovesEveryOrgRow: every row of A goes, in the order and not by a
// foreign key, and every other row of the database stays as it was.
func TestPurgeRemovesEveryOrgRow(t *testing.T) {
	t.Parallel()
	r := newRowsRig(t)
	partitions := map[string]bool{}
	for _, table := range []string{"audit_event", "query_event"} {
		partitions[r.lastMonth(t, table, r.a.ID, 3)] = true
		r.lastMonth(t, table, r.b.ID, 3)
	}
	// Rows of no organization, and a person of both.
	r.exec(t, "INSERT INTO audit_event (actor_kind, action) VALUES ('system', 'test')")
	r.exec(t, "INSERT INTO one_time_token (token_hash, kind, user_id, expires_at) VALUES ('x', 'password_reset', $1, now())", r.a.Member)
	r.exec(t, "INSERT INTO oauth_auth_request (client_id, redirect_uri, code_challenge, scopes, expires_at) VALUES ('c', 'u', 'x', '{}', now())")
	r.exec(t, "INSERT INTO oauth_device_code (device_code_hash, user_code, client_id, scopes, expires_at) VALUES ('x', 'x', 'c', '{}', now())")
	r.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", r.b.ID, r.a.Member)
	r.exec(t, "INSERT INTO access_binding (org_id, subject_type, subject_id, resource_id, created_by) VALUES ($1, 'user', $2, $3, $4)",
		r.b.ID, r.a.Member, r.b.Resource, r.b.Owner)

	batches, last, err := r.purgeOrder(t)
	require.NoError(t, err)
	require.Empty(t, last)
	ofA, ofB, others := r.named(t, r.a.ID), r.named(t, r.b.ID), r.unnamed(t, r.a.ID.String())
	require.Greater(t, len(ofA), 60, "control")
	for p := range partitions {
		require.Equal(t, 3, ofA[p], "control: rows in %s", p)
	}
	for _, table := range batches {
		require.Positive(t, ofA[table], "control: %s", table)
		require.NotEmpty(t, others[table], "control: %s", table)
		n, err := purgeRows(t.Context(), r.pool, r.a.ID, table, purgeBatch)
		require.NoError(t, err)
		assert.EqualValues(t, ofA[table], n, "%s: a foreign key or a trigger was faster", table)
	}
	assert.Equal(t, map[string]int{"organization": 1, "user_ssh_key": 1}, r.named(t, r.a.ID))
	assert.Equal(t, others, r.unnamed(t, r.a.ID.String()))

	require.EqualValues(t, 1, r.exec(t, "DELETE FROM organization WHERE id = $1", r.a.ID))
	assert.Empty(t, r.named(t, r.a.ID))
	assert.Equal(t, others, r.unnamed(t, r.a.ID.String()))
	assert.Equal(t, others, r.unnamed(t, ""), "no row names A")
	assert.Equal(t, ofB, r.named(t, r.b.ID))
}

// TestPurgeRefusingTrigger: the signed row of A is refused while A is there, stays
// after the batches and goes with the row of A. That of B stays and is refused as
// before.
func TestPurgeRefusingTrigger(t *testing.T) {
	t.Parallel()
	r := newRowsRig(t)
	r.migrate(t, strings.ReplaceAll(refusing, "%s", "BEFORE"))
	for _, org := range []uuid.UUID{r.a.ID, r.b.ID} {
		r.exec(t, "INSERT INTO mod_plan VALUES ($1, $1)", org)
		r.exec(t, "INSERT INTO mod_link VALUES ($1)", org)
		r.exec(t, "INSERT INTO mod_signed VALUES ($1, $1, $1)", org)
		r.exec(t, "INSERT INTO mod_note VALUES ($1, $1)", org)
	}
	refused := func(org uuid.UUID) {
		t.Helper()
		_, err := r.sys.Exec(t.Context(), "DELETE FROM mod_signed WHERE org_id = $1", org)
		require.ErrorContains(t, err, "signed")
	}
	refused(r.a.ID)
	others := r.unnamed(t, r.a.ID.String())
	_, err := PurgeTables(t.Context(), r.pool, r.a.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"organization": 1, "user_ssh_key": 1, "mod_plan": 1, "mod_signed": 1}, r.named(t, r.a.ID))
	refused(r.a.ID)
	r.exec(t, "DELETE FROM organization WHERE id = $1", r.a.ID)
	assert.Equal(t, others, r.unnamed(t, ""), "no row names A, and all others are there")
	refused(r.b.ID)
}

// TestPurgeRefusingSession: a trigger of a module on session leaves many tables of the
// core to the last statement, with foreign keys that refuse among them, and all of
// them go with the row of A.
func TestPurgeRefusingSession(t *testing.T) {
	t.Parallel()
	r := newRowsRig(t)
	r.migrate(t, strings.ReplaceAll(refusing, "%s", "BEFORE")+
		"; CREATE TRIGGER mod_refuse BEFORE DELETE ON session FOR EACH ROW EXECUTE FUNCTION mod_refuse()")
	_, last, err := r.purgeOrder(t)
	require.NoError(t, err)
	for _, table := range []string{"session", "resource", "gateway", "resource_preset", "membership"} {
		require.Contains(t, last, table)
	}
	others := r.unnamed(t, r.a.ID.String())
	_, err = PurgeTables(t.Context(), r.pool, r.a.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, r.named(t, r.a.ID)["gateway"])
	r.exec(t, "DELETE FROM organization WHERE id = $1", r.a.ID)
	assert.Equal(t, others, r.unnamed(t, ""), "no row names A, and all others are there")
}

// TestPurgeBatches: a batch is a transaction of its own and has no more rows than
// it may, also in a table with partitions.
func TestPurgeBatches(t *testing.T) {
	t.Parallel()
	r := newRowsRig(t)
	r.migrate(t, `CREATE TABLE batch_log (id bigserial, tx xid8 DEFAULT pg_current_xact_id(), rows int, who text DEFAULT current_user);
		CREATE FUNCTION batch_log() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			INSERT INTO batch_log (rows) SELECT count(*) FROM gone; RETURN NULL; END $$;
		CREATE TRIGGER batch_log AFTER DELETE ON lock REFERENCING OLD TABLE AS gone FOR EACH STATEMENT EXECUTE FUNCTION batch_log();
		CREATE TRIGGER batch_log AFTER DELETE ON query_event REFERENCING OLD TABLE AS gone FOR EACH STATEMENT EXECUTE FUNCTION batch_log()`)
	for _, org := range []uuid.UUID{r.a.ID, r.b.ID} {
		r.exec(t, "INSERT INTO lock (org_id, target_type, reason) SELECT $1, 'all_agents', 'test' FROM generate_series(1, 24)", org)
		r.exec(t, "INSERT INTO query_event (org_id, session_id, t, kind) SELECT $1, $1, now(), 'query' FROM generate_series(1, 14)", org)
		r.lastMonth(t, "query_event", org, 10)
	}
	for _, table := range []string{"lock", "query_event"} {
		others := r.unnamed(t, r.a.ID.String())[table]
		require.Equal(t, 25, strings.Count(others, "\n")+1, "control")
		n, err := purgeRows(t.Context(), r.pool, r.a.ID, table, 10)
		require.NoError(t, err)
		assert.EqualValues(t, 25, n)
		assert.Equal(t, []int{10, 10, 5, 0}, one[[]int](t, r, "SELECT array_agg(rows ORDER BY id) FROM batch_log"))
		assert.Equal(t, 4, one[int](t, r, "SELECT count(DISTINCT tx) FROM batch_log"))
		assert.Equal(t, []string{"werbot_system"}, one[[]string](t, r, "SELECT array_agg(DISTINCT who) FROM batch_log"))
		assert.Equal(t, others, r.unnamed(t, "")[table])
		r.exec(t, "DELETE FROM batch_log")
	}
}

// TestPurgeSlowRows: rows that are too slow for a whole batch go in smaller ones. A
// row that is too slow alone is an error.
func TestPurgeSlowRows(t *testing.T) {
	t.Parallel()
	r := newRowsRig(t)
	r.migrate(t, `CREATE FUNCTION slow_row() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			PERFORM pg_sleep(OLD.reason::float8); RETURN OLD; END $$;
		CREATE TRIGGER slow_row BEFORE DELETE ON lock FOR EACH ROW EXECUTE FUNCTION slow_row()`)
	r.exec(t, "UPDATE lock SET reason = '0'")
	r.exec(t, "INSERT INTO lock (org_id, target_type, reason) SELECT $1, 'all_agents', '0.05' FROM generate_series(1, 24)", r.a.ID)
	pool, err := db.Open(t.Context(), r.pool.Config().ConnString()+"&statement_timeout=600")
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	n, err := purgeRows(t.Context(), pool, r.a.ID, "lock", 100)
	require.NoError(t, err)
	assert.EqualValues(t, 25, n, "a batch that was stopped is not counted")
	r.exec(t, "INSERT INTO lock (org_id, target_type, reason) VALUES ($1, 'all_agents', '5')", r.a.ID)
	_, err = purgeRows(t.Context(), pool, r.a.ID, "lock", purgeBatch)
	require.ErrorContains(t, err, "orglife: purge lock: ERROR: canceling statement due to statement timeout")
	assert.Equal(t, 1, one[int](t, r, "SELECT count(*) FROM lock WHERE org_id = $1", r.a.ID))
	assert.Equal(t, 1, one[int](t, r, "SELECT count(*) FROM lock WHERE org_id = $1", r.b.ID))
}

// TestPurgeErrorOnce: only a timeout makes the batches smaller. Any other error ends
// the purge at the first attempt.
func TestPurgeErrorOnce(t *testing.T) {
	t.Parallel()
	r := newRowsRig(t)
	r.migrate(t, `CREATE SEQUENCE attempts; GRANT USAGE ON SEQUENCE attempts TO werbot_system;
		CREATE FUNCTION attempt() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			PERFORM nextval('attempts'); RAISE EXCEPTION 'refused'; END $$;
		CREATE TRIGGER attempt BEFORE DELETE ON lock FOR EACH STATEMENT EXECUTE FUNCTION attempt()`)
	_, err := purgeRows(t.Context(), r.pool, r.a.ID, "lock", purgeBatch)
	require.ErrorContains(t, err, "refused")
	assert.Equal(t, 2, one[int](t, r, "SELECT nextval('attempts')"), "one attempt")
}

// awaitBlockedBy waits until a connection waits for a lock that the connection holder
// has: a wait for any other lock says nothing about where the purge is. When the test
// fails, then or later, it logs what every connection did at the last look.
func (r *rig) awaitBlockedBy(t *testing.T, holder int, msg string) {
	t.Helper()
	login := dbtest.LoginPool(t, r.pool)
	var last atomic.Value
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("connections at the last look, the test holds the lock in %d:\n%v", holder, last.Load())
		}
	})
	require.Eventually(t, func() bool {
		var blocked bool
		var all string
		err := login.QueryRow(t.Context(), `SELECT bool_or($1 = ANY (blockers)),
				string_agg(format('%s (%s) blocked by %s, %s %s/%s: %s', pid, backend_type, blockers, state, wait_event_type, wait_event, query), E'\n')
			FROM pg_stat_activity, pg_blocking_pids(pid) blockers WHERE datname = current_database()`, holder).Scan(&blocked, &all)
		if err != nil {
			all = err.Error()
		}
		last.Store(all)
		return blocked
	}, time.Minute, 20*time.Millisecond, msg)
}

// TestPurgeGoesOn: a purge that stops in the middle has deleted whole batches only
// and the next one does the rest.
func TestPurgeGoesOn(t *testing.T) {
	t.Parallel()
	r := newRowsRig(t)
	others := r.unnamed(t, r.a.ID.String())
	batches, _, err := r.purgeOrder(t)
	require.NoError(t, err)
	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	var holder int
	require.NoError(t, tx.QueryRow(t.Context(), "SELECT pg_backend_pid() FROM session WHERE org_id = $1 FOR UPDATE", r.a.ID).Scan(&holder))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var first int64
	stopped := make(chan error, 1)
	go func() {
		n, err := PurgeTables(ctx, r.pool, r.a.ID)
		first = n
		stopped <- err
	}()
	r.awaitBlockedBy(t, holder, "the purge waits for the session")
	cancel()
	err = <-stopped
	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "orglife: purge session")
	left := r.named(t, r.a.ID)
	at := slices.Index(batches, "session")
	require.Positive(t, at)
	for i, table := range batches {
		assert.Equal(t, i >= at, left[table] > 0, table)
	}
	assert.GreaterOrEqual(t, first, int64(at), "the rows that went are counted")
	require.NoError(t, tx.Rollback(t.Context()))

	rest, err := PurgeTables(t.Context(), r.pool, r.a.ID)
	require.NoError(t, err)
	assert.Positive(t, rest)
	assert.Equal(t, map[string]int{"organization": 1, "user_ssh_key": 1}, r.named(t, r.a.ID))
	again, err := PurgeTables(t.Context(), r.pool, r.a.ID)
	require.NoError(t, err)
	assert.Zero(t, again)
	assert.Equal(t, others, r.unnamed(t, r.a.ID.String()))
}
