package werbottest

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/system"
	"github.com/werbot/werbot/sdk/recordings"
)

// NewFullTenant inserts a Tenant with a row in every table of the core that names
// an organization into the database of pool (DB).
func NewFullTenant(t testing.TB, pool *pgxpool.Pool, name string) Tenant {
	t.Helper()
	return dbtest.NewFullTenant(t, pool, name)
}

// LegalHold is what the core itself finds in the database of pool about a legal hold of
// the organization org, without asking the module that keeps the holds.
func LegalHold(t testing.TB, pool *pgxpool.Pool, org uuid.UUID) (held bool, err error) {
	t.Helper()
	err = System(context.Background(), pool, func(tx pgx.Tx) (err error) {
		held, err = orglife.HeldByModule(context.Background(), tx, org)
		return err
	})
	return held, err
}

// LegalHoldWindows is LegalHold for the time ranges of the holds of every organization,
// by which the core keeps events and recordings.
func LegalHoldWindows(t testing.TB, pool *pgxpool.Pool) (windows []recordings.Window, err error) {
	t.Helper()
	err = System(context.Background(), pool, func(tx pgx.Tx) (err error) {
		windows, err = orglife.HoldWindows(context.Background(), tx)
		return err
	})
	return windows, err
}

// PasswordChanges is what the core itself finds in the database of pool about resources
// that can get a new password once a held installation is confirmed.
func PasswordChanges(t testing.TB, pool *pgxpool.Pool) int64 {
	t.Helper()
	a, err := system.Installation{Pool: pool}.Awaiting(context.Background())
	require.NoError(t, err)
	return a.Passwords
}

// LockLegalHolds runs fn as the retention of the core drops events: with the holds,
// which fn gets, read and locked, so that nobody can set or change one before fn is over. While
// somebody does that already it is an error and fn does not run.
func LockLegalHolds(t testing.TB, pool *pgxpool.Pool, fn func([]recordings.Window)) error {
	t.Helper()
	return System(context.Background(), pool, func(tx pgx.Tx) error {
		windows, err := orglife.LockHoldWindows(context.Background(), tx)
		if err == nil {
			fn(windows)
		}
		return err
	})
}

// PurgeTables deletes the rows of the organization org as its purge does, those of
// modules too. What may refuse while the organization is there is left, with
// what it hangs on: it goes with the row of the organization.
func PurgeTables(t testing.TB, pool *pgxpool.Pool, org uuid.UUID) {
	t.Helper()
	_, err := orglife.PurgeTables(context.Background(), pool, org)
	require.NoError(t, err)
}

// KeysWithoutOrg lists, as "table.columns -> table", the foreign keys between two tables
// with an org_id, those of modules too, that do not have org_id on both sides at the
// same position.
func KeysWithoutOrg(t testing.TB, tx pgx.Tx) []string {
	t.Helper()
	return dbtest.KeysWithoutOrg(t, tx)
}
