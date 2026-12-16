package telnetconnector_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/telnettest"
)

// refreshTo is the hooks of a session whose RefreshCredential answers value.
func refreshTo(value string) gateway.SessionHooks {
	return gateway.SessionHooks{RefreshCredential: func(context.Context) (gateway.Secret, error) {
		return gateway.Secret{Kind: "password", Value: []byte(value)}, nil
	}}
}

// A refused autologin is tried once more, on a new connection, with the
// refetched password; the same password gets no second login.
func TestTelnetConnectorRefetch(t *testing.T) {
	refused, current := "old-telnet-pass", "new-telnet-pass"
	kinds(t, func(t *testing.T, kind gateway.Kind) {
		srv := telnettest.Start(t, current)
		e := startWith(t, kind, opts{login: telnettest.Login, secret: refused, addr: srv.Addr, hooks: refreshTo(current)})
		e.waitOutput(t, "Welcome\r\n$ ")
		require.Equal(t, 2, srv.Accepts())
		require.EqualValues(t, 2, e.dials.Load())
		require.NotContains(t, e.out.String(), current)
	})
	kinds(t, func(t *testing.T, kind gateway.Kind) {
		srv := telnettest.Start(t, current)
		e := startWith(t, kind, opts{login: telnettest.Login, secret: refused, addr: srv.Addr, hooks: refreshTo(refused)})
		err := e.serveErr(t, waitFor)
		require.ErrorIs(t, err, gateway.ErrLoginFailed)
		require.ErrorIs(t, err, gateway.ErrTargetAuth)
		require.Equal(t, 1, srv.Accepts())
		if kind == gateway.KindStream {
			e.waitOutput(t, "Login to router failed\r\n")
		}
	})
}
