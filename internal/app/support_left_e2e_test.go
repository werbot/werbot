//go:build unix

package app

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// mutedConn is the transport of a client that, once muted, takes what comes and answers
// nothing. Its read ends with the connection.
type mutedConn struct {
	net.Conn
	muted atomic.Bool
}

func (c *mutedConn) Read(p []byte) (int, error) {
	for {
		n, err := c.Conn.Read(p)
		if err != nil || !c.muted.Load() {
			return n, err
		}
	}
}

// TestSupportEndClosesLeftConnection: a session of support that is over by a limit left
// a connection whose client does not answer. The gateway waits minutes for such a client,
// but no longer than the access: its end by time, which no snapshot tells in time, and a
// revoke close the connection within one check.
func TestSupportEndClosesLeftConnection(t *testing.T) {
	const check = 5 * time.Second // of the access while a connection waits
	s := startStack(t, sshtest.Shell(t.TempDir()))
	logs := s.gatewayOf(t, gateway.Config{MaxSessions: 1, MaxDuration: 5 * time.Second})
	s.sshReady(t, "srv")
	for name, endOf := range map[string]func(p supportPerson, timed time.Time) time.Time{
		"time":   func(_ supportPerson, timed time.Time) time.Time { return timed },
		"revoke": func(p supportPerson, _ time.Time) time.Time { s.revoke(t, p); return time.Now() },
	} {
		t.Run(name, func(t *testing.T) {
			p := s.support(t)
			login, key := s.sshKeyOf(t, p)
			box := s.unreadBox(t, p, login, key)
			var timed time.Time
			if name == "time" {
				timed = time.Now().Add(30 * time.Second)
				s.endsIn(t, p, time.Until(timed))
			}
			nc := &mutedConn{Conn: s.dialGateway(t)}
			s.startUnread(t, box, nc, 4<<20, login, key) // a write waits for the client
			nc.muted.Store(true)
			gone := make(chan struct{})
			go func() { defer close(gone); _ = box.client.Wait() }()
			require.Eventually(t, func() bool { return s.allowed(t, s.key, "alice+srv") }, 25*time.Second, 100*time.Millisecond, "the session is over")
			_, reason := sessionEnd(t, s.pool, p.user, box.id)
			require.Equal(t, "max_duration", reason)

			end := endOf(p, timed)
			select {
			case <-gone:
				t.Fatal("the connection closed before the access ended")
			case <-time.After(time.Until(end)):
			}
			select {
			case <-gone:
			case <-time.After(check + terminateWithin):
				t.Fatal("the connection is open after the access")
			}
			assert.Contains(t, logs.String(), "the access is gone and a call waits for the client")
		})
	}
}
