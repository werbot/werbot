package gateway

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (c *leftConn) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *leftConn) Done() <-chan struct{}       { return nil }
func (c *leftConn) Err() error                  { return nil }

// Sessions that are refused end no wait for calls left behind, also when one always
// begins before the other is refused.
func TestLeftWaitRefusedSessions(t *testing.T) {
	const open, every = 3 * time.Second, 2 * time.Second // of a session: how long until it is refused, how often one begins
	for name, tc := range map[string]struct {
		taken, revoked bool
		wait           time.Duration
	}{
		"a limit":                {wait: waitLimit},
		"access taken":           {taken: true, wait: waitGrace},
		"a limit, access denied": {revoked: true, wait: leftAccessCheck},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newLeftConn(0)
				_, older := c.start()
				_, end := c.start()
				older(true, tc.taken)
				end(false, false)
				c.revoked.Store(tc.revoked)
				start := time.Now()
				for c.conn.Load() == 0 && time.Since(start) < 2*waitLimit {
					decided := c.idle.begin()
					time.AfterFunc(open, func() { decided(false) })
					time.Sleep(every)
					synctest.Wait()
				}
				assert.GreaterOrEqual(t, time.Since(start), tc.wait)
				assert.LessOrEqual(t, time.Since(start), tc.wait+open+every)
				time.Sleep(open)
				assert.Equal(t, int32(1), c.conn.Load())
			})
		})
	}
}

// A session that waits for an approval is not cut when the wait for calls left behind
// is over. Once approved it goes on, once denied the connection closes.
func TestLeftWaitForApproval(t *testing.T) {
	for _, decision := range []string{"approved", "denied"} {
		t.Run(decision, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e, a := newApprovalEnv(t, "")
				c := newLeftConn(0)
				_, end := c.start()
				end(true, false)
				time.Sleep(waitLimit - time.Minute)
				opened := make(chan error, 1)
				go func() {
					s, _, err := (&sshHandler{p: e.p}).open(c, newSSHClient(), e.cmdReq("x", KindExec, "mkdir x"))
					if err == nil {
						defer e.p.abort(s)
					}
					opened <- err
				}()
				time.Sleep(3 * time.Minute)
				synctest.Wait()
				require.Equal(t, 1, a.waiting())
				require.Zero(t, c.conn.Load(), "cut while it waits")
				a.decide(decision)
				err := <-opened
				if decision == "approved" {
					require.NoError(t, err)
					c.requireStays(t)
					return
				}
				require.Error(t, err)
				c.requireClosesIn(t, 0, limitReason)
			})
		})
	}
}

// Without access, commands that are refused one after the other do not hold the
// connection.
func TestRefusedCommandsEndNoWait(t *testing.T) {
	e := leftSSH(t, Config{})
	c, _ := e.deafClient(t)
	last := e.opened(t, func() { startCommand(t, c, false, "wait") })
	unanswered(c)
	e.leave(t, c, 1)
	e.p.active.Terminate(last, "max_duration")
	require.Eventually(t, func() bool { return e.p.active.used() == 0 }, 5*time.Second, time.Millisecond)
	e.f.setPolicy(compileTest(t, e.m, sshPolicies+`forbid (principal, action, resource);`, nil, res{"rflood", "flood", "flood"}))
	gone := make(chan struct{})
	go func() { defer close(gone); _ = c.Wait() }()
	refused := 0
	for start := time.Now(); !closed(gone) && time.Since(start) < 15*time.Second; time.Sleep(50 * time.Millisecond) {
		if s, err := c.NewSession(); err == nil {
			_ = s.Run("done")
			refused++
		}
	}
	require.True(t, closed(gone), "the connection is open")
	assert.Greater(t, refused, 10)
	assert.Contains(t, e.log.String(), stuckLine)
}

// A call left behind when the wait is over already starts no new one.
func TestLeftWaitOverStaysOver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newLeftConn(0)
		cl, end := c.start()
		end(true, false)
		time.Sleep(waitLimit - time.Second)
		decided := c.idle.begin()
		time.Sleep(time.Minute)
		c.idle.leave(cl)
		require.Zero(t, c.conn.Load())
		decided(false)
		c.requireClosesIn(t, 0, limitReason)
	})
}
