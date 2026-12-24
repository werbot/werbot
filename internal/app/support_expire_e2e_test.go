//go:build unix

package app

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
)

// TestE2ESupportExpire: an access that a binding made useful ends by its time, on two
// replicas. While support.expire stands still the gateway ends the session, whose time it
// knows since the start, and nothing lets sam in, though the request still says active;
// when the job runs again, and both replicas look for ended accesses at the same time, the
// request closes with one event. When an access gets shorter during the session, which the
// gateway does not know, the job closes the request. The session ends in time, by the job or
// by the new policy, whichever comes first.
func TestE2ESupportExpire(t *testing.T) {
	s := startSupportE2E(t)
	untouched := s.untouched(t, s.home, s.other.ID)
	s.st.replicaWith(t, nil)
	first, second := s.st.services(t), s.st.services(t)
	ended := func(p supportPerson) {
		t.Helper()
		require.Eventually(t, func() bool { return s.status(t, p.request) == "ended" }, 10*time.Second, 20*time.Millisecond)
		got := s.journal(t, &s.customer.ID, p.request)
		assert.Equal(t, 1, got["support_access.end"], "%v", got)
		lines, _ := s.banner(t, s.owner)
		assert.Empty(t, lines)
	}
	closed := func(p supportPerson) {
		t.Helper()
		s.refused(t, p.hc, whoAmI, "{}", "unauthenticated")
		assert.False(t, s.st.allowed(t, s.key, s.login+"+box"), "the SSH key")
		back, _ := s.enter(t, s.home)
		assert.Nil(t, back, "a switch")
	}

	t.Run("the job stands still", func(t *testing.T) {
		p := s.granted(t)
		require.NoError(t, first.Jobs.QueuePause(t.Context(), jobs.QueueDefault, nil))
		end := s.shorten(t, p.request, 4*time.Second)
		shell := s.ssh(t, s.st.gwSSH)
		live := s.st.liveSession(t, "ssh", s.box)
		closedWithin(t, shell.sess.Wait, time.Until(end)+terminateWithin)
		assert.Contains(t, shell.out.String(), "support access ended")
		at, reason := s.st.sessionEndOf(t, live)
		assert.Equal(t, "support_access", reason)
		assert.WithinDuration(t, end, at, terminateWithin)
		t.Logf("the session ended %v after the access", at.Sub(end).Round(time.Millisecond))
		time.Sleep(time.Until(end)) // the gateway may be a little early
		expireNow(t, first)
		closed(p)
		assert.Equal(t, "active", s.status(t, p.request), "the job waits")
		require.NoError(t, first.Jobs.QueueResume(t.Context(), jobs.QueueDefault, nil))
		done := make(chan error, 2)
		for _, svc := range []*services{first, second} {
			go func() { done <- svc.Support.Expire(t.Context()) }()
		}
		require.NoError(t, <-done)
		require.NoError(t, <-done)
		ended(p)
	})
	t.Run("the job runs", func(t *testing.T) {
		p := s.granted(t)
		shell := s.ssh(t, s.st.gwSSH)
		live := s.st.liveSession(t, "ssh", s.box)
		end := s.shorten(t, p.request, 0)
		expireNow(t, first)
		closedWithin(t, shell.sess.Wait, 2*terminateWithin) // the job, then the terminate
		at, reason := s.st.sessionEndOf(t, live)
		assert.Contains(t, []string{"terminated", "access_revoked"}, reason)
		t.Logf("the session ended %v after the access, %s", at.Sub(end).Round(time.Millisecond), reason)
		closed(p)
		ended(p)
	})
	untouched()
}
