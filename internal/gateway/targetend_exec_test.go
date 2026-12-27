package gateway_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// TestTakenCommandSendsNothingMore: a command in a cluster has a session of its own. When
// the access of that one is taken, the cluster gets nothing of the input that the gateway
// still holds. The session of the cluster then ends with its client.
func TestTakenCommandSendsNothingMore(t *testing.T) {
	gateway.UseConnector(t, realConnectors["kubernetes"])
	const (
		exec   = "exec?command=run"
		attach = "attach?"
		cp     = "exec?command=tar&command=-xmf&command=-&command=-C&command=/tmp"
	)
	terminated := func(t *testing.T, g *gateway.EndGateway) { g.Child(t).Terminate() }
	revoked := func(t *testing.T, g *gateway.EndGateway) { g.ForbidExec(t, time.Now()) }
	timeOver := func(t *testing.T, g *gateway.EndGateway) {
		g.ForbidExec(t, time.Now().Add(3*time.Second))
		time.Sleep(time.Second)
		require.Empty(t, g.Child(t).Ended(), "positive control: its time is not over")
	}
	for _, c := range []struct {
		name, command, reason string
		end                   func(t *testing.T, g *gateway.EndGateway)
		session               string // how the session of the cluster ended
	}{
		{"exec, terminated", exec, "terminated", terminated, "closed"},
		{"exec, access revoked", exec, "access_revoked", revoked, "closed"},
		{"exec, time over", exec, "access_revoked", timeOver, "closed"},
		{"attach, terminated", attach, "terminated", terminated, "closed"},
		{"attach, access revoked", attach, "access_revoked", revoked, "closed"},
		{"attach, time over", attach, "access_revoked", timeOver, "closed"},
		{"cp, terminated", cp, "terminated", terminated, "closed"},
		{"cp, access revoked", cp, "access_revoked", revoked, "closed"},
		{"cp, time over", cp, "access_revoked", timeOver, "closed"},
		{"with the session", exec, "terminated", func(_ *testing.T, g *gateway.EndGateway) { g.Terminate() }, "terminated"},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, g := unsentCommand(t, c.command)
			child := g.Child(t)
			c.end(t, g)
			assert.Eventually(t, func() bool { return slices.Equal(child.Ended(), []string{c.reason}) }, 10*time.Second, time.Millisecond)
			close(l.cont)
			require.ErrorIs(t, <-l.end, syscall.ECONNRESET, "%d bytes of %d came", l.got.Len(), len(text))
			assert.Less(t, l.got.Len(), len(text))
			assert.Eventually(t, func() bool { return slices.Equal(g.Ended(), []string{c.session}) }, 5*time.Second, time.Millisecond)
		})
	}
}

// The channels of v5.channel.k8s.io that the tests use.
const (
	stdin  = 0
	stdout = 1
)

// unsentCommand runs command, a verb and its query, on a gateway that holds most of the
// input for the cluster.
func unsentCommand(t *testing.T, command string) (*lateTarget, *gateway.EndGateway) {
	api := kubetest.New(t, kubetest.Options{Token: endPassword, Routes: map[string]http.HandlerFunc{
		kubetest.ExecPath: kubetest.Exec(func(_ context.Context, c *kubetest.Command) error {
			_, _ = io.WriteString(c.Stdout, "ready")
			_, err := io.Copy(io.Discard, c.Stdin)
			return err
		})}})
	l := newLateTarget(t, api.URL.Host)
	host, port := splitAddr(t, l.addr)
	g := gateway.NewEndGateway(t, true, dialLarge)
	f := newFront(t)
	done := g.Run(t.Context(), t, realConnectors["kubernetes"], func(s *gateway.Session) {
		f.as(s, gateway.KindStream)
		kubeSession(api.CA.PEM)(s, host, port)
	})
	t.Cleanup(func() { g.Terminate(); <-done })

	ws, _, err := websocket.Dial(t.Context(), "ws://cluster.example.test/api/v1/namespaces/default/pods/web/"+command+"&stdin=true&stdout=true", //nolint:bodyclose // the 101 body belongs to the conn
		&websocket.DialOptions{Subprotocols: []string{"v5.channel.k8s.io"}, HTTPClient: &http.Client{Transport: &http.Transport{
			DialContext: func(context.Context, string, string) (net.Conn, error) { return f.user, nil }}}})
	require.NoError(t, err, "%v %s", g.Ended(), g.Log())
	t.Cleanup(func() { _ = ws.CloseNow() })
	ready := make(chan struct{})
	go func() {
		defer ws.CloseNow() //nolint:errcheck // the command is over
		var got []byte
		for {
			_, b, err := ws.Read(t.Context())
			if err != nil {
				return
			}
			if len(b) > 0 && b[0] == stdout && len(got) < len("ready") {
				if got = append(got, b[1:]...); string(got) == "ready" {
					close(ready)
				}
			}
		}
	}()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatalf("the command does not run: %v %s", g.Ended(), g.Log())
	}
	l.hold(t)
	go func() {
		for part := range slices.Chunk(text, 16<<10) {
			if ws.Write(t.Context(), websocket.MessageBinary, append([]byte{stdin}, part...)) != nil {
				return
			}
		}
	}()
	time.Sleep(500 * time.Millisecond) // the gateway has written it
	require.Empty(t, done, "positive control: the session runs")
	return l, g
}
