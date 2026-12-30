package gateway_test

import (
	"context"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// stuckStderr takes nothing until free is closed.
type stuckStderr struct{ asked, free chan struct{} }

func (w stuckStderr) Write(p []byte) (int, error) {
	select {
	case w.asked <- struct{}{}:
	default:
	}
	<-w.free
	return len(p), nil
}

// endConn is a connection to a target; gone is closed with it.
type endConn struct {
	net.Conn
	gone context.CancelFunc
}

func (c endConn) Close() error { c.gone(); return c.Conn.Close() }

// A command whose own stderr waits for its client keeps the text from going out: the hold
// takes its target away after a second all the same, and the session ends with the client.
func TestHeldEndsStalledCommand(t *testing.T) {
	gone, cut := context.WithCancel(t.Context())
	g := gateway.NewEndGateway(t, false, func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, address)
		return endConn{c, cut}, err
	})
	host, port := splitAddr(t, sshtest.StartTarget(t, endPassword, nil).Addr)
	stderr := stuckStderr{make(chan struct{}, 1), make(chan struct{})}
	done := g.Run(t.Context(), t, realConnectors["ssh"], func(s *gateway.Session) {
		sshSession(nil)(s, host, port)
		s.Kind, s.Command = gateway.KindExec, "nope" // the target answers on stderr
		s.Exec = &gateway.Exec{Command: "nope", Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: stderr, SetExitStatus: func(int) {}}
	})
	<-stderr.asked
	require.NoError(t, gone.Err(), "positive control")

	start := time.Now()
	g.Hold()
	select {
	case <-gone.Done():
	case <-time.After(10 * time.Second):
		t.Error("the connection to the target is open")
	}
	assert.GreaterOrEqual(t, time.Since(start), time.Second)
	close(stderr.free)
	require.NoError(t, <-done)
	require.Eventually(t, func() bool { return slices.Equal(g.Ended(), []string{"policy_stale"}) }, 5*time.Second, time.Millisecond)
}
