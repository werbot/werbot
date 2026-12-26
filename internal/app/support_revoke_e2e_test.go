//go:build unix

package app

import (
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/supportaccess"
)

// TestE2ESupportRevokeTerminatesSSH: an owner revokes the access at one replica while
// the gateway of the SSH session, the web terminal and the live view of support hang on
// another. All of them end within terminateWithin, the time that the product promises for
// a terminate (it is TerminateMax of the plan) and that members get too; the session of
// alice through the same gateway goes on. No way in is left at either replica.
func TestE2ESupportRevokeTerminatesSSH(t *testing.T) {
	s := startSupportE2E(t)
	untouched := s.untouched(t, s.home, s.other.ID)
	p := s.granted(t)
	b, tunnelB := s.st.replicaWith(t, nil)
	onB := s.st.gatewayVia(t, tunnelB)

	alice := consoleAs(t, s.st, onB, "alice+box", s.st.key)
	ofAlice := s.st.liveSession(t, "ssh", s.box)
	shell := s.ssh(t, onB)
	ssh := s.st.liveSession(t, "ssh", s.box)
	require.NotEqual(t, ofAlice, ssh)
	web := dialWSAs(t, b.api, p.hc, "/api/terminal?resource=box&cols=100&rows=30")
	web.send("echo hi\r")
	web.expect("echo hi")
	live := dialWSAs(t, b.api, p.hc, "/api/sessions/"+ofAlice.String()+"/live")
	live.expectText(`{"type":"resize","cols":120,"rows":40}`)
	alice.echoes("shown")
	live.expect("shown")
	sessions := map[string]uuid.UUID{"ssh": ssh, "web": s.st.liveSession(t, "web", s.box)}

	asked := time.Now()
	liveEnded := make(chan time.Duration, 1)
	go func() { <-live.closed; liveEnded <- time.Since(asked) }()
	s.ok(t, s.owner, revokeSupport, byID(p.request)) // replica A
	took := time.Since(asked)
	closedWithin(t, shell.sess.Wait, terminateWithin)
	t.Logf("the SSH client was cut %v after the call", time.Since(asked).Round(time.Millisecond))
	web.closeStatus()
	code, reason := live.closeStatus()
	assert.Equal(t, websocket.StatusCode(4003), code)
	assert.Equal(t, "support_access", reason)
	assert.Less(t, <-liveEnded, terminateWithin+time.Second, "the live view asks once a second")

	var revoked time.Time
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT created_at FROM audit_event WHERE action = 'support_access.revoke' AND target_id = $1",
		p.request.String()).Scan(&revoked))
	for front, id := range sessions {
		ended, reason := s.st.sessionEndOf(t, id)
		assert.Contains(t, []string{"terminated", "access_revoked"}, reason, front)
		assert.Less(t, ended.Sub(revoked), terminateWithin, front)
		t.Logf("%s ended %v after the revoke, %s", front, ended.Sub(revoked).Round(time.Millisecond), reason)
	}
	alice.echoes("after")
	assert.NotContains(t, live.out.String(), "after")

	if took >= time.Second { // the call waits so long for a lock, then it leaves the request to the job
		require.Eventually(t, func() bool { return s.status(t, p.request) != "active" }, supportaccess.ExpireInterval+settle, 50*time.Millisecond)
	}
	assert.Equal(t, "revoked", s.status(t, p.request))
	for _, base := range []string{s.base, b.api} {
		(&lifeServer{base: base}).refused(t, p.hc, whoAmI, "{}", "unauthenticated")
	}
	for _, addr := range []string{s.st.gwSSH, onB} {
		_, code := s.st.execKey(t, s.key, addr, s.login+"+box", "echo ok")
		assert.Equal(t, -1, code, "a new SSH connection")
	}
	untouched()
}
