package connectcli

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The relay is the last way: SSH, else the pool's WebSocket URL, else the
// relay, which alone gets the token.
func TestDialOrder(t *testing.T) {
	relay := startRelay(t, false, upgraded(greets))
	ws := startWSGateway(t, false)
	only := relay.endpoint(relay.srv.URL)
	closedWS := "ws://" + closedAddr(t) + "/v1/ssh"
	for _, c := range []struct {
		ssh, ws, want string
		relayed       int
	}{
		{startSSHBanner(t), ws.url(""), "SSH-2.0-tcp", 0},
		{closedAddr(t), ws.url(""), "SSH-2.0-ws", 0},
		{"", ws.url(""), "SSH-2.0-ws", 0},
		{closedAddr(t), closedWS, "SSH-2.0-relay", 1},
		{closedAddr(t), "", "SSH-2.0-relay", 2},
		{"", "", "SSH-2.0-relay", 3},
	} {
		ep := only
		ep.SSHAddress, ep.WSURL = c.ssh, c.ws
		conn, err := Dial(t.Context(), ep)
		require.NoError(t, err, c)
		assert.Equal(t, c.want, banner(t, conn), c)
		assert.Len(t, relay.seen(), c.relayed, c)
		if c.relayed > 0 {
			assert.Equal(t, strings.TrimPrefix(relay.srv.URL, "http://"), conn.RemoteAddr().String())
		}
		require.NoError(t, conn.Close())
	}
	assert.Equal(t, []string{"Bearer " + testToken, "Bearer " + testToken, "Bearer " + testToken}, relay.seen())
}

// Ways that do not answer give way after dialTimeout each.
func TestDialStepTimeout(t *testing.T) {
	assert.Equal(t, 3*time.Second, dialTimeout)
	setDialTimeout(t, 200*time.Millisecond)
	silent, err := net.Listen("tcp", "127.0.0.1:0") // connects, never answers the upgrade
	require.NoError(t, err)
	t.Cleanup(func() { _ = silent.Close() })
	relay := startRelay(t, false, upgraded(greets))
	ep := relay.endpoint(relay.srv.URL)
	ep.SSHAddress, ep.WSURL = "192.0.2.1:2222", "ws://"+silent.Addr().String() // TEST-NET-1
	start := time.Now()
	c, err := Dial(t.Context(), ep)
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // test conn
	assert.Less(t, time.Since(start), time.Second)
	assert.Equal(t, "SSH-2.0-relay", banner(t, c))
}

// The end of ctx stops the search: the later ways are not tried.
func TestDialCanceled(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0") // connects, never answers the upgrade
	require.NoError(t, err)
	t.Cleanup(func() { _ = silent.Close() })
	relay := startRelay(t, false, upgraded(greets))
	ep := relay.endpoint(relay.srv.URL)
	ep.WSURL = "ws://" + silent.Addr().String()
	ctx, cancel := context.WithCancel(t.Context())
	defer time.AfterFunc(100*time.Millisecond, cancel).Stop()
	_, err = Dial(ctx, ep)
	require.ErrorIs(t, err, context.Canceled)
	assert.NotContains(t, err.Error(), "relay")
	assert.Empty(t, relay.seen())
}

// Each answer of the relay before the upgrade has its own text; the token and
// the answer's body, which may repeat the request, are in none.
func TestDialRelayErrors(t *testing.T) {
	for _, c := range []struct {
		status           int
		body, retryAfter string
		want             string
	}{
		{401, "unauthenticated", "", "the server did not accept the login, it expired or was revoked; run werbot login (401)"},
		{403, "mfa enrollment required\n", "", "the server requires a second factor; add one in the web UI and try again (403)"},
		{403, testToken, "", "the server refused this login (403)"},
		{404, "not found", "", "no access to this gateway through the server, its relay is off, or no gateway that supports the relay is online (404)"},
		{429, testToken, "60", "too many connections; try again in 60 seconds (429)"},
		{429, testToken, "soon", "too many relayed connections; try again later (429)"},
		{429, testToken, "", "too many relayed connections; try again later (429)"},
		{503, "try again later", "", "the server cannot open the relay now; try again later (503)"},
		{503, testToken + heldText, "", "the server cannot open the relay now; try again later (503)"},
		{502, heldText, "", "the server answered 502 Bad Gateway"},
		{502, testToken, "", "the server answered 502 Bad Gateway"},
	} {
		relay := startRelay(t, false, func(w http.ResponseWriter, _ *http.Request) {
			if c.retryAfter != "" {
				w.Header().Set("Retry-After", c.retryAfter)
			}
			http.Error(w, c.body, c.status)
		})
		ep := relay.endpoint(relay.srv.URL)
		_, err := Dial(t.Context(), ep)
		assert.EqualError(t, err, "relay "+ep.RelayURL+": "+c.want)
		assert.Equal(t, []string{"Bearer " + testToken}, relay.seen(), "the request was signed")

		ep.SSHAddress, ep.WSURL = closedAddr(t), "ws://"+closedAddr(t)+"/v1/ssh"
		_, err = Dial(t.Context(), ep)
		require.Error(t, err)
		assert.True(t, strings.HasPrefix(err.Error(), "gateway unreachable: ssh "+ep.SSHAddress+": "), err)
		assert.Contains(t, err.Error(), "; websocket "+ep.WSURL+": ")
		assert.True(t, strings.HasSuffix(err.Error(), "; relay "+ep.RelayURL+": "+c.want), err)
		assert.NotContains(t, err.Error(), testToken)
	}

	setDialTimeout(t, 200*time.Millisecond)
	stop := make(chan struct{})
	silent := startRelay(t, false, func(http.ResponseWriter, *http.Request) { <-stop })
	defer close(stop)
	_, err := Dial(t.Context(), silent.endpoint(silent.srv.URL))
	assert.ErrorContains(t, err, ": the server did not answer in time")

	_, err = Dial(t.Context(), Endpoint{RelayURL: "ws://127.0.0.1:1" + relayPath})
	assert.EqualError(t, err, "relay ws://127.0.0.1:1"+relayPath+": not logged in; run werbot login")
	_, err = Dial(t.Context(), Endpoint{})
	assert.EqualError(t, err, "gateway address is not set")
}

// The answer over the plan's limit has its own text; anything else in the body
// of a 429, also around the known words, never reaches the user.
func TestRelayPlanLimitText(t *testing.T) {
	const general = "too many relayed connections; try again later (429)"
	for body, want := range map[string]string{
		"plan limit reached: relay_connections\n":                   "plan limit reached: relay connections of the organization",
		"plan limit reached: relay_connections":                     "plan limit reached: relay connections of the organization",
		"plan limit reached: active_humans\n":                       general,
		"plan limit reached: relay_connections " + testToken + "\n": general,
		testToken + "\nplan limit reached: relay_connections\n":     general,
		"Plan limit reached: relay_connections\n":                   general,
		"\n": general,
	} {
		relay := startRelay(t, false, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(body))
		})
		ep := relay.endpoint(relay.srv.URL)
		_, err := Dial(t.Context(), ep)
		assert.EqualError(t, err, "relay "+ep.RelayURL+": "+want, "%q", body)
	}
}

// A redirect is not followed: the host it names gets no request.
func TestDialRelayNoRedirect(t *testing.T) {
	other := startRelay(t, false, upgraded(greets))
	relay := startRelay(t, false, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.srv.URL+relayPath, http.StatusFound)
	})
	c, err := Dial(t.Context(), other.endpoint(other.srv.URL)) // control: other works when asked
	require.NoError(t, err)
	require.NoError(t, c.Close())
	require.Len(t, other.seen(), 1)

	ep := relay.endpoint(relay.srv.URL)
	_, err = Dial(t.Context(), ep)
	assert.EqualError(t, err, "relay "+ep.RelayURL+": the server answered 302 Found")
	assert.Len(t, relay.seen(), 1)
	assert.Len(t, other.seen(), 1)
}

// A profile of an https server never opens a ws:// relay; one of an http
// server may.
func TestDialRelayNeedsTLS(t *testing.T) {
	plain, secure := startRelay(t, false, upgraded(greets)), startRelay(t, true, upgraded(greets))
	for _, c := range []struct {
		relay  *fakeRelay
		server string
	}{{plain, "http://werbot.example.test"}, {secure, "https://werbot.example.test"}, {secure, "http://werbot.example.test"}} {
		conn, err := Dial(t.Context(), c.relay.endpoint(c.server))
		require.NoError(t, err, c.server)
		assert.Equal(t, "SSH-2.0-relay", banner(t, conn))
		require.NoError(t, conn.Close())
	}
	require.Len(t, plain.seen(), 1)
	for _, server := range []string{"https://werbot.example.test", "", "://"} {
		ep := plain.endpoint(server)
		_, err := Dial(t.Context(), ep)
		assert.EqualError(t, err, "relay "+ep.RelayURL+": relay needs https: the server is https", server)
	}
	assert.Len(t, plain.seen(), 1, "nothing was sent")
}

// A held server says so in its 503, and the user reads that.
func TestAnswerTextHeld(t *testing.T) {
	const want = "Werbot is waiting for its operator to confirm this installation, contact your administrator"
	relay := startRelay(t, false, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, want, http.StatusServiceUnavailable)
	})
	ep := relay.endpoint(relay.srv.URL)
	_, err := Dial(t.Context(), ep)
	assert.EqualError(t, err, "relay "+ep.RelayURL+": "+want)
}
