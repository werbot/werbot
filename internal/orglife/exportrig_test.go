package orglife

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// exportRig is a rig with one connection for the export, the least it needs. A
// connection of it begins in another time zone than UTC, and before begins with
// every transaction.
type exportRig struct {
	*rig
	one    *pgxpool.Pool
	before func(n int) // n counts the transactions of the export from 0
	begun  int
}

func newExportRig(t *testing.T, params string) *exportRig {
	t.Helper()
	r := &exportRig{rig: newRig(t)}
	pool, err := db.Open(t.Context(), r.pool.Config().ConnString()+"&timezone=America/New_York"+params)
	require.NoError(t, err)
	cfg := pool.Config()
	pool.Close()
	cfg.MaxConns, cfg.MinConns = 1, 0
	cfg.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
		if r.before != nil {
			r.before(r.begun)
		}
		r.begun++
		return true, nil
	}
	r.one, err = pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(r.one.Close)
	return r
}

// export is what an archive of org has: the rows by the path of their file.
func (r *exportRig) export(t *testing.T, org uuid.UUID) map[string]string {
	t.Helper()
	r.begun = 0
	a, stored := testArchive(t, t.TempDir())
	require.NoError(t, writeRows(t.Context(), r.one, a, org))
	require.NoError(t, a.close(exportHead(), 0))
	_, files := unpacked(t, opened(t, stored))
	verifiedManifest(t, files)
	delete(files, "README.md")
	delete(files, "manifest.json")
	return files
}

// rows are the objects of an exported file.
func rows(t *testing.T, file string) (out []map[string]any) {
	t.Helper()
	for line := range strings.Lines(file) {
		var row map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &row), line)
		out = append(out, row)
	}
	return out
}

func (r *exportRig) ddl(t *testing.T, sql string) {
	t.Helper()
	_, err := dbtest.OwnerPool(t, r.pool).Exec(t.Context(), sql)
	require.NoError(t, err, sql)
}

func (r *exportRig) columns(t *testing.T) (out []ExportColumn) {
	t.Helper()
	require.NoError(t, dbx.InOrgReadOnly(t.Context(), r.pool, r.a.ID, uuid.Nil, func(tx pgx.Tx) (err error) {
		out, err = ExportColumns(t.Context(), tx)
		return err
	}))
	return out
}

// event adds an audit event and a query of tn at the time at, both named name.
func (r *exportRig) event(t *testing.T, tn dbtest.Tenant, at, name string) {
	t.Helper()
	for _, table := range []string{"audit_event", "query_event"} {
		r.exec(t, fmt.Sprintf("SELECT werbot_month_partitions('%s', $1::timestamptz, $1::timestamptz)", table), at)
	}
	r.exec(t, "INSERT INTO audit_event (org_id, actor_kind, action, created_at) VALUES ($1, 'system', $2, $3)", tn.ID, name, at)
	r.exec(t, "INSERT INTO query_event (org_id, session_id, t, kind, text, created_at) VALUES ($1, $2, $3, 'query', $4, $3)", tn.ID, tn.Session, at, name)
}
