//go:build unix

package sshconnector

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// Every way of an ssh session reaches its target through Session.Dial, the
// dialer that checks the address, and ends with its refusal. The host does not
// exist: a connector with a dialer of its own finds nothing to connect to.
func TestSessionDialsOnlyThroughSessionDial(t *testing.T) {
	_, marked := any(Connector{}).(gateway.TargetDialer)
	require.True(t, marked, "Open checks the host first")
	cfg, err := protojson.Marshal(&sshv1.Config{Host: "target.invalid", Port: 22, Login: "werbot", PortForwarding: true, RemoteForwarding: true})
	require.NoError(t, err)
	policy := newSFTPEnv(t, "") // sftp dials only under a policy
	for name, prepare := range map[string]func(*gateway.Session){
		"terminal":       func(s *gateway.Session) { attachTerminal(t, s, "xterm", "", nil) },
		"exec":           func(s *gateway.Session) { attachExec(s, "echo hi", strings.NewReader("")) },
		"sftp":           func(s *gateway.Session) { attachExec(s, connector.SFTPCommand, strings.NewReader("")) },
		"local forward":  func(s *gateway.Session) { s.Stream, s.Target = pipeEnd(t), "127.0.0.1:80" },
		"remote forward": func(s *gateway.Session) { s.Stream, s.RemoteForward = pipeEnd(t), &gateway.RemoteForward{} },
		"console":        func(s *gateway.Session) { attachTerminal(t, s, "xterm", "", nil); s.Console = true },
	} {
		t.Run(name, func(t *testing.T) {
			kind := gateway.KindTerminal
			switch name {
			case "exec", "sftp":
				kind = gateway.KindExec
			case "local forward", "remote forward":
				kind = gateway.KindStream
			}
			s := newSession(t, &sshtest.Target{Addr: "127.0.0.1:1", Password: "pw"}, kind)
			s.Resource = gateway.Resource{ID: uuid.New(), Name: "target", Type: "ssh", Config: cfg}
			prepare(s)
			var dialed []string
			s.Dial = func(_ context.Context, network, address string) (net.Conn, error) {
				dialed = append(dialed, network+" "+address)
				return nil, gateway.ErrTargetNotAllowed
			}
			ctx, c := gateway.WithHooks(t.Context(), policy.hooks()), Connector{DialTimeout: waitFor}
			var err error
			if s.Console {
				err = c.ServeConsole(ctx, s)
			} else {
				err = c.Serve(ctx, s)
			}
			require.ErrorIs(t, err, gateway.ErrTargetNotAllowed)
			require.Equal(t, []string{"tcp target.invalid:22"}, dialed)
		})
	}
}

// The second login after a refused credential dials through Session.Dial too:
// a name that moved to a refused address in between is not reached.
func TestRefetchDialsThroughSessionDial(t *testing.T) {
	tg := sshtest.StartTarget(t, "new-pass-1", nil)
	s, ctx, conns, _ := refetchSession(t, tg, "password", []byte("old-pass-1"), []byte("new-pass-1"))
	var dials atomic.Int64
	s.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if dials.Add(1) == 2 {
			return nil, gateway.ErrTargetNotAllowed
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	require.ErrorIs(t, wait(t, serve(ctx, s)), gateway.ErrTargetNotAllowed)
	require.EqualValues(t, 2, dials.Load())
	require.EqualValues(t, 1, conns.Load(), "one connection reached the target")
}

func pipeEnd(t *testing.T) net.Conn {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	return a
}
