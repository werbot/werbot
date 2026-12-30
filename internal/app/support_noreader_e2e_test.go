//go:build unix

package app

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// TestSupportCommandEndsWithoutReader: a command whose output nobody reads does not hold
// the end of its session. Within terminateWithin of the end of the access, by its time or
// by a revoke, the session has ended with its event marked, and the slot of the gateway is
// free; its recording is closed.
func TestSupportCommandEndsWithoutReader(t *testing.T) {
	s := startStack(t, sshtest.Shell(t.TempDir()))
	s.secondGateway(t, 1)
	s.sshReady(t, "srv")
	t.Run("time", func(t *testing.T) {
		p := s.support(t)
		login, key := s.sshKeyOf(t, p)
		box := s.unreadBox(t, p, login, key)
		end := s.endsIn(t, p, 15*time.Second) // enough to pass on all output before
		s.startUnread(t, box, s.dialGateway(t), 2<<20, login, key)
		require.True(t, time.Now().Before(end), "the access ended before the test was ready")
		time.Sleep(time.Until(end))
		s.endedWithoutReader(t, p, box, end, "support_access")
	})
	t.Run("revoke", func(t *testing.T) {
		p := s.support(t)
		login, key := s.sshKeyOf(t, p)
		box := s.unreadBox(t, p, login, key)
		s.startUnread(t, box, s.dialGateway(t), 2<<20, login, key)
		s.revoke(t, p)
		var end time.Time
		require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT clock_timestamp()").Scan(&end))
		s.endedWithoutReader(t, p, box, end, "terminated", "access_revoked")
	})
}

// unreadBox is a resource for p only, whose command startUnread runs.
type unreadBox struct {
	sshClient
	id uuid.UUID
}

func (s *stack) unreadBox(t *testing.T, p supportPerson, login string, key gossh.Signer) *unreadBox {
	t.Helper()
	b := &unreadBox{sshClient: sshClient{name: "box-" + login, tap: connectortest.NewTap(t, s.target.Addr)}}
	b.id = s.bindSSH(t, p, b.sshClient)
	require.Eventually(t, func() bool { return s.allowed(t, key, login+"+"+b.name) }, settle, 100*time.Millisecond)
	return b
}

// startUnread runs a command on b over nc that writes size bytes, at least the window of
// its channel, which nobody reads, and then is quiet. It takes the only slot of the gateway.
func (s *stack) startUnread(t *testing.T, b *unreadBox, nc net.Conn, size int, login string, key gossh.Signer) {
	t.Helper()
	used := b.tap.State().Down
	b.connect(t, nc, login, key)
	sess, err := b.client.NewSession()
	require.NoError(t, err)
	_, err = sess.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, sess.Start(fmt.Sprintf("head -c %d /dev/zero; exec sleep 600", size)))
	require.Eventually(t, func() bool { return b.tap.State().Down-used >= 2<<20 }, wsWait, 10*time.Millisecond)
	assert.False(t, s.allowed(t, s.key, "alice+srv"), "the only slot is taken")
}

// endedWithoutReader checks the session of p on b, whose access was over at end.
func (s *stack) endedWithoutReader(t *testing.T, p supportPerson, b *unreadBox, end time.Time, reasons ...string) {
	t.Helper()
	require.Eventually(t, func() bool { return s.allowed(t, s.key, "alice+srv") }, terminateWithin, 20*time.Millisecond, "the slot is free")
	endedAt, reason := sessionEnd(t, s.pool, p.user, b.id)
	assert.Contains(t, reasons, reason)
	assert.WithinDuration(t, end, endedAt, terminateWithin)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var marked, closed bool
		require.NoError(c, s.sys.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM audit_event a
				WHERE a.action = 'session.end' AND a.data->>'session_id' = s.id::text AND a.data->>'support_request_id' = $3),
			EXISTS (SELECT 1 FROM recording r WHERE r.session_id = s.id AND r.final_hash IS NOT NULL)
			FROM session s WHERE s.user_id = $1 AND s.resource_id = $2 ORDER BY s.started_at DESC LIMIT 1`,
			p.user, b.id, p.request.String()).Scan(&marked, &closed))
		assert.True(c, marked, "session.end with the mark")
		assert.True(c, closed, "the recording is closed")
	}, 10*time.Second, 50*time.Millisecond)
}
