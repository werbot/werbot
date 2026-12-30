package session

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// The deletion of an account locks the user, then the memberships (identity
// ensureDeletable). A start of the user's session in between waits for the
// user and holds nothing yet, so the deletion ends without a deadlock and the
// start then finds no member.
func TestStartDuringAccountDeletion(t *testing.T) {
	e := setup(t)
	at, err := e.svc.Now(bg)
	require.NoError(t, err)
	st := Start{OrgID: e.org, UserID: e.user, ResourceID: e.res, GatewayID: e.gw, InstanceID: e.a,
		ClientIP: netip.MustParseAddr("10.0.0.1"), AuthAt: at}
	_, err = e.svc.Start(bg, st)
	require.NoError(t, err, "control: the member starts a session")

	tx, err := e.sys.Begin(bg)
	require.NoError(t, err)
	defer tx.Rollback(bg) //nolint:errcheck // a no-op after Commit
	_, err = tx.Exec(bg, "SELECT 1 FROM users WHERE id = $1 FOR UPDATE", e.user)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { _, err := e.svc.Start(bg, st); done <- err }()
	login := dbtest.LoginPool(t, e.pool) // sees the wait events of the app connections
	require.Eventually(t, func() bool {
		var waiting bool
		return login.QueryRow(bg, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting) == nil && waiting
	}, 10*time.Second, 10*time.Millisecond, "the start waits for the user")
	for _, sql := range []string{"SELECT 1 FROM membership WHERE user_id = $1 FOR UPDATE", "DELETE FROM users WHERE id = $1"} {
		_, err = tx.Exec(bg, sql, e.user)
		require.NoError(t, err, "the deletion ends without a deadlock")
	}
	require.NoError(t, tx.Commit(bg))
	assert.ErrorIs(t, <-done, apperr.ErrNotFound)
}
