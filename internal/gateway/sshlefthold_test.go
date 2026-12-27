package gateway

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startHeld starts a session with a channel its client will not answer for; end ends it with cause.
func (c *leftConn) startHeld() (cl *sshClient, end func(cause error)) {
	cl, over := c.start()
	c.idle.hold(cl)
	return cl, func(cause error) {
		cl.cause = func() error { return cause }
		over(false, false)
	}
}

// pagerAndTerminated ends a session that leaves a call to a pager, then others and at last one
// that an administrator terminates, whose client answers a second later.
func (c *leftConn) pagerAndTerminated(others ...func()) {
	_, pager := c.start()
	last, end := c.startHeld()
	pager(true, false)
	for _, other := range others {
		other()
	}
	end(endCause("terminated"))
	time.Sleep(time.Second)
	c.idle.free(last)
}

// How long a connection without a session lives when a session that is over left only a
// channel behind, no call: as long as its access and the idle limit allow.
func TestLeftChannelWait(t *testing.T) {
	for name, f := range map[string]func(t *testing.T, c *leftConn){
		"a limit": func(t *testing.T, c *leftConn) {
			_, end := c.startHeld()
			end(causeMax)
			c.requireStays(t)
		},
		"access taken": func(t *testing.T, c *leftConn) {
			_, end := c.startHeld()
			end(causeRevoked)
			c.requireClosesIn(t, waitGrace, limitReason)
		},
		"access taken, then the answer": func(t *testing.T, c *leftConn) {
			cl, end := c.startHeld()
			end(causeRevoked)
			time.Sleep(waitGrace - time.Second)
			c.idle.free(cl)
			c.requireStays(t)
		},
		"the access goes": func(t *testing.T, c *leftConn) {
			_, end := c.startHeld()
			end(causeMax)
			time.Sleep(time.Hour + time.Second)
			c.revoked.Store(true)
			c.requireClosesIn(t, leftAccessCheck-time.Second, lostReason)
		},
		"the access goes after a new session": func(t *testing.T, c *leftConn) {
			_, end := c.startHeld()
			end(causeMax)
			_, next := c.start()
			c.revoked.Store(true)
			time.Sleep(time.Hour)
			require.Zero(t, c.conn.Load(), "under a session")
			next(false, false)
			c.requireClosesIn(t, leftAccessCheck, lostReason)
		},
		"a call too, and its answer": func(t *testing.T, c *leftConn) {
			cl, end := c.startHeld()
			cl.giveUp(false)
			c.idle.leave(cl)
			end(causeMax)
			time.Sleep(waitLimit - time.Second)
			c.idle.returned(cl)
			time.Sleep(time.Hour + time.Second)
			require.Zero(t, c.conn.Load())
			c.revoked.Store(true)
			c.requireClosesIn(t, leftAccessCheck-time.Second, lostReason)
		},
		"a pager, and a terminated session that answers": func(t *testing.T, c *leftConn) {
			c.pagerAndTerminated()
			c.requireClosesIn(t, waitLimit, limitReason)
		},
		"a pager, a terminated session that answers, then a revoke": func(t *testing.T, c *leftConn) {
			c.pagerAndTerminated()
			time.Sleep(time.Minute + time.Second)
			c.revoked.Store(true)
			c.requireClosesIn(t, leftAccessCheck-time.Second, lostReason)
		},
		"a pager, and one of two terminated sessions answers": func(t *testing.T, c *leftConn) {
			_, older := c.startHeld()
			c.pagerAndTerminated(func() { older(endCause("terminated")) })
			c.requireClosesIn(t, waitGrace-time.Second, limitReason)
		},
		"a pager, and a session a limit ended answers": func(t *testing.T, c *leftConn) {
			_, pager := c.start()
			last, end := c.startHeld()
			pager(true, false)
			end(causeMax)
			time.Sleep(time.Minute)
			c.idle.free(last)
			c.requireClosesIn(t, waitLimit-time.Minute, limitReason)
		},
		"a pager, and the call of a terminated session returns": func(t *testing.T, c *leftConn) {
			terminated, older := c.start()
			_, pager := c.start()
			_, end := c.start()
			older(true, true)
			pager(true, false)
			end(false, false)
			time.Sleep(time.Second)
			c.idle.returned(terminated)
			c.requireClosesIn(t, waitLimit, limitReason)
		},
		"no session ran": func(t *testing.T, c *leftConn) {
			c.idle.hold(newSSHClient())
			c.revoked.Store(true)
			c.requireStays(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { f(t, newLeftConn(0)) })
		})
	}
}

// A channel left behind does not keep the connection from its idle limit.
func TestLeftChannelIdleLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newLeftConn(waitGrace)
		_, end := c.startHeld()
		end(causeMax)
		time.Sleep(waitGrace - time.Millisecond)
		synctest.Wait()
		assert.Zero(t, c.conn.Load())
		time.Sleep(time.Millisecond)
		synctest.Wait()
		assert.Equal(t, int32(1), c.conn.Load())
	})
}

// The watch of a session may give its client up while the session is counted out (-race).
func TestEndWhileGivingUp(t *testing.T) {
	synctest.Test(t, func(*testing.T) {
		c := newLeftConn(0)
		cl, end := c.startHeld()
		go cl.giveUp(true)
		end(causeMax)
		synctest.Wait()
		c.idle.stop()
	})
}
