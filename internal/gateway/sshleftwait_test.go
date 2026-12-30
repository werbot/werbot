package gateway

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestClientCutOff(t *testing.T) {
	for cause, want := range map[error]bool{
		causeRevoked: true, causeSupport: true, causeStale: true, endCause("terminated"): true, ErrStaleHeld: true, causeRemoved: true, causeOverflow: true,
		causeIdle: false, causeMax: false, causeShutdown: false, errServed: false, io.EOF: false, nil: false,
		endCause("recording_unavailable"): false, endCause(EndReasonFilterFailed): false, endCause(endGateDenied): false,
		causeLost: false, causeInternal: false, ErrLogout: false, context.Canceled: false, endCause("a new one"): false,
	} {
		assert.Equal(t, want, clientCutOff(cause), "%v", cause)
	}
}

const (
	waitGrace = 10 * time.Second
	waitLimit = 5 * time.Minute
)

func newLeftCalls(conn io.Closer, log slog.Handler) leftCalls {
	return leftCalls{conn: conn, people: &leftByPerson{n: map[uuid.UUID]int{}}, log: slog.New(log),
		grace: waitGrace, limit: waitLimit, answer: windowAnswerGrace, by: map[*sshClient]int{}}
}

// leftConn is a connection whose sessions leave calls behind.
type leftConn struct {
	ssh.Context
	idle    *connIdle
	conn    closeCount
	log     bytes.Buffer
	revoked atomic.Bool // the policy refuses every session now
}

func newLeftConn(d time.Duration) *leftConn {
	c := &leftConn{}
	c.idle = newConnIdle(d, newLeftCalls(&c.conn, slog.NewTextHandler(&c.log, nil)))
	return c
}

func (c *leftConn) Value(any) any { return c.idle }

// start starts a session; end ends it, with a call left behind when left.
func (c *leftConn) start() (cl *sshClient, end func(left, taken bool)) {
	cl = newSSHClient()
	cl.granted = func() bool { return !c.revoked.Load() }
	c.idle.begin()(true)
	return cl, func(left, taken bool) {
		if left {
			cl.giveUp(taken)
			c.idle.leave(cl)
		}
		c.idle.end(cl)
	}
}

// requireClosesIn checks that the connection closes after d and not before.
func (c *leftConn) requireClosesIn(t *testing.T, d time.Duration, reason string) {
	t.Helper()
	if d > 0 {
		time.Sleep(d - time.Millisecond)
		synctest.Wait()
		assert.Zero(t, c.conn.Load(), "too early")
		time.Sleep(time.Millisecond)
	}
	synctest.Wait()
	assert.Equal(t, int32(1), c.conn.Load(), "open after %v", d)
	time.Sleep(2 * waitLimit)
	synctest.Wait()
	assert.Equal(t, int32(1), c.conn.Load(), "closed again")
	assert.Equal(t, 1, strings.Count(c.log.String(), stuckLine))
	assert.Contains(t, c.log.String(), reason)
}

func (c *leftConn) requireStays(t *testing.T) {
	t.Helper()
	time.Sleep(3 * waitLimit)
	synctest.Wait()
	assert.Zero(t, c.conn.Load())
	assert.Empty(t, c.log.String())
}

// How long a connection without a session waits for the calls left behind.
func TestLeftWait(t *testing.T) {
	for name, f := range map[string]func(t *testing.T, c *leftConn){
		"access taken": func(t *testing.T, c *leftConn) {
			_, end := c.start()
			end(true, true)
			c.requireClosesIn(t, 0, lostReason)
		},
		"a limit": func(t *testing.T, c *leftConn) {
			_, end := c.start()
			end(true, false)
			c.requireClosesIn(t, waitLimit, limitReason)
		},
		"access taken, another session ends by itself": func(t *testing.T, c *leftConn) {
			_, older := c.start()
			_, end := c.start()
			c.revoked.Store(true)
			older(true, true)
			time.Sleep(2 * waitLimit)
			end(false, false)
			c.requireClosesIn(t, waitGrace, limitReason)
		},
		"a limit, another session ends by itself": func(t *testing.T, c *leftConn) {
			_, older := c.start()
			_, end := c.start()
			older(true, false)
			time.Sleep(2 * waitLimit)
			end(false, false)
			c.requireClosesIn(t, waitLimit, limitReason)
		},
		"a limit, then the access of the last one": func(t *testing.T, c *leftConn) {
			_, older := c.start()
			_, end := c.start()
			older(true, false)
			end(true, true)
			c.requireClosesIn(t, 0, lostReason)
		},
		"a new session": func(t *testing.T, c *leftConn) {
			_, end := c.start()
			end(true, false)
			time.Sleep(waitLimit - time.Second)
			_, next := c.start()
			c.requireStays(t)
			next(false, false)
			c.requireClosesIn(t, waitLimit, limitReason)
		},
		"the answer": func(t *testing.T, c *leftConn) {
			cl, end := c.start()
			end(true, false)
			time.Sleep(waitLimit - time.Second)
			c.idle.returned(cl)
			c.requireStays(t)
		},
		"access taken and the answer, then a limit": func(t *testing.T, c *leftConn) {
			older, olderEnd := c.start()
			_, end := c.start()
			olderEnd(true, true)
			c.idle.returned(older)
			end(true, false)
			c.requireClosesIn(t, waitLimit, limitReason)
		},
		"access taken, the answer before the count, then a limit": func(t *testing.T, c *leftConn) {
			older, olderEnd := c.start()
			_, end := c.start()
			older.giveUp(true)
			c.idle.returned(older)
			c.idle.leave(older)
			olderEnd(false, false)
			end(true, false)
			c.requireClosesIn(t, waitLimit, limitReason)
		},
		"a limit, then access taken and the answer": func(t *testing.T, c *leftConn) {
			_, older := c.start()
			last, end := c.start()
			older(true, false)
			last.giveUp(true)
			c.idle.leave(last)
			c.idle.returned(last)
			end(false, false)
			c.requireClosesIn(t, waitLimit, limitReason)
		},
		"two calls past the bound": func(t *testing.T, c *leftConn) {
			cl, _ := c.start()
			for range maxLeftConn + 2 {
				c.idle.leave(cl)
			}
			c.requireClosesIn(t, 0, "too many calls wait")
		},
		"the access goes during the wait": func(t *testing.T, c *leftConn) {
			_, end := c.start()
			end(true, false)
			time.Sleep(time.Minute + time.Second)
			c.revoked.Store(true)
			c.requireClosesIn(t, leftAccessCheck-time.Second, lostReason)
		},
		"a call left after the session": func(t *testing.T, c *leftConn) {
			cl, end := c.start()
			cl.giveUp(false)
			end(false, false)
			time.Sleep(time.Minute)
			c.idle.leave(cl)
			c.requireClosesIn(t, waitLimit, limitReason)
		},
		"one more call left after the session": func(t *testing.T, c *leftConn) {
			cl, end := c.start()
			end(true, false)
			time.Sleep(time.Minute)
			c.idle.leave(cl)
			c.requireClosesIn(t, waitLimit-time.Minute, limitReason)
		},
		"a call left after the session, access taken": func(t *testing.T, c *leftConn) {
			cl, end := c.start()
			cl.giveUp(true)
			end(false, false)
			time.Sleep(time.Minute)
			c.idle.leave(cl)
			c.requireClosesIn(t, 0, lostReason)
		},
		"a late call of an older session gives the last one its grace": func(t *testing.T, c *leftConn) {
			_, limited := c.start()
			older, olderEnd := c.start()
			_, end := c.start()
			limited(true, false)
			older.giveUp(true)
			olderEnd(false, false)
			end(false, false)
			c.idle.leave(older)
			c.requireClosesIn(t, waitGrace, limitReason)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { f(t, newLeftConn(0)) })
		})
	}
}

// The end of the connection leaves no timer behind.
func TestLeftWaitEndsWithConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newLeftConn(waitGrace)
		_, end := c.start()
		end(true, false)
		c.idle.stop()
		assert.Nil(t, c.idle.wait)
		assert.False(t, c.idle.timer.Stop(), "the idle limit")
		cl, late := c.start()
		late(true, false) // as a session does whose connection broke
		c.idle.returned(cl)
		assert.Nil(t, c.idle.wait)
		assert.False(t, c.idle.timer.Stop(), "the idle limit")
		c.requireStays(t)
	})
}

// The idle limit of a connection counts from the end of the wait.
func TestLeftWaitBeforeIdleLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newLeftConn(waitGrace)
		cl, end := c.start()
		cl.giveUp(false)
		end(false, false)
		time.Sleep(time.Second)
		c.idle.leave(cl)
		time.Sleep(waitLimit - time.Second)
		synctest.Wait()
		assert.Zero(t, c.conn.Load())
		c.idle.returned(cl)
		time.Sleep(waitGrace - time.Second)
		synctest.Wait()
		assert.Zero(t, c.conn.Load())
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Equal(t, int32(1), c.conn.Load())
		assert.Empty(t, c.log.String())
	})
}
