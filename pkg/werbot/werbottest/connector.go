package werbottest

import (
	"bufio"
	"context"
	"io"
	"net"
	"testing"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// ServeConnector serves one stream of the connector of type typ for the
// resource r with the credential sec, as the gateway does: PreSession on
// the client's first bytes when the connector has one, then Serve, under
// the output filter f (nil: none; a filtered session gets the restrictions
// of one) with no recording and an unrestricted dialer. It returns the
// client side of the stream; the session ends when the test closes it or
// ends. An unknown type fails the test, as does a filter for a connector
// that cannot filter its output (the pipeline refuses it pii_unsupported).
// Unlike the pipeline, a filter failure does not cancel the session: the
// connector's own error ends Serve.
func ServeConnector(t testing.TB, typ string, r sdkgw.Resource, sec sdkgw.Secret, f sdk.SessionFilter) net.Conn {
	t.Helper()
	c, ok := gateway.LookupConnector(typ)
	if !ok {
		t.Fatalf("werbottest: no connector of type %q is registered", typ)
	}
	s := &gateway.Session{
		ID: uuid.New(), Kind: gateway.KindStream,
		Resource:  gateway.Resource{ID: r.ID, Name: r.Name, Type: r.Type, Config: r.Config, MaxDuration: r.MaxDuration},
		Secret:    gateway.Secret{Kind: sec.Kind, Value: sec.Value, Username: sec.Username},
		Dial:      (&net.Dialer{}).DialContext,
		Recording: gateway.NopRecording(uuid.Nil, 0, 0, ""),
	}
	var hooks gateway.SessionHooks
	if f != nil {
		if _, ok := c.(gateway.FiltersOutput); !ok {
			t.Fatalf("werbottest: connector of type %q cannot filter its output", typ)
		}
		hooks.Filter, s.Restrictions = gateway.NewFilter(f), gateway.RestrictAll
	}
	client, server := net.Pipe()
	ctx, cancel := context.WithCancel(gateway.WithHooks(context.Background(), hooks))
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		serveStream(ctx, c, s, server)
	}()
	t.Cleanup(func() {
		cancel()
		_ = client.Close()
		<-done
	})
	return client
}

// serveStream runs PreSession (when c has it) and then Serve of s on conn;
// a refused or handled stream is not served.
func serveStream(ctx context.Context, c gateway.Connector, s *gateway.Session, conn net.Conn) {
	s.Stream = conn
	if ps, ok := c.(gateway.PreSession); ok {
		br := bufio.NewReaderSize(conn, gateway.PreSessionBuffer)
		pctx, cancel := context.WithTimeout(ctx, gateway.PreSessionTimeout)
		out, err := ps.PreSession(pctx, s.Resource, br.Peek, conn)
		cancel()
		if err != nil || out.Handled {
			return
		}
		s.PreSession = out.State
		s.Stream = struct {
			io.Reader
			io.WriteCloser
		}{br, conn}
	}
	_ = c.Serve(ctx, s) // the client sees how it ended
}
