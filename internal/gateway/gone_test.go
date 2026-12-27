package gateway

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Session.Gone tells of a client that closed its channel although nobody
// reads what it sent before. The end of its input alone is no such sign: it
// goes on reading.
func TestGoneTellsOfAClosedChannel(t *testing.T) {
	const before = "sent before and not read"
	sessions := make(chan *Session, 1)
	withConnector(t, funcConn{typ: "flood", kinds: []Kind{KindStream}, serve: func(ctx context.Context, s *Session) error {
		sessions <- s
		<-ctx.Done()
		return nil
	}})
	e := serveFlood(t, Config{}, "flood", sshPolicies, time.Second)
	c, _ := e.deafClient(t)
	st, err := c.Dial("tcp", "10.0.0.5:5432")
	require.NoError(t, err)
	s := <-sessions
	_, err = io.WriteString(st, before)
	require.NoError(t, err)

	require.NoError(t, st.(interface{ CloseWrite() error }).CloseWrite())
	_, err = io.WriteString(s.Stream, "reply")
	require.NoError(t, err)
	got := make([]byte, len("reply"))
	_, err = io.ReadFull(st, got)
	require.NoError(t, err)
	require.Equal(t, "reply", string(got), "it still reads")
	require.Never(t, func() bool { return closed(s.Gone) }, 300*time.Millisecond, 20*time.Millisecond)

	require.NoError(t, st.Close())
	select {
	case <-s.Gone:
	case <-time.After(5 * time.Second):
		t.Fatal("nobody told")
	}
	b := make([]byte, len(before))
	_, err = io.ReadFull(s.Stream, b)
	require.NoError(t, err)
	require.Equal(t, before, string(b), "it was not read before")
}
