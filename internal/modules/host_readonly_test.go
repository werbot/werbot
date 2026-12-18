package modules

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestHostInOrgReadOnly: Host.InOrgReadOnly runs as werbot_app in the orgID
// argument as the principal's user (none: no user), in one read-only
// transaction whose reads see one snapshot; uuid.Nil is dbx.ErrNoOrg
// without a transaction.
func TestHostInOrgReadOnly(t *testing.T) {
	pool, _ := dbtest.New(t)
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	h := dbHost(t, pool, nil)
	ctx := t.Context()
	member := principal.With(ctx, principal.Principal{UserID: a.Member, OrgID: a.ID, Role: principal.RoleMember})

	var got txState
	require.NoError(t, h.InOrgReadOnly(member, b.ID, func(tx pgx.Tx) (err error) { got, err = readTx(ctx, tx); return err }))
	assert.Equal(t, txState{"werbot_app", b.ID.String(), a.Member.String()}, got, "the orgID argument, as the principal's user")
	require.NoError(t, h.InOrgReadOnly(ctx, a.ID, func(tx pgx.Tx) (err error) { got, err = readTx(ctx, tx); return err }))
	assert.Equal(t, txState{"werbot_app", a.ID.String(), ""}, got, "without a principal: no user")

	called := false
	err := h.InOrgReadOnly(ctx, uuid.Nil, func(pgx.Tx) error { called = true; return nil })
	require.ErrorIs(t, err, dbx.ErrNoOrg)
	assert.False(t, called, "no transaction without an organization")

	const rename = "UPDATE resource SET name = $2 WHERE id = $1"
	renameTo := func(name string) func(pgx.Tx) error {
		return func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, rename, a.Resource, name)
			if err == nil && tag.RowsAffected() != 1 {
				err = errors.New("no row renamed")
			}
			return err
		}
	}
	write := renameTo("renamed")
	require.NoError(t, h.InOrg(ctx, a.ID, write), "positive control: InOrg writes the organization's resource")
	err = h.InOrgReadOnly(ctx, a.ID, write)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "25006", pgErr.Code, "a write is refused in a read-only transaction")

	nameOf := func(tx pgx.Tx) (name string, err error) {
		err = tx.QueryRow(ctx, "SELECT name FROM resource WHERE id = $1", a.Resource).Scan(&name)
		return name, err
	}
	var first, second string
	require.NoError(t, h.InOrgReadOnly(ctx, a.ID, func(tx pgx.Tx) (err error) {
		if first, err = nameOf(tx); err != nil {
			return err
		}
		if err = h.InOrg(ctx, a.ID, renameTo("after-first-read")); err != nil {
			return err
		}
		second, err = nameOf(tx)
		return err
	}))
	assert.Equal(t, "renamed", first)
	assert.Equal(t, first, second, "a row committed after the first read stays invisible to the second")
	var now string
	require.NoError(t, h.InOrg(ctx, a.ID, func(tx pgx.Tx) (err error) { now, err = nameOf(tx); return err }))
	assert.Equal(t, "after-first-read", now, "positive control: the other commit landed")
}
