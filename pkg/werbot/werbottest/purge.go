package werbottest

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// NewFullTenant inserts a Tenant with a row in every table of the core that names
// an organization into the database of pool (DB).
func NewFullTenant(t testing.TB, pool *pgxpool.Pool, name string) Tenant {
	t.Helper()
	return dbtest.NewFullTenant(t, pool, name)
}

// PurgeTables deletes the rows of the organization org as its purge does, those of
// modules too. What may refuse while the organization is there is left, with
// what it hangs on: it goes with the row of the organization.
func PurgeTables(t testing.TB, pool *pgxpool.Pool, org uuid.UUID) {
	t.Helper()
	_, err := orglife.PurgeTables(context.Background(), pool, org)
	require.NoError(t, err)
}
