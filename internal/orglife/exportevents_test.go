package orglife

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
)

// months are the names of the exported events in the order of their file, by
// path. The tenants have events of their own in the current month, left out here.
func months(t *testing.T, files map[string]string) map[string][]any {
	t.Helper()
	out := map[string][]any{}
	for path, file := range files {
		for _, row := range rows(t, file) {
			switch name := row["action"]; {
			case strings.HasPrefix(path, "queries/"):
				out[path] = append(out[path], row["text"])
			case strings.HasPrefix(path, "audit/") && name != "resource.update":
				out[path] = append(out[path], name)
			}
		}
	}
	return out
}

func both(byMonth map[string][]any) map[string][]any {
	out := map[string][]any{}
	for month, names := range byMonth {
		out["audit/"+month+".ndjson"], out["queries/"+month+".ndjson"] = names, names
	}
	return out
}

// TestExportEventMonths: a file has the events of one month in UTC, in the order
// of time, whatever the time zone of the database or of the server is. A month without events of
// the organization has no file, and days without events cost no transaction.
func TestExportEventMonths(t *testing.T) {
	// Not parallel: it sets time.Local.
	local, west := time.Local, time.FixedZone("west", -8*3600)
	t.Cleanup(func() { time.Local = local }) // after the pools of the rig are closed
	time.Local = west
	r := newExportRig(t, "")
	require.NoError(t, dbx.InOrg(t.Context(), r.one, r.a.ID, uuid.Nil, func(tx pgx.Tx) error {
		var zone string
		defer func() { assert.Equal(t, "America/New_York", zone, "control") }()
		return tx.QueryRow(t.Context(), "SHOW timezone").Scan(&zone)
	}))
	for name, at := range map[string]string{
		"b": "2026-01-31T23:59:59.999999Z", "a": "2026-01-01T00:00:00Z", "c": "2026-02-01T00:00:00Z",
		"d": "2026-02-01T04:59:59Z", "e": "2026-02-28T23:59:59.999999Z", "f": "2026-04-01T00:00:00Z",
	} {
		r.event(t, r.a, at, name)
	}
	r.event(t, r.b, "2026-03-15T00:00:00Z", "of B")
	r.event(t, r.b, "2026-02-01T00:00:00Z", "of B")

	files := r.export(t, r.a.ID)
	assert.Equal(t, both(map[string][]any{"2026-01": {"a", "b"}, "2026-02": {"c", "d", "e"}, "2026-04": {"f"}}), months(t, files))
	assert.Contains(t, files["audit/2026-01.ndjson"], `"created_at": "2026-01-31T23:59:59.999999+00:00"`)
	for path := range files {
		assert.NotContains(t, path, "2026-03")
	}

	r.exec(t, "DELETE FROM audit_event WHERE org_id = $1", r.a.ID)
	r.exec(t, "DELETE FROM query_event WHERE org_id = $1", r.a.ID)
	files = r.export(t, r.a.ID)
	assert.Empty(t, months(t, files))
	for path := range files {
		assert.True(t, strings.HasPrefix(path, "tables/"), path)
	}
	// one for the columns, one for each kind of events, one for each table
	assert.Equal(t, 3+len(files), r.begun)
}

// TestExportWhileEventsChange: rows that arrive or go while an export runs do
// not stop it, and no row is in it twice. Each day is a transaction of its own.
func TestExportWhileEventsChange(t *testing.T) {
	t.Parallel()
	r := newExportRig(t, "")
	r.exec(t, "DELETE FROM audit_event WHERE org_id = $1", r.a.ID)
	for name, at := range map[string]string{"1": "2026-01-10T00:00:00Z", "2": "2026-01-11T00:00:00Z", "3": "2026-02-10T00:00:00Z", "4": "2026-03-10T00:00:00Z"} {
		r.event(t, r.a, at, name)
	}
	audit := func(files map[string]string) map[string][]any {
		out := months(t, files)
		maps.DeleteFunc(out, func(path string, _ []any) bool { return strings.HasPrefix(path, "queries/") })
		return out
	}
	want := map[string][]any{"audit/2026-01.ndjson": {"1", "2"}, "audit/2026-02.ndjson": {"3"}, "audit/2026-03.ndjson": {"4"}}
	require.Equal(t, want, audit(r.export(t, r.a.ID)), "control")

	// transactions: 0 columns, 1 the first day, 2 to 5 the days
	r.before = func(n int) {
		if n == 3 {
			r.event(t, r.a, "2026-01-10T12:00:00Z", "too late")
			r.event(t, r.a, "2026-01-11T12:00:00Z", "in time")
			r.ddl(t, "DROP TABLE audit_event_202602")
		}
	}
	files := r.export(t, r.a.ID)
	assert.Equal(t, map[string][]any{"audit/2026-01.ndjson": {"1", "2", "in time"}, "audit/2026-03.ndjson": {"4"}}, audit(files))
	assert.NotContains(t, files, "audit/2026-02.ndjson")
}

// TestExportWithoutStatementTimeout: a table and a day that take longer than the
// statement_timeout of the pool are exported.
func TestExportWithoutStatementTimeout(t *testing.T) {
	// Not parallel: it sets a time limit that load can use up.
	r := newExportRig(t, "&statement_timeout=400ms")
	r.exec(t, "DELETE FROM audit_event WHERE org_id = $1", r.a.ID)
	r.event(t, r.a, "2026-01-10T00:00:00Z", "slow")
	r.ddl(t, `CREATE TABLE ee_slow (org_id uuid, name text);
		SELECT werbot_org_rls('ee_slow');
		CREATE POLICY slow ON ee_slow AS RESTRICTIVE TO werbot_app USING (pg_sleep(0.5) IS NOT NULL);
		CREATE POLICY slow ON audit_event AS RESTRICTIVE TO werbot_app USING (pg_sleep(0.5) IS NOT NULL)`)
	r.exec(t, "INSERT INTO ee_slow VALUES ($1, 'slow')", r.a.ID)
	for _, table := range []string{"ee_slow", "audit_event"} {
		err := dbx.InOrgReadOnly(t.Context(), r.one, r.a.ID, uuid.Nil, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), "SELECT * FROM "+table)
			return err
		})
		require.ErrorContains(t, err, "57014", "control: %s is slow", table)
	}
	files := r.export(t, r.a.ID)
	assert.Contains(t, files["tables/ee_slow.ndjson"], "slow")
	assert.Contains(t, files["audit/2026-01.ndjson"], "slow")
}

// TestExportRowsStop: a failure ends the export with an error and leaves the
// connection to the others.
func TestExportRowsStop(t *testing.T) {
	t.Parallel()
	r := newExportRig(t, "")
	r.ddl(t, "CREATE TABLE ee_gone (org_id uuid); SELECT werbot_org_rls('ee_gone')")
	a, _ := testArchive(t, t.TempDir())
	r.before = func(n int) {
		if n == 1 {
			r.ddl(t, "DROP TABLE ee_gone")
		}
	}
	require.ErrorContains(t, writeRows(t.Context(), r.one, a, r.a.ID), "ee_gone")
	r.before = nil
	assert.NotEmpty(t, r.export(t, r.a.ID))
}
