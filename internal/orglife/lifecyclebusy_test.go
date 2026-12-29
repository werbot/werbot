package orglife

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

const (
	notChanged = "unavailable: the organization has not been changed, try again later: unavailable"
	notDeleted = "unavailable: the organization has not been deleted, try again later: unavailable"
)

// TestDeleteBusyWithSupport: the owner deletes A while somebody else stands in the queue of
// a support access to it until no time is left (57014). A stays as it was, and the same
// call gets through later.
func TestDeleteBusyWithSupport(t *testing.T) {
	r := newLifeRig(t)
	staff, request := dbtest.NewSupport(t, r.pool, r.a)
	dbtest.GrantSupport(t, r.pool, request)
	const queue = "SELECT pg_advisory_xact_lock(support_end_queue($1, $2))"
	r.support.on = func(tx pgx.Tx, call string) (err error) {
		if call == "end" {
			_, err = tx.Exec(t.Context(), queue, r.a.ID, staff)
		}
		return err
	}
	held, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer held.Rollback(t.Context()) //nolint:errcheck // a no-op after the first one
	_, err = held.Exec(t.Context(), queue, r.a.ID, staff)
	require.NoError(t, err)
	del := func() error {
		_, err := NewLifecycleHandler(r.life).DeleteOrganization(owner(t, r.a), connect.NewRequest(&werbotv1.DeleteOrganizationRequest{ConfirmName: r.a.Name}))
		return err
	}
	state, rows := r.row(t, r.a.ID), dbtest.Rows(t, r.sys, r.a.ID)
	require.EqualError(t, del(), notDeleted)
	assert.Equal(t, state, r.row(t, r.a.ID))
	assert.Equal(t, rows, dbtest.Rows(t, r.sys, r.a.ID))

	require.NoError(t, held.Rollback(t.Context()))
	require.NoError(t, del(), "control: the same call later")
}

// TestLifecycleBusy: others hold the organization until the database gives up the wait
// (55P03). Every change of the state says that it has not been made, and is not.
func TestLifecycleBusy(t *testing.T) {
	r := newLifeRig(t)
	cfg := r.pool.Config()
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "100ms"
	short, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(short.Close)
	r.life.pool = short
	h := NewLifecycleHandler(r.life)
	for name, c := range map[string]struct {
		state, refused string
		do             func() error
	}{
		"delete": {"active", notDeleted, func() error {
			_, err := h.DeleteOrganization(owner(t, r.a), connect.NewRequest(&werbotv1.DeleteOrganizationRequest{ConfirmName: r.a.Name}))
			return err
		}},
		"restore": {"pending_deletion", notChanged, func() error {
			_, err := h.RestoreOrganization(owner(t, r.a), connect.NewRequest(&werbotv1.RestoreOrganizationRequest{}))
			return err
		}},
		"delete by the admin": {"active", notDeleted, func() error {
			_, err := r.life.DeleteByAdmin(t.Context(), r.admin, r.a.ID)
			return apperr.ToConnect(err)
		}},
		"suspend": {"active", notChanged, func() error { return apperr.ToConnect(r.life.Suspend(t.Context(), r.admin, r.a.ID)) }},
		"block":   {"active", notChanged, func() error { return apperr.ToConnect(r.life.Block(t.Context(), r.admin, r.a.ID)) }},
		"resume":  {"suspended", notChanged, func() error { return apperr.ToConnect(r.life.Resume(t.Context(), r.admin, r.a.ID)) }},
	} {
		r.exec(t, `UPDATE organization SET state = $2, deleted_by = $3, purge_after = CASE WHEN $2 = 'pending_deletion' THEN now() END WHERE id = $1`,
			r.a.ID, c.state, r.a.Owner)
		held, err := r.sys.Begin(t.Context())
		require.NoError(t, err)
		_, err = lockOrg(t.Context(), held, r.a.ID)
		require.NoError(t, err)
		state, rows := r.row(t, r.a.ID), dbtest.Rows(t, r.sys, r.a.ID)
		logged := len(r.log.String())
		assert.EqualError(t, c.do(), c.refused, name)
		assert.Regexp(t, `^\S+ level=WARN msg="database busy: .*SQLSTATE 55P03.*\n$`, r.log.String()[logged:], "%s: one line with the cause", name)
		assert.Equal(t, state, r.row(t, r.a.ID), name)
		assert.Equal(t, rows, dbtest.Rows(t, r.sys, r.a.ID), name)
		require.NoError(t, held.Rollback(t.Context()))
		assert.NoError(t, c.do(), "control: %s", name)
	}
}
