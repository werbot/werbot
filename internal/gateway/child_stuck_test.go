package gateway

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// startedChild is a child that a stream of "flood" opened.
type startedChild struct{ parent, id uuid.UUID }

// childSSH is floodSSH whose streams flood the client from a child, and from a new
// one when that is over. With closes the end of a child closes the stream under it,
// as a connector does whose connection is the command's.
func childSSH(t *testing.T, cfg Config, grace time.Duration, closes bool) (*sshEnv, <-chan startedChild) {
	t.Helper()
	started := make(chan startedChild, 10)
	withConnector(t, funcConn{typ: "flood", kinds: []Kind{KindExec, KindStream}, serve: func(ctx context.Context, s *Session) error {
		if s.Stream == nil {
			return flood(ctx, s)
		}
		defer context.AfterFunc(ctx, func() { _ = s.Stream.Close() })()
		for ctx.Err() == nil {
			cctx, child, end, err := s.Child(ctx, ChildRequest{Kind: KindExec, Command: "run", Stdout: s.Stream})
			if err != nil {
				return err
			}
			select {
			case started <- startedChild{s.ID, child.ID}:
			default: // the client left, ctx is about to end
			}
			if closes {
				context.AfterFunc(cctx, func() { _ = s.Stream.Close() })
			}
			floodWrites(cctx, child.Exec.Stdout)
			end(nil)
			if closes {
				break
			}
		}
		return nil
	}})
	return serveFlood(t, cfg, "flood", sshPolicies, grace), started
}

// stream opens a stream of c and returns it with its first child, once the
// writes wait for the client.
func (e *sshEnv) stream(t *testing.T, c *gossh.Client, started <-chan startedChild) (net.Conn, startedChild) {
	t.Helper()
	st, err := c.Dial("tcp", "10.0.0.5:5432")
	require.NoError(t, err)
	k := nextChild(t, started)
	e.requireFull(t, k.parent)
	return st, k
}

func nextChild(t *testing.T, started <-chan startedChild) startedChild {
	t.Helper()
	select {
	case k := <-started:
		return k
	case <-time.After(10 * time.Second):
		t.Fatal("no child")
		return startedChild{}
	}
}

// A child whose access was taken ends although its client stopped, and so does its
// parent: nothing less than the end of the connection frees the write.
func TestStuckChild(t *testing.T) {
	for _, reason := range []string{"terminated", "access_revoked", "policy_stale"} {
		t.Run(reason, func(t *testing.T) {
			e, started := childSSH(t, Config{}, stuckGraceTest, true)
			c, transport := e.deafClient(t)
			_, k := e.stream(t, c, started)
			transport.deaf.Store(true)
			e.p.active.Terminate(k.id, reason)
			e.requireFreed(t, k.id, reason)
			requireEnds(t, e.f, k.parent, "closed")
			assert.Contains(t, e.log.String(), stuckLine)
			assert.Contains(t, e.log.String(), k.id.String())
		})
	}
}

// Any other end of a child costs a stopped client nothing but the command: once it
// reads on, its connection is as it was.
func TestStuckChildOtherEnds(t *testing.T) {
	for _, reason := range []string{"idle_timeout", "max_duration", "recording_unavailable"} {
		t.Run(reason, func(t *testing.T) {
			e, started := childSSH(t, Config{}, stuckGraceTest, true)
			c, transport := e.deafClient(t)
			_, k := e.stream(t, c, started)
			transport.deaf.Store(true)
			e.p.active.Terminate(k.id, reason)
			e.requireKept(t, 2)
			transport.wake()
			e.requireFreed(t, k.id, reason)
			_, code := run(t, c, false, "done")
			assert.Zero(t, code, "a new session on the same connection")
		})
	}
}

// A client that is always behind but reads loses the command that was terminated
// and nothing else: its parent goes on with the next one.
func TestSlowClientKeepsParentOfChild(t *testing.T) {
	const grace = time.Second
	e, started := childSSH(t, Config{}, grace, false)
	c, transport := e.deafClient(t)
	st, first := e.stream(t, c, started)
	transport.slow.Store(true)
	go func() { _, _ = io.Copy(io.Discard, st) }()
	e.p.active.Terminate(first.id, "terminated")
	requireEnds(t, e.f, first.id, "terminated")
	require.Equal(t, first.parent, nextChild(t, started).parent, "the parent goes on")
	require.Never(t, func() bool { return e.p.active.used() != 2 }, 3*grace, grace/4, "the parent or its next command is gone")
	assert.NotContains(t, e.log.String(), stuckLine)
}
