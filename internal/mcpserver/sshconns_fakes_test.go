package mcpserver

import (
	"context"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gliderssh "github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connectcli"
)

// dials is a Dialer over TCP that keeps the connections it opened.
type dials struct {
	mu    sync.Mutex
	conns []*testConn
	gate  chan struct{} // non-nil: a dial waits for it to close
}

// testConn is a dialed connection; mute loses what the client writes.
type testConn struct {
	net.Conn
	mute   atomic.Bool
	closed atomic.Bool
}

func (c *testConn) Write(p []byte) (int, error) {
	if c.mute.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *testConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func (d *dials) dial(ctx context.Context, ep connectcli.Endpoint) (net.Conn, error) {
	d.mu.Lock()
	c, gate := &testConn{}, d.gate
	d.conns = append(d.conns, c)
	d.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	var nd net.Dialer
	nc, err := nd.DialContext(ctx, "tcp", ep.SSHAddress)
	c.Conn = nc
	return c, err
}

func (d *dials) list() []*testConn {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.conns)
}

// firstCloses waits until the client closed the first connection.
func (d *dials) firstCloses(t *testing.T) {
	t.Helper()
	require.Eventually(t, d.list()[0].closed.Load, 2*time.Second, 5*time.Millisecond, "the first connection stays open")
}

// connRig is the backend of a started run with resource "srv" behind g.
type connRig struct {
	a *fakeAPI
	g *fakeGateway
	d *dials
	b *sshBackend
}

func newConnRig(t *testing.T, handle func(*fakeGateway, gliderssh.Session)) *connRig {
	t.Helper()
	a, d := newFakeAPI(t), &dials{}
	g := newFakeGateway(t, a.ca.PublicKey(), handle)
	a.resources = []*werbotv1.AccessibleResource{g.resource()}
	b := newSSHBackend(Options{Profile: a.profile(), Dial: d.dial})
	run, err := a.profile().ExchangeAgent(t.Context(), "ops", "claude-code", "")
	require.NoError(t, err)
	b.run.Store(run)
	t.Cleanup(b.conns.close)
	return &connRig{a, g, d, b}
}

// exec starts command on resource as a new tool call of the run.
func (r *connRig) exec(ctx context.Context, resource, command string) (ExecResult, error) {
	return r.b.Exec(WithToolCall(WithRun(ctx, r.a.runID), uuid.New()), resource, command)
}

// output runs command on resource to its end.
func (r *connRig) output(ctx context.Context, resource, command string) (string, error) {
	res, err := r.exec(ctx, resource, command)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Close() }()
	out, _ := io.ReadAll(res.Stdout)
	_, err = res.Wait()
	return string(out), err
}

// echo answers the command as output; "hang" waits for the client to leave.
func echo(g *fakeGateway, s gliderssh.Session) {
	if s.RawCommand() == "hang" {
		g.silent(s)
		return
	}
	_, _ = io.WriteString(s, s.RawCommand())
	_ = s.Exit(0)
}

func (r *connRig) runs(t *testing.T, command string) {
	t.Helper()
	out, err := r.output(t.Context(), "srv", command)
	require.NoError(t, err)
	assert.Equal(t, command, out)
}
