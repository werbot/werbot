//go:build linux || darwin

package vnet

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
)

// A resource behind only a relay gets an address and is dialed through the
// relay with the profile's token; another relay URL is another connection.
func TestVnetDialRelay(t *testing.T) {
	d, g := testDialer(t)
	auth := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth <- r.Header.Get("Authorization")
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		nc := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
		up, err := net.Dial("tcp", g.ln.Addr().String())
		if err != nil {
			_ = nc.Close()
			return
		}
		go func() { _, _ = io.Copy(up, nc); _ = up.Close() }()
		_, _ = io.Copy(nc, up)
		_ = nc.Close()
	}))
	t.Cleanup(srv.Close)
	relayURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/ssh/" + uuid.NewString()
	p := &clientauth.Profile{Server: srv.URL, Login: "alice", AccessToken: "access", AccessExpiry: time.Now().Add(time.Hour)}
	profiled := gatewayDialerOf(Options{Profile: p}).(*gatewayDialer)
	t.Cleanup(func() { _ = profiled.Close() })
	d.relay = profiled.relay // the client Run uses

	pg := res("pg", "stream")
	rs := resourcesOf([]*werbotv1.AccessibleResource{{Id: pg.ID.String(), Name: "pg", Kinds: pg.Kinds, Allowed: true, RelayUrl: relayURL, HostKey: g.hostKey}})
	require.Len(t, rs, 1)
	c, err := d.DialTCP(ctxT(t, 10*time.Second), rs[0], 5432)
	require.NoError(t, err)
	roundTrip(t, c, "ping")
	require.Equal(t, "Bearer access", <-auth)

	moved := rs[0]
	moved.RelayURL = "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/ssh/" + uuid.NewString()
	require.NotEqual(t, keyOf(rs[0]), keyOf(moved))
}

// The profile's token goes to the relay of its server only: no redirect is
// followed, and an https server has no ws:// relay.
func TestVnetRelayKeepsToken(t *testing.T) {
	_, g := testDialer(t)
	var asked, other atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { other.Add(1) }))
	t.Cleanup(target.Close)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	t.Cleanup(relay.Close)
	pg := res("pg", "stream")
	pg.RelayURL, pg.HostKey = "ws"+strings.TrimPrefix(relay.URL, "http")+"/v1/ssh/"+uuid.NewString(), g.hostKey
	for server, want := range map[string]string{relay.URL: "the server answered 302 Found", "https://werbot.example.test": "relay needs https"} {
		p := &clientauth.Profile{Server: server, Login: "alice", AccessToken: "access", AccessExpiry: time.Now().Add(time.Hour)}
		d := gatewayDialerOf(Options{Profile: p}).(*gatewayDialer)
		_, err := d.dial(pg)
		require.ErrorContains(t, err, want)
		require.NoError(t, d.Close())
	}
	require.EqualValues(t, 1, asked.Load(), "only the http server's profile asked")
	require.Zero(t, other.Load())
}
