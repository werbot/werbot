package telnetconnector_test

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/telnetconnector"
)

// A user that is there gets the whole output of a target that has closed, however
// long it takes, also when they still type or change the window. The input that was
// lost is an error; the recording has none of what came after it.
func TestTelnetTargetEnds(t *testing.T) {
	kinds(t, func(t *testing.T, kind gateway.Kind) {
		synctest.Test(t, func(t *testing.T) {
			client, answer := connectortest.NewSlowClient(), base64.StdEncoding.EncodeToString(connectortest.LongAnswer())
			resize := make(chan gateway.Window, 1)
			rec := &spyRec{}
			s := &gateway.Session{ID: uuid.New(), Kind: kind, Recording: rec,
				Resource: gateway.Resource{ID: uuid.New(), Name: "router", Type: "telnet", Config: []byte(`{"host":"10.0.0.5","port":23}`)},
				Dial: func(context.Context, string, string) (net.Conn, error) {
					return connectortest.NewEndedTarget(func(c net.Conn) {
						_, _ = c.Write([]byte{telnetconnector.IAC, telnetconnector.DO, 31}) // NAWS
						_, _ = io.CopyN(io.Discard, c, 12)                                  // WILL NAWS and the window
						resize <- gateway.Window{Cols: 100, Rows: 30}
					}, []byte(answer)), nil
				}}
			if kind == gateway.KindStream {
				s.Stream = client
				client.First = string([]byte{telnetconnector.IAC, telnetconnector.WILL, 31, telnetconnector.IAC, telnetconnector.SB, 31, 0, 80, 0, 24, telnetconnector.IAC, telnetconnector.SE})
			} else {
				s.Terminal = &gateway.Terminal{ReadWriter: client, Term: "xterm", Window: gateway.Window{Cols: 80, Rows: 24}, Resize: resize}
				defer client.Close()
			}
			require.ErrorIs(t, telnetconnector.Connector{}.Serve(t.Context(), s), syscall.EPIPE)
			got := client.Got.String()
			require.True(t, strings.HasSuffix(got, answer), "%d bytes of %d", len(got), len(answer))
			require.Equal(t, answer, rec.output())
			require.LessOrEqual(t, len(rec.input()), 2, "the byte that met the end, and one from before it")
		})
	})
}
