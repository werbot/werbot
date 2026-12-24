//go:build unix

package app

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestSupportSessionsEndWithOrg: a suspension and a deletion of the customer end the
// running shell of support within TerminateMax and close every way in. After the
// suspension the access goes on, after a deletion that was taken back it does not, while
// the member of the customer gets in both times.
func TestSupportSessionsEndWithOrg(t *testing.T) {
	s := startStack(t)
	org, box, svc := s.orgID(t), s.sshReady(t, "box"), s.services(t)
	p := s.supporter(t, svc, box)
	admin := principal.Principal{UserID: dbtest.User(t, s.pool, p.home, principal.RoleOwner), OrgID: p.home, InstanceAdmin: true}
	_, err := s.sys.Exec(t.Context(), "UPDATE users SET instance_admin = true WHERE id = $1", admin.UserID)
	require.NoError(t, err)
	life := orglife.NewLifecycle(s.pool, svc.Stores, svc.registries.Locks.HoldWindows, svc.Identity.RevokeOrgSessions, svc.Support, svc.Logger)
	allowed := func(who string) func() bool {
		return map[string]func() bool{
			"support": func() bool { return s.allowed(t, p.key, p.login+"+box") },
			"alice":   func() bool { return s.allowed(t, s.key, "alice+box") },
		}[who]
	}
	require.Eventually(t, allowed("support"), settle, 100*time.Millisecond)
	require.Equal(t, everyWay, p.enters(t, s), "control")

	ends := func(change func() error) {
		t.Helper()
		shell := s.shell(t, p.key, p.login+"+box")
		id, called := s.liveSession(t, "ssh", box), time.Now()
		require.NoError(t, change())
		assert.Equal(t, noWay, p.enters(t, s))
		closedWithin(t, shell, terminateWithin)
		endedAt, reason := s.sessionEndOf(t, id)
		assert.Contains(t, []string{"access_revoked", "terminated"}, reason)
		assert.Less(t, endedAt.Sub(called), terminateWithin)
		require.NoError(t, life.Resume(t.Context(), admin, org))
		require.Eventually(t, allowed("alice"), settle, 100*time.Millisecond, "active again")
	}
	ends(func() error { return life.Suspend(t.Context(), admin, org) })
	assert.Equal(t, "active", s.requestStatus(t, p))
	require.Eventually(t, allowed("support"), settle, 100*time.Millisecond, "the access goes on")
	ends(func() error { _, err := life.DeleteByAdmin(t.Context(), admin, org); return err })
	assert.Equal(t, "ended", s.requestStatus(t, p))
	assert.Equal(t, noWay, p.enters(t, s), "the restore does not bring the access back")
}
