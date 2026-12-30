package gateway_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// gotConn counts the bytes that arrive at a target.
type gotConn struct {
	net.Conn
	got atomic.Int64
}

func (c *gotConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.got.Add(int64(n))
	return n, err
}

// lastInput is a session of ssh whose client has sent all of its input, and whose
// target has ended its output and still holds part of that input.
type lastInput struct {
	*gateway.EndGateway
	conn *gotConn
	done <-chan error
	// take lets the program at the target take n bytes of input. After over bytes the
	// window has room for the rest, and both directions end.
	take chan int64
}

// window is that of the channel at the target. The input of the client is one write
// more, so the client is done with it at once and the gateway is not.
const window, over = 2 << 20, 16 << 10

func newLastInput(t *testing.T, before func(t *testing.T, g *gateway.EndGateway)) *lastInput {
	near, far := net.Pipe()
	l := &lastInput{conn: &gotConn{Conn: far}, take: make(chan int64)}
	l.EndGateway = gateway.NewEndGateway(t, true, func(context.Context, string, string) (net.Conn, error) {
		go sshtest.ServeStream(t, l.conn, func(ch gossh.Channel) {
			_ = ch.CloseWrite()
			for n := range l.take {
				_, _ = io.CopyN(io.Discard, ch, n)
			}
			_, _ = io.Copy(io.Discard, ch) // what an SSH server may still hand on
			_ = ch.Close()
		})
		return near, nil
	})
	if before != nil {
		before(t, l.EndGateway)
	}
	l.done = l.Run(t.Context(), t, realConnectors["ssh"], func(s *gateway.Session) {
		s.Kind, s.Stream = gateway.KindStream, endedClient{io.LimitReader(connectortest.Endless{}, window+over)}
		sshSession(nil)(s, "10.0.0.5", 22)
		s.Target = "10.0.0.5:80"
	})
	synctest.Wait() // the window is full
	return l
}

// endedClient has sent all of its input and is there.
type endedClient struct{ io.Reader }

func (endedClient) Write(p []byte) (int, error) { return len(p), nil }
func (endedClient) Close() error                { return nil }

// TestLastInputEndsWithTheAccess: both directions of a stream have ended, and the target
// still takes the last input. Whatever ends the access closes the connection at once, also
// while the gateway drains, and not one byte arrives after that.
func TestLastInputEndsWithTheAccess(t *testing.T) {
	for _, cause := range gateway.EndCauses() {
		for _, drains := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/gateway drains %t", cause.Name, drains), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { lastInputEnds(t, cause, drains) })
			})
		}
	}
}

func lastInputEnds(t *testing.T, cause gateway.EndCause, drains bool) {
	const waits = 30 * time.Second // of the minute that the target has
	l := newLastInput(t, cause.Before)
	defer close(l.take)
	if cause.After > 0 { // the end is on its way before the wait begins
		if cause.Now != nil {
			cause.Now(t, l.EndGateway)
		}
		time.Sleep(cause.After - waits)
	}
	full := l.conn.got.Load()
	l.take <- over
	synctest.Wait()
	require.Greater(t, l.conn.got.Load(), full, "positive control: input arrives")
	drained := make(chan struct{})
	if drains {
		go func() { defer close(drained); l.Drain(time.Hour) }()
	}
	time.Sleep(waits / 2)
	synctest.Wait()
	require.Empty(t, l.done, "positive control: the session waits for the target")
	at := l.conn.got.Load()

	if cause.After > 0 {
		time.Sleep(waits / 2)
	} else {
		cause.Now(t, l.EndGateway)
	}
	synctest.Wait()
	require.Len(t, l.done, 1, "the session goes on after its end")
	require.NoError(t, <-l.done)
	if drains {
		<-drained
	}
	_, err := l.conn.Write([]byte("x"))
	require.ErrorIs(t, err, io.ErrClosedPipe, "the connection to the target is open")
	l.take <- window
	time.Sleep(2 * time.Minute)
	synctest.Wait()
	assert.Equal(t, at, l.conn.got.Load(), "input after the end")
	assert.Equal(t, []string{cause.Reason}, l.Ended())
	assert.Zero(t, l.Places(), "places taken")
}

// TestLastInputNotTaken: a target that takes nothing holds its session for a minute. Then
// the session ends as an error, the log says what is left, and its place is free.
func TestLastInputNotTaken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLastInput(t, nil)
		defer close(l.take)
		l.take <- over
		synctest.Wait()
		time.Sleep(time.Minute - time.Millisecond)
		synctest.Wait()
		require.Empty(t, l.done, "positive control: the session waits for the target")
		require.Equal(t, 1, l.Places())
		at := l.conn.got.Load()
		time.Sleep(time.Millisecond)
		synctest.Wait()
		require.Len(t, l.done, 1, "the session goes on after a minute")
		require.Error(t, <-l.done)
		assert.Equal(t, []string{"error"}, l.Ended())
		assert.Zero(t, l.Places(), "places taken")
		assert.Equal(t, at, l.conn.got.Load(), "input after the end")

		log := strings.TrimSpace(l.Log())
		assert.Equal(t, 1, strings.Count(log, "level=WARN"), log)
		assert.Contains(t, log, "session_id=")
		assert.Contains(t, log, "resource pg (")
		assert.Contains(t, log, "2113536 bytes sent, at most 2097152 of them left")
	})
}

// TestLastInputTaken: a target that takes its input within the minute gets all of it, and
// the session ends as closed as soon as it has.
func TestLastInputTaken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLastInput(t, nil)
		l.take <- over
		synctest.Wait()
		time.Sleep(50 * time.Second)
		require.Empty(t, l.done, "positive control: the session waits for the target")
		close(l.take)
		synctest.Wait()
		require.Len(t, l.done, 1)
		require.NoError(t, <-l.done)
		assert.Equal(t, []string{"closed"}, l.Ended())
		assert.Zero(t, l.Places(), "places taken")
	})
}

// TestLastInputDoesNotHoldAStop: a gateway that stops gives a stream that waits for its
// target the time of every running session and not more.
func TestLastInputDoesNotHoldAStop(t *testing.T) {
	for _, timeout := range []time.Duration{0, 10 * time.Second} {
		t.Run(timeout.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLastInput(t, nil)
				defer close(l.take)
				l.take <- over
				synctest.Wait()
				start := time.Now()
				l.Drain(timeout)
				assert.Equal(t, timeout, time.Since(start))
				require.NoError(t, <-l.done)
				synctest.Wait() // the server gets the end
				assert.Equal(t, []string{"gateway_shutdown"}, l.Ended())
			})
		})
	}
}
