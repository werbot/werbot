package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connectcli"
)

// onlyRelay moves the pool of h's resource db behind a relay on h's server and
// returns its URL and the Authorization headers the relay saw. The relay
// echoes four bytes.
func onlyRelay(t *testing.T, h *harness) (string, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	h.mux.HandleFunc("GET /v1/ssh/{pool_id}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
		defer conn.Close() //nolint:errcheck // test echo
		_, _ = io.CopyN(conn, conn, 4)
	})
	h.resources[0].SshAddress, h.resources[0].RelayUrl = "", "ws"+strings.TrimPrefix(h.srv.URL, "http")+"/v1/ssh/"+uuid.NewString()
	return h.resources[0].GetRelayUrl(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string{}, seen...)
	}
}

// A pool with only a relay is resolved by the resource name; werbot proxy
// signs in to it with the profile.
func TestResolveProxyTargetRelay(t *testing.T) {
	h := newHarness(t)
	relayURL, seen := onlyRelay(t, h)
	ep, err := resolveProxyTarget(t.Context(), "db", func(context.Context) ([]*werbotv1.AccessibleResource, error) { return h.resources, nil })
	require.NoError(t, err)
	assert.Equal(t, connectcli.Endpoint{RelayURL: relayURL}, ep)

	h.env.Stdin = strings.NewReader("ping")
	require.NoError(t, h.run("proxy", "db"))
	assert.Equal(t, "ping", h.out.String())
	assert.Equal(t, []string{"Bearer access"}, seen())
}

// A gateway that closes while ssh keeps the input open, as after a login that
// took too long: the reason is printed after the output, and the code is 1.
func TestProxyRelayClosedInputOpen(t *testing.T) {
	h := newHarness(t)
	onlyRelay(t, h)
	in, w := io.Pipe()
	t.Cleanup(func() { _ = w.Close() })
	go func() { _, _ = io.WriteString(w, "ping") }()
	h.env.Stdin = in
	err := h.run("proxy", "db")
	assert.EqualError(t, err, "the gateway closed the relayed connection; if you were logging in, the login must finish within 10 seconds")
	var own interface{ ExitCode() int }
	assert.False(t, errors.As(err, &own), "werbot.Main prints an error without a code of its own and exits with 1")
	assert.Equal(t, "ping", h.out.String())
}

// werbot proxy prints a refusal of the relay without the token.
func TestProxyRelayRefused(t *testing.T) {
	h := newHarness(t)
	h.resources[0].SshAddress, h.resources[0].RelayUrl = "", "ws"+strings.TrimPrefix(h.srv.URL, "http")+"/v1/ssh/"+uuid.NewString()
	err := h.run("proxy", "db") // the harness has no relay: 404
	assert.ErrorContains(t, err, "no gateway that supports the relay is online (404)")
	assert.NotContains(t, err.Error(), "Bearer")
	assert.NotContains(t, err.Error(), "access\"")
}

// werbot proxy follows no redirect of the relay: the token stays with it.
func TestProxyRelayRedirect(t *testing.T) {
	h, other := newHarness(t), newHarness(t)
	otherURL, seen := onlyRelay(t, other)
	pool := "/v1/ssh/" + uuid.NewString()
	asked := 0
	h.mux.HandleFunc("GET "+pool, func(w http.ResponseWriter, r *http.Request) {
		asked++
		http.Redirect(w, r, "http"+strings.TrimPrefix(otherURL, "ws"), http.StatusFound)
	})
	h.resources[0].SshAddress, h.resources[0].RelayUrl = "", "ws"+strings.TrimPrefix(h.srv.URL, "http")+pool
	assert.ErrorContains(t, h.run("proxy", "db"), "the server answered 302 Found")
	assert.Equal(t, 1, asked)
	assert.Empty(t, seen())
}

// The profile of an https server never sends its token to a ws:// relay.
func TestRelayClientNeedsTLS(t *testing.T) {
	h := newHarness(t)
	relayURL, seen := onlyRelay(t, h)
	p, err := clientauth.Current(h.home, h.env.Getenv)
	require.NoError(t, err)
	c, err := connectcli.Dial(t.Context(), connectcli.Endpoint{RelayURL: relayURL, HTTPClient: relayClient(p)}) // control: an http server
	require.NoError(t, err)
	require.NoError(t, c.Close())
	p.Server = "https://werbot.example.test"
	_, err = connectcli.Dial(t.Context(), connectcli.Endpoint{RelayURL: relayURL, HTTPClient: relayClient(p)})
	assert.ErrorContains(t, err, "relay needs https")
	assert.Len(t, seen(), 1)
}

// Resources of one relayed pool share it, whatever client signs in; two pools
// stay an error.
func TestSharedGatewayRelay(t *testing.T) {
	h := newHarness(t)
	relayURL, _ := onlyRelay(t, h)
	got := captureConnect(t)
	h.resources = append(h.resources, &werbotv1.AccessibleResource{Name: "pg", Allowed: true, Kinds: []string{"stream"}, RelayUrl: relayURL})
	require.NoError(t, h.run("connect", "db", "pg"))
	assert.Equal(t, relayURL, got.RelayURL)
	assert.Empty(t, got.Gateway+got.WSURL)
	require.NotNil(t, got.HTTPClient)
	raw, err := os.ReadFile(got.KnownHosts)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "\nwerbot-relay-")

	h.resources[1].RelayUrl = relayGateway
	assert.EqualError(t, h.run("connect", "db", "pg"), "resources db, pg are behind different gateways; use --gateway")
	h.resources[1].RelayUrl = ""
	assert.EqualError(t, h.run("connect", "pg"), "gateway address for pg is not set; ask an admin to set it on the Gateways page")
}

// A profile replaced by a login to another organization ends the link of a
// relayed pool, as its signer does: no redial can fix it.
func TestRelayClientFinalWhenProfileChanged(t *testing.T) {
	h := newHarness(t)
	relayURL, seen := onlyRelay(t, h)
	running, err := clientauth.Current(h.home, h.env.Getenv)
	require.NoError(t, err)
	ep := connectcli.Endpoint{RelayURL: relayURL, HTTPClient: relayClient(running)}
	c, err := connectcli.Dial(t.Context(), ep) // positive control: its own token
	require.NoError(t, err)
	require.NoError(t, c.Close())

	other := &clientauth.Profile{Server: running.Server, Login: "alice", UserID: running.UserID, OrgID: uuid.New(), AccessToken: "a", RefreshToken: "r", AccessExpiry: time.Now().Add(time.Hour)}
	require.NoError(t, other.Save(h.home))
	running.AccessExpiry = time.Now().Add(-time.Minute)
	_, err = connectcli.Dial(t.Context(), ep)
	require.True(t, errors.Is(err, clientauth.ErrProfileChanged), "%v", err)
	assert.ErrorIs(t, err, connectcli.ErrSignerFinal)
	assert.Len(t, seen(), 1, "no request without a token of its own")
}

func TestLsRelay(t *testing.T) {
	h := newHarness(t)
	h.resources[0].SshAddress, h.resources[0].RelayUrl = "", relayGateway
	require.NoError(t, h.run("ls"))
	assert.Contains(t, h.out.String(), "  "+relayGateway+"  yes\n")
	h.out.Reset()
	require.NoError(t, h.run("ls", "--json"))
	assert.Contains(t, h.out.String(), `"`+relayGateway+`"`)
}
