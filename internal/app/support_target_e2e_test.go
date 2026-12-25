//go:build unix

package app

import (
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		require.Eventually(t, func() bool { return k.tap.State().Used >= k.checked+len(k.chans) }, wsWait, 10*time.Millisecond, k.name)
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
	for _, k := range kinds {
		k.nothingAfter(t, r)
	}
}

// start opens the channels of k and proves that their input arrives.
func (k *kindOfAccess) start(t *testing.T, r reader) {
	t.Helper()
	require.NoError(t, k.again(k.client), k.name)
	k.checked = k.tap.State().Used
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

// nothingAfter proves that the target gets no more input after the end, also once the
// client reads again, and no new connection.
func (k *kindOfAccess) nothingAfter(t *testing.T, r reader) {
	t.Helper()
	received := k.got()
	late := func() {
		for _, ch := range k.chans {
			go func() { _, _ = ch.in.Write([]byte("after\n")) }() // fails, or waits for the client to read
		}
	}
	late()
	time.Sleep(time.Second)
	assert.Equal(t, received, k.got(), k.name)
	switch r {
	case connectionUnread:
		k.conn.mu.Unlock()
	case connectionSlow:
		k.conn.slow.Store(false) // or the answer below waits for all that is on its way
	}
	if r != connectionSlow {
		for _, ch := range k.chans {
			go func() { _, _ = io.Copy(io.Discard, ch.out) }()
		}
	}
	late()
	refused := make(chan error, 1)
	go func() { refused <- k.again(k.client) }()
	select {
	case err := <-refused:
		t.Logf("%s: one more: %v", k.name, err)
		assert.Error(t, err, "%s: one more opened after the end", k.name)
	case <-time.After(wsWait):
		t.Errorf("%s: no answer to one more", k.name)
	}
	time.Sleep(200 * time.Millisecond)
	state := k.tap.State()
	t.Logf("%s: %+v", k.name, state)
	assert.Equal(t, k.before, state.Used, "%s: a new connection to the target", k.name)
	assert.Zero(t, state.Open, k.name)
	assert.Equal(t, received, k.got(), k.name)
	assert.NotContains(t, k.got(), "after", k.name)
}
