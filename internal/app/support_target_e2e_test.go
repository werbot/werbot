//go:build unix

package app

import (
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// TestTargetConnectionEndsWithTheAccess: the connection to the target has the life of the
// session, here over real SSH and with a support access that ends by its time or by a
// revoke, for each way to read. Nothing new opens on the same SSH connection.
func TestTargetConnectionEndsWithTheAccess(t *testing.T) {
	for how, revoke := range map[string]bool{"by time": false, "by revoke": true} {
		for _, r := range []reader{channelUnread, connectionUnread, connectionSlow} {
			t.Run(how+", "+string(r), func(t *testing.T) { targetConnectionEnds(t, revoke, r) })
		}
	}
}

// reader is how a client reads.
type reader string

const (
	channelUnread    reader = "channel not read"
	connectionUnread reader = "connection not read"
	connectionSlow   reader = "connection slow"
)

func targetConnectionEnds(t *testing.T, revoke bool, r reader) {
	sshtest.SFTPServer(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	s := startStack(t, sshtest.Shell(home), sshtest.SFTP(home))
	logs := s.gatewayOf(t, gateway.Config{MaxSessions: 100})
	p := s.support(t)
	login, key := s.sshKeyOf(t, p)
	kinds := s.kindsOfAccess(t, home)
	for _, k := range kinds {
		s.bindKind(t, p, k)
	}
	s.addResource(t, "srv", "ssh")
	require.Eventually(t, func() bool { return s.allowed(t, s.key, "alice+srv") }, settle, 100*time.Millisecond) // the bindings are there too

	const lasts = 35 * time.Second
	ends := time.Now().Add(lasts)
	if !revoke {
		s.endsIn(t, p, lasts)
	}
	for _, k := range kinds {
		k.conn = &pausedConn{Conn: s.dialGateway(t)}
		k.connect(t, k.conn, login, key)
		k.start(t, r)
	}
	for _, k := range kinds {
		k.transfer(t, r)
	}
	for _, k := range kinds {
		stalled(t, k.tap, r == connectionSlow, k.name)
		require.Positive(t, k.tap.State().Open, k.name)
		k.before = k.tap.State().Used
	}
	if revoke {
		s.revoke(t, p)
		ends = time.Now()
	} else {
		require.True(t, time.Now().Before(ends), "the access ended before the test was ready")
		time.Sleep(time.Until(ends))
	}

	for _, k := range kinds {
		if assert.Eventually(t, func() bool { return k.tap.State().Open == 0 }, 10*time.Second, 5*time.Millisecond,
			"%s: the connection to the target is open", k.name) {
			after := k.tap.State().ClosedAt.Sub(ends)
			t.Logf("%s: closed after %v", k.name, after.Round(time.Millisecond))
			assert.Less(t, after, terminateWithin, k.name)
		}
	}
	s.nothingAfter(t, logs, kinds, r)
}

// start opens the channels of k and proves that their input arrives.
func (k *kindOfAccess) start(t *testing.T, r reader) {
	t.Helper()
	require.NoError(t, k.again(k.client), k.name)
	// together more than the buffers of the connection take
	for range map[reader]int{channelUnread: 1, connectionUnread: 4, connectionSlow: 6}[r] {
		ch := k.open(t, k.client)
		k.chans = append(k.chans, ch)
		_, err := ch.in.Write([]byte("before\n"))
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { return strings.Contains(k.got(), "before\n") }, wsWait, 10*time.Millisecond, k.name)
}

// transfer makes the target send without end to a client that reads as r.
func (k *kindOfAccess) transfer(t *testing.T, r reader) {
	t.Helper()
	switch r {
	case connectionUnread:
		k.conn.mu.Lock()
	case connectionSlow:
		k.conn.slow.Store(true)
	}
	for _, ch := range k.chans {
		_, err := ch.in.Write([]byte("go\n"))
		require.NoError(t, err)
		if r == connectionSlow {
			go func() { _, _ = io.Copy(io.Discard, ch.out) }()
		}
	}
}

// resent is how long the clients that read again wait for their answers, all together. The
// answer can be behind a segment that the kernel of the client had no memory for: it comes
// again by a timer of the kernel that doubles while nobody reads, so at the latest after
// about as long as the client did not read, here the 35 s of an access and some more.
const resent = 50 * time.Second

// nothingAfter proves that the targets get no more input after the end, also once the
// clients read again, all at the same moment, and no new connection.
func (s *stack) nothingAfter(t *testing.T, logs *syncBuffer, kinds []*kindOfAccess, r reader) {
	t.Helper()
	for _, k := range kinds {
		k.received = k.got()
		k.late()
	}
	time.Sleep(time.Second)
	for _, k := range kinds {
		assert.Equal(t, k.received, k.got(), k.name)
	}
	for _, k := range kinds {
		k.readAgain(r)
	}
	limit := time.Now().Add(resent)
	for _, k := range kinds {
		k.isRefused(t, limit, func() bool { return r == connectionUnread && !s.cutAt(t, logs, k).IsZero() })
	}
	time.Sleep(200 * time.Millisecond)
	for _, k := range kinds {
		state := k.tap.State()
		t.Logf("%s: %+v", k.name, state)
		assert.Equal(t, k.before, state.Used, "%s: a new connection to the target", k.name)
		assert.Zero(t, state.Open, k.name)
		assert.Equal(t, k.received, k.got(), k.name)
		assert.NotContains(t, k.got(), "after", k.name)
		if r == connectionUnread {
			s.gatewayInTime(t, logs, k)
		}
	}
}

// late sends input after the end.
func (k *kindOfAccess) late() {
	for _, ch := range k.chans {
		go func() { _, _ = ch.in.Write([]byte("after\n")) }() // fails, or waits for the client to read
	}
}

// answer is what a client got when it asked for one more.
type answer struct {
	err      error
	at, data time.Time // of the answer, and of the last data before it
}

// readAgain lets the client read all that waits, sends more input and asks for one more.
func (k *kindOfAccess) readAgain(r reader) {
	k.asked, k.answers = time.Now(), make(chan answer, 1)
	switch r {
	case connectionUnread:
		k.conn.mu.Unlock()
	case connectionSlow:
		k.conn.slow.Store(false) // or the answer waits for all that is on its way
	}
	if r != connectionSlow {
		for _, ch := range k.chans {
			go func() { _, _ = io.Copy(io.Discard, ch.out) }()
		}
	}
	k.late()
	go func() {
		err := k.again(k.client)
		k.answers <- answer{err, time.Now(), time.Unix(0, k.conn.data.Load())}
	}()
}

// isRefused proves that the gateway refuses one more, and soon: only what the connection
// had to deliver before the answer may take until limit. A connection that the gateway cut,
// because its client had not answered to the end of the access, gives no more answer.
func (k *kindOfAccess) isRefused(t *testing.T, limit time.Time, cut func() bool) {
	t.Helper()
	select {
	case a := <-k.answers:
		from := k.asked
		if a.data.After(from) {
			from = a.data
		}
		t.Logf("%s: one more after %v, %v behind the data: %v", k.name, a.at.Sub(k.asked).Round(time.Millisecond), a.at.Sub(from).Round(time.Millisecond), a.err)
		exit, ran := errors.AsType[*gossh.ExitError](a.err)
		open, opened := errors.AsType[*gossh.OpenChannelError](a.err)
		if a.err != nil && !ran && !opened && cut() {
			return
		}
		assert.True(t, ran && exit.ExitStatus() == 1 || opened && open.Reason == gossh.Prohibited, "%s: one more is not refused after the end: %v", k.name, a.err)
		assert.Less(t, a.at.Sub(from), wsWait, "%s: the gateway is late", k.name)
	case <-time.After(max(time.Until(limit), 100*time.Millisecond)): // an answer that is there counts
		t.Errorf("%s: no answer to one more", k.name)
	}
}
