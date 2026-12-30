package werbottest

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// ExportColumn is a column of a table with rows of organizations and what the
// data export of an organization does with it.
type ExportColumn = orglife.ExportColumn

// ExportColumns returns every column of the tables with rows of organizations
// in the database of pool (DB), those of modules too. stale are the decisions of
// the core that none of these columns needs: with the tables of all modules it
// is empty.
func ExportColumns(t testing.TB, pool *pgxpool.Pool) (columns []ExportColumn, stale []string) {
	t.Helper()
	// Only the catalog is read, so any organization will do.
	require.NoError(t, dbx.InOrgReadOnly(context.Background(), pool, uuid.New(), uuid.Nil, func(tx pgx.Tx) (err error) {
		columns, err = orglife.ExportColumns(context.Background(), tx)
		return err
	}))
	return columns, orglife.StaleExportDecisions(columns)
}

// ExportRows returns the rows of the organization org as its data export writes
// them, one JSON object per line, by table. It has the audit events and queries
// as two tables and not by month, and no organization, members or recordings.
func ExportRows(t testing.TB, pool *pgxpool.Pool, org uuid.UUID) map[string]string {
	t.Helper()
	rows, err := orglife.ExportedRows(context.Background(), pool, org)
	require.NoError(t, err)
	return rows
}
