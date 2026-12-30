package access_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// The deletion of an account locks the user, then the memberships (identity
// ensureDeletable). A break-glass request of the user in between waits for the
// user before it stores the approval, so the deletion ends without a deadlock
// and the request then fails and leaves nothing.
func TestBreakGlassDuringAccountDeletion(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	setPolicy(t, pool, f.ApprovalPolicy(t, pool, "bg", access.ModeManual, onResource(f.ResourceID), allUsers, noOne), "break_glass = true")
	request := func() error {
		_, err := svc.CreateRequest(bg, f.Principal(f.MemberID),
			access.CreateRequestInput{ResourceID: &f.ResourceID, Reason: "incident", BreakGlass: true})
		return err
	}
	require.NoError(t, request(), "control: the member breaks the glass")

	tx, err := pool.Begin(bg)
	require.NoError(t, err)
	defer tx.Rollback(bg) //nolint:errcheck // a no-op after Commit
	_, err = tx.Exec(bg, "SELECT 1 FROM users WHERE id = $1 FOR UPDATE", f.MemberID)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- request() }()
	login := dbtest.LoginPool(t, pool) // sees the wait events of the app connections
	require.Eventually(t, func() bool {
		var waiting bool
		return login.QueryRow(bg, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting) == nil && waiting
	}, 10*time.Second, 10*time.Millisecond, "the request waits for the user")
	for _, sql := range []string{"SELECT 1 FROM membership WHERE user_id = $1 FOR UPDATE", "DELETE FROM users WHERE id = $1"} {
		_, err = tx.Exec(bg, sql, f.MemberID)
		require.NoError(t, err, "the deletion ends without a deadlock")
	}
	require.NoError(t, tx.Commit(bg))
	err = <-done
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "40P01")
	var left int
	require.NoError(t, pool.QueryRow(bg, "SELECT (SELECT count(*) FROM approval) + (SELECT count(*) FROM access_grant)").Scan(&left))
	assert.Zero(t, left)
}
