package orgstate_test

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

// TestRequireActive: only an active organization passes, each other state has its
// refusal, and another organization or an unknown one is not found. The row stays
// locked until the transaction ends, so a change of the state waits for it.
func TestRequireActive(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.Org(t, pool), dbtest.Org(t, pool)
	active := func(in, org uuid.UUID) error {
		return dbx.InOrg(t.Context(), pool, in, uuid.Nil, func(tx pgx.Tx) error { return orgstate.RequireActive(t.Context(), tx, org) })
	}
	for _, tc := range []struct {
		set  string
		want error
		text string
	}{
		{"state = 'active'", nil, ""},
		{"state = 'suspended'", orgstate.ErrSuspended, "organization suspended: failed precondition"},
		{"state = 'blocked'", orgstate.ErrBlocked, "organization blocked: failed precondition"},
		{"state = 'pending_deletion', purge_after = now()", orgstate.ErrPendingDeletion, "organization pending deletion: failed precondition"},
		{"purge_started_at = now()", orgstate.ErrPurging, "organization is being purged: failed precondition"},
	} {
		_, err := sys.Exec(t.Context(), "UPDATE organization SET "+tc.set+" WHERE id = $1", a)
		require.NoError(t, err)
		err = active(a, a)
		assert.Equal(t, tc.want, err, tc.set)
		if tc.want != nil {
			assert.EqualError(t, err, tc.text)
			assert.ErrorIs(t, err, apperr.ErrFailedPrecondition)
		}
		assert.NoError(t, active(b, b), "B while A has %s", tc.set)
	}
	assert.ErrorIs(t, active(b, a), apperr.ErrNotFound, "A from B")
	assert.ErrorIs(t, active(b, uuid.New()), apperr.ErrNotFound)
	assert.Error(t, orgstate.Check("frozen", false), "an unknown state passes nobody")

	changed := make(chan error, 1)
	require.NoError(t, dbx.InOrg(t.Context(), pool, b, uuid.Nil, func(tx pgx.Tx) error {
		if err := orgstate.RequireActive(t.Context(), tx, b); err != nil {
			return err
		}
		go func() {
			_, err := sys.Exec(t.Context(), "UPDATE organization SET state = 'suspended' WHERE id = $1", b)
			changed <- err
		}()
		login := dbtest.LoginPool(t, pool)
		require.Eventually(t, func() bool {
			var n int
			err := login.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&n)
			return err == nil && n == 1
		}, 20*time.Second, 20*time.Millisecond, "the change waits")
		return orgstate.RequireActive(t.Context(), tx, b)
	}))
	require.NoError(t, <-changed)
	assert.ErrorIs(t, active(b, b), orgstate.ErrSuspended)
}

// TestRequireActiveBusy: a change that holds the organization for long answers
// Unavailable soon, so nobody keeps a connection meanwhile. The rest of the
// transaction keeps the lock_timeout it had.
func TestRequireActiveBusy(t *testing.T) {
	pool, _ := dbtest.New(t)
	a, b := dbtest.Org(t, pool), dbtest.Org(t, pool)
	for _, own := range []string{"0", "7s"} {
		require.NoError(t, dbx.InOrg(t.Context(), pool, a, uuid.Nil, func(tx pgx.Tx) error {
			var after string
			if _, err := tx.Exec(t.Context(), "SELECT set_config('lock_timeout', $1, true)", own); err != nil {
				return err
			}
			if err := orgstate.RequireActive(t.Context(), tx, a); err != nil {
				return err
			}
			err := tx.QueryRow(t.Context(), "SELECT current_setting('lock_timeout')").Scan(&after)
			assert.Equal(t, own, after)
			return err
		}))
	}

	require.NoError(t, dbx.InOrg(t.Context(), pool, a, uuid.Nil, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), "SELECT FROM organization WHERE id = $1 FOR NO KEY UPDATE", a); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		err := dbx.InOrg(ctx, pool, a, uuid.Nil, func(tx pgx.Tx) error { return orgstate.RequireActive(ctx, tx, a) })
		assert.EqualError(t, err, "organization is being changed, try again later: unavailable")
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(apperr.ToConnect(err)))
		assert.True(t, apperr.IsBusy(err), "who tries again sees that a wait was given up")
		assert.EqualError(t, apperr.Busy(err), "unavailable: organization is being changed, try again later: unavailable")
		return dbx.InOrg(ctx, pool, b, uuid.Nil, func(tx pgx.Tx) error { return orgstate.RequireActive(ctx, tx, b) })
	}))
}

// TestLockNotDeleted: an active and a suspended organization pass, a blocked one, one that is
// being deleted and an unknown one do not. Of two transactions the second one waits, also
// for one that only shares the row.
func TestLockNotDeleted(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a := dbtest.Org(t, pool)
	lock := func(org uuid.UUID, then func() error) error {
		return dbx.System(t.Context(), pool, dbx.ReasonSupport, func(tx pgx.Tx) error {
			if err := orgstate.LockNotDeleted(t.Context(), tx, org); err != nil {
				return err
			}
			return then()
		})
	}
	nothing := func() error { return nil }
	for set, want := range map[string]error{
		"state = 'active', purge_after = NULL, purge_started_at = NULL":             nil,
		"state = 'suspended', purge_after = NULL, purge_started_at = NULL":          nil,
		"state = 'blocked', purge_after = NULL, purge_started_at = NULL":            orgstate.ErrBlocked,
		"state = 'pending_deletion', purge_after = now(), purge_started_at = NULL":  orgstate.ErrPendingDeletion,
		"state = 'pending_deletion', purge_after = now(), purge_started_at = now()": orgstate.ErrPurging,
	} {
		_, err := sys.Exec(t.Context(), "UPDATE organization SET "+set+" WHERE id = $1", a)
		require.NoError(t, err)
		assert.Equal(t, want, lock(a, nothing), set)
	}
	assert.ErrorIs(t, lock(uuid.New(), nothing), apperr.ErrNotFound)

	_, err := sys.Exec(t.Context(), "UPDATE organization SET state = 'active', purge_after = NULL, purge_started_at = NULL WHERE id = $1", a)
	require.NoError(t, err)
	require.NoError(t, lock(a, func() error {
		assert.EqualError(t, lock(a, nothing), "organization is being changed, try again later: unavailable")
		err := dbx.InOrg(t.Context(), pool, a, uuid.Nil, func(tx pgx.Tx) error { return orgstate.RequireActive(t.Context(), tx, a) })
		assert.ErrorIs(t, err, apperr.ErrUnavailable)
		return nil
	}))
}
