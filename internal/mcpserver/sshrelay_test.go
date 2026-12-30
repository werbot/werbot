package mcpserver

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	gliderssh "github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connectcli"
)

// A pool with only a relay is dialed through it, signed in as the run; a
// resource without any address is refused before a dial.
func TestMCPDialRelay(t *testing.T) {
	a := newFakeAPI(t)
	g := newFakeGateway(t, a.ca.PublicKey(), func(_ *fakeGateway, s gliderssh.Session) { _ = s.Exit(0) })
	pool := uuid.NewString()
	r := g.resource()
	r.SshAddress, r.RelayUrl = "", "wss://werbot.example.test/v1/ssh/"+pool
	lost := g.resource()
	lost.Name, lost.SshAddress = "lost", ""
	a.resources = []*werbotv1.AccessibleResource{r, lost}
	var mu sync.Mutex
	var dialed []connectcli.Endpoint
	dial := func(ctx context.Context, ep connectcli.Endpoint) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, ep)
		mu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, "tcp", g.addr) // stands in for the relay
	}
	cs := startRun(t, Options{Profile: a.profile(), Dial: dial}).sdk(t)
	out := decode[ExecOutput](t, callTool(t, cs, "ssh_exec", map[string]any{"resource": "srv", "command": "id"}))
	assert.Equal(t, "ok", out.Status)
	_ = callTool(t, cs, "ssh_exec", map[string]any{"resource": "lost", "command": "id"})
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, dialed, 1)
	assert.Equal(t, r.GetRelayUrl(), dialed[0].RelayURL)
	require.NotNil(t, dialed[0].HTTPClient)

	seen := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, q *http.Request) { seen <- q.Header.Get("Authorization") }))
	t.Cleanup(srv.Close)
	res, err := dialed[0].HTTPClient.Get(srv.URL)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	assert.True(t, strings.HasPrefix(<-seen, "Bearer "), "the client of the run")
}

// The run's token goes to the relay of its server only: no redirect is
// followed, and an https server has no ws:// relay.
func TestMCPRelayKeepsToken(t *testing.T) {
	a := newFakeAPI(t)
	run, err := a.profile().ExchangeAgent(t.Context(), "ops", "claude-code", "")
	require.NoError(t, err)
	var asked, other atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { other.Add(1) }))
	t.Cleanup(target.Close)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	t.Cleanup(relay.Close)
	r := newFakeGateway(t, a.ca.PublicKey(), nil).resource()
	r.SshAddress, r.RelayUrl = "", "ws"+strings.TrimPrefix(relay.URL, "http")+"/v1/ssh/"+uuid.NewString()
	b := newSSHBackend(Options{Profile: a.profile(), Dial: connectcli.Dial})

	_, err = b.dialSSH(t.Context(), run, r)
	require.ErrorContains(t, err, "the server answered 302 Found")
	assert.EqualValues(t, 1, asked.Load())
	assert.Zero(t, other.Load())

	run.Server = "https://werbot.example.test"
	_, err = b.dialSSH(t.Context(), run, r)
	require.ErrorContains(t, err, "relay needs https")
	assert.EqualValues(t, 1, asked.Load())
}
