package dbtest_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// notFilled are the tables that name an organization and have no row of a tenant.
var notFilled = map[string]string{
	"organization":      "parent_id names the parent of a child; NewChildTenant fills it",
	"oauth_signing_key": "the keys of the installation; org_id names the organization whose key store seals one",
}

// TestTenantFillsEveryTable: a full tenant has a row in every table that names
// an organization, so that "no row is left" proves something for each of them. A
// new table needs a row in NewFullTenant.
func TestTenantFillsEveryTable(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.NewFullTenant(t, pool, "a"), dbtest.NewFullTenant(t, pool, "b")

	// Every column that names an organization: org_id, and the foreign keys by
	// another name.
	rows, err := sys.Query(t.Context(), `SELECT c.relname || '.' || a.attname FROM pg_class c
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND NOT c.relispartition
		AND (a.attname = 'org_id' OR EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conrelid = c.oid AND k.contype = 'f'
			AND k.confrelid = 'organization'::regclass AND a.attnum = ANY (k.conkey)))`)
	require.NoError(t, err)
	columns, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Greater(t, len(columns), 60, "control")
	for _, c := range columns {
		table, column, _ := strings.Cut(c, ".")
		for _, tn := range []dbtest.Tenant{a, b} {
			var n int
			require.NoError(t, sys.QueryRow(t.Context(), "SELECT count(*) FROM "+table+" WHERE "+column+" = $1", tn.ID).Scan(&n))
			assert.Equal(t, notFilled[table] == "", n > 0, "%s: %d rows of %s", c, n, tn.Name)
		}
	}
}

// TestRows: a row is counted in its own organization only.
func TestRows(t *testing.T) {
	pool, _ := dbtest.New(t)
	a, b := dbtest.NewFullTenant(t, pool, "a"), dbtest.NewFullTenant(t, pool, "b")
	before, other := dbtest.Rows(t, pool, a.ID), dbtest.Rows(t, pool, b.ID)
	dbtest.User(t, pool, a.ID, "member")
	before["membership"]++
	assert.Equal(t, before, dbtest.Rows(t, pool, a.ID))
	assert.Equal(t, other, dbtest.Rows(t, pool, b.ID))
}

// TestNewChildTenant: a child is a tenant whose parent is the given one, and nothing
// changes for the parent or for B and its child.
func TestNewChildTenant(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	ofB := dbtest.NewChildTenant(t, pool, b.ID, "of-b")
	before := []map[string]int{dbtest.Rows(t, pool, a.ID), dbtest.Rows(t, pool, b.ID), dbtest.Rows(t, pool, ofB.ID)}
	child := dbtest.NewChildTenant(t, pool, a.ID, "child")
	assert.Equal(t, before, []map[string]int{dbtest.Rows(t, pool, a.ID), dbtest.Rows(t, pool, b.ID), dbtest.Rows(t, pool, ofB.ID)})
	assert.Equal(t, before[0], dbtest.Rows(t, pool, child.ID), "the same objects as another tenant")
	assert.True(t, strings.HasPrefix(child.Name, "child-"))
	parents := map[uuid.UUID]*uuid.UUID{a.ID: nil, b.ID: nil, ofB.ID: &b.ID, child.ID: &a.ID}
	for id, want := range parents {
		var got *uuid.UUID
		require.NoError(t, sys.QueryRow(t.Context(), "SELECT parent_id FROM organization WHERE id = $1", id).Scan(&got))
		assert.Equal(t, want, got)
	}
}
