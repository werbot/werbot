package kubeproxy_test

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/moby/spdystream"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// A SPDY client has a bounded time to open its streams.
func TestSPDYStreamsAwaited(t *testing.T) {
	for name, open := range map[string][]string{"none": nil, "some": {"error", "stdin"}, "all": {"error", "stdin", "stdout"}} {
		t.Run(name, func(t *testing.T) {
			kubeproxy.SetStreamTimes(t, 0, 0, 200*time.Millisecond)
			ran, finish := make(chan struct{}, 1), make(chan struct{})
			h := newHalf(t, func(context.Context, *kubetest.Command) error { ran <- struct{}{}; <-finish; return nil })
			g := h.dial(t)
			c := upgradeSPDY(t, g)
			streams := map[string]*spdystream.Stream{}
			for _, s := range open {
				streams[s] = openStream(t, c, s)
			}
			if name == "all" {
				_, err := streams["stdin"].Write([]byte("x")) // which waits unread
				require.NoError(t, err)
				<-ran
				select {
				case <-h.ended:
					t.Fatal("the bound holds for the streams, not for the command")
				case <-time.After(400 * time.Millisecond):
				}
				require.NoError(t, g.Close())
				close(finish)
			}
			h.requireEnded(t, 2*time.Second)
			require.Empty(t, ran)
		})
	}
}

// Before all streams are open no command holds a slot, so the gateway keeps
// nothing of a client then. A stream that comes twice does not count twice.
func TestSPDYNothingKeptBeforeStreams(t *testing.T) {
	data := frame(3, 1, 'x')
	for name, c := range map[string]struct {
		sent []byte
		goes bool
	}{
		"data":              {data, false},
		"empty data":        {frame(3, 0), true},
		"stream twice":      {frame(spdyControl|1, 10, 0, 0, 0, 1), false},
		"ping, for control": {frame(spdyControl|6, 4, 0, 0, 0, 1), true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHalf(t, func(ctx context.Context, c *kubetest.Command) error { echo(c, 5); <-ctx.Done(); return nil })
			g := h.dial(t)
			sc := upgradeSPDY(t, g)
			openStream(t, sc, "error")
			in := openStream(t, sc, "stdin")
			_, err := g.Write(c.sent)
			require.NoError(t, err)
			if c.goes {
				raw := &rawClient{out: openStream(t, sc, "stdout"), write: func(p []byte) error { _, err := in.Write(p); return err }}
				raw.requireEcho(t)
				require.NoError(t, g.Close())
			}
			h.requireEnded(t, 3*time.Second)
		})
	}
}

// A client that leaves after any part of what opens its streams leaves nothing
// behind.
func TestStreamsEndWhenClientLeavesOpening(t *testing.T) {
	opened := recordStreams(t)
	noNewGoroutines(t)
	ended := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kubetest.Exec(func(ctx context.Context, _ *kubetest.Command) error { <-ctx.Done(); return nil })(w, r)
		ended <- struct{}{}
	}))
	defer srv.Close()
	request := bytes.Index(opened, []byte("\r\n\r\n")) + 4
	require.Greater(t, len(opened), request+60)
	for n := request; n <= len(opened); n++ {
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		require.NoError(t, err)
		_, err = c.Write(opened[:n])
		require.NoError(t, err)
		require.NoError(t, c.Close())
		(&half{ended: ended}).requireEnded(t, 3*time.Second)
	}
}
