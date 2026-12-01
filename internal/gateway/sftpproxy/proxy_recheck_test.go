package sftpproxy

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
)

// countReqs counts the target's requests of type typ (fakeTarget's "<typ>").
func countReqs(f *fakeTarget, typ string) int {
	return len(slices.DeleteFunc(f.requests(), func(r string) bool { return r != typ }))
}

// TestProxyRecheckRevokesHandle: a deny rule published while a write handle
// is open refuses the next WRITE with the rule's message and logs the open
// as deny (Ruling F2); the handle stays refused (WRITE, FSETSTAT) without a
// new decision, its CLOSE still reaches the target, and the close line
// carries the revocation as its error.
func TestProxyRecheckRevokesHandle(t *testing.T) {
	target, f := startFake(t, 3, fakeFS)
	g := &fakeGuard{version: "v1"}
	s := run(t, g, target, "/home/u")
	s.open(t)
	h, err := s.c.Open("f", sftptest.FlagWrite|sftptest.FlagCreat|sftptest.FlagTrunc)
	require.NoError(t, err)
	require.NoError(t, s.c.WriteAt(h, 0, []byte("a")))
	open := g.checked()[0]

	g.publish("v2", denyIf(func(op Op) bool { return op.Name == "open" }, "uploads closed"))
	denied := &sftptest.StatusError{Code: fxPermissionDenied, Msg: "uploads closed"}
	require.Equal(t, denied, s.c.WriteAt(h, 1, []byte("b")))
	ops := g.checked()
	require.Len(t, ops, 2, "one recheck of the open")
	require.True(t, ops[1].Recheck, "the recheck asks no approval")
	ops[1].Recheck = false
	require.Equal(t, open, ops[1], "the open is decided again as it was")
	require.Equal(t, 1, g.lines("open /home/u/f [write] deny bytes=0 sha= err=uploads closed"), "%q", g.logged())

	require.Equal(t, denied, s.c.WriteAt(h, 1, []byte("b")))
	require.Equal(t, denied, s.c.Chmod(h, 0o600))
	require.Len(t, g.checked(), 2, "a revoked handle needs no decision")
	require.NoError(t, s.c.Close(h))
	require.NoError(t, s.end(t))
	require.Equal(t, 1, g.lines("open /home/u/f [write] allow bytes=1 sha= err=uploads closed"),
		"the close line of a revoked handle does not carry its revocation: %q", g.logged())
	require.Equal(t, 1, countReqs(f, "6"), "a refused WRITE reached the target")
	require.Equal(t, 1, countReqs(f, "4"), "the CLOSE did not reach the target")
}

// TestProxyRecheckOncePerVersion: an unchanged snapshot costs a handle
// request no decision; a new one costs one per handle. A recheck an
// approval would lift passes, as the sweeper lets a running exec go on.
func TestProxyRecheckOncePerVersion(t *testing.T) {
	target, f := startFake(t, 3, fakeFS)
	g := &fakeGuard{version: "v1"}
	s := run(t, g, target, "/home/u")
	s.open(t)
	h, err := s.c.Open("f", sftptest.FlagWrite|sftptest.FlagCreat|sftptest.FlagTrunc)
	require.NoError(t, err)
	for i := range 3 {
		require.NoError(t, s.c.WriteAt(h, uint64(i), []byte("a")))
	}
	_, _ = s.c.ReadAt(h, 0, 1)
	require.Len(t, g.checked(), 1, "a request on a handle of an unchanged snapshot was decided")

	g.publish("v2", func(context.Context, Op) (dbproxy.Verdict, error) {
		return dbproxy.Verdict{Obligations: []string{"approval"}, Message: "ask"}, nil
	})
	for i := range 3 {
		require.NoError(t, s.c.WriteAt(h, uint64(3+i), []byte("a")))
	}
	require.Len(t, g.checked(), 2, "one recheck per snapshot change")
	require.NoError(t, s.c.Close(h))
	require.NoError(t, s.end(t))
	require.Equal(t, 6, countReqs(f, "6"))
}
