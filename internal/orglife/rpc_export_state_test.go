package orglife

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestStartExportStates: an export starts in every state of the organization, and
// its event says in which. Once the purge began it is refused, and nothing is
// queued.
func TestStartExportStates(t *testing.T) {
	for state, set := range map[string]string{
		"active":           "state = 'active'",
		"suspended":        "state = 'suspended'",
		"pending_deletion": "state = 'pending_deletion', purge_after = now()",
	} {
		t.Run(state, func(t *testing.T) {
			r, h := newStartRig(t)
			r.exec(t, "UPDATE organization SET "+set+" WHERE id = $1", r.a.ID)
			x, err := start(owner(t, r.a), h)
			require.NoError(t, err)
			assert.Equal(t, `user org_export.start org_export {"organization_state": "`+state+`"}`,
				r.audited(t, ExportArgs{Org: r.a.ID, ExportID: uuid.MustParse(x.GetId())}))
			r.requireBUntouched(t)
		})
	}
}

// TestStartExportAfterPurgeStarted: a start that waits for the row of the
// organization while its purge begins is refused too.
func TestStartExportAfterPurgeStarted(t *testing.T) {
	r, h := newStartRig(t)
	r.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now() WHERE id = $1", r.a.ID)
	waited := make(chan error, 1)
	require.NoError(t, dbx.System(t.Context(), r.pool, dbx.ReasonPurge, func(tx pgx.Tx) error {
		if _, err := lockOrg(t.Context(), tx, r.a.ID); err != nil {
			return err
		}
		go func() { _, err := start(owner(t, r.a), h); waited <- err }()
		r.waitLock(t, 1)
		_, err := tx.Exec(t.Context(), "UPDATE organization SET purge_started_at = now() WHERE id = $1", r.a.ID)
		return err
	}))
	require.EqualError(t, <-waited, "failed_precondition: "+refusedPurging)
	assert.Equal(t, "0 0 0", r.started(t))
	r.exec(t, "UPDATE organization SET purge_started_at = NULL WHERE id = $1", r.a.ID)
	_, err := start(owner(t, r.a), h)
	require.NoError(t, err, "control")
}

// TestStartExportLocksAccountFirst: while the account of the caller is being deleted, a
// start waits for it without holding the organization. That deletion needs the organization
// too, when deleted_by names the account. The start is refused, when the account is gone.
func TestStartExportLocksAccountFirst(t *testing.T) {
	r, h := newStartRig(t)
	r.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now(), deleted_by = $2 WHERE id = $1", r.a.ID, r.a.Owner)
	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR UPDATE", r.a.Owner) // as DeleteUser begins
	require.NoError(t, err)
	waited := make(chan error, 1)
	go func() { _, err := start(owner(t, r.a), h); waited <- err }()
	r.waitLock(t, 1)
	_, err = tx.Exec(t.Context(), "DELETE FROM users WHERE id = $1", r.a.Owner)
	require.NoError(t, err, "the organization is free")
	require.NoError(t, tx.Commit(t.Context()))
	require.EqualError(t, <-waited, "permission_denied: permission denied")
	assert.Equal(t, "0 0 0", r.started(t))
	r.requireBUntouched(t)
}
