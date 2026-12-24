package app

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/mcpserver"
)

// oauthRig is an agent stack with the oauth mcp resource "jira" (read tools
// trusted) in the pool "mcp", whose gateway runs its tunnel to replica B: B
// trusts the test servers (serveOpts.CIMDClient), so B's upstream OAuth
// reaches the authorization server on 127.0.0.1, which production refuses
// (safehttp). The upstream serves the authorization server's protected
// resource metadata beside /mcp.
type oauthRig struct {
	s       *stack // the main stack: the API, alice's agent profile p
	b       *stack // pool "mcp" through replica B
	p       *clientauth.Profile
	as      *mcptest.AuthServer
	up      *mcptest.Upstream
	jira    uuid.UUID
	port    uint32
	browser browser // alice signed in to B
}

func startOAuthRig(t *testing.T) *oauthRig {
	t.Helper()
	ctx := context.Background()
	s, _, p := agentStack(t)
	replica := s.startRemoteReplica(t)
	r := &oauthRig{s: s, p: p, as: mcptest.NewAuthServer(t), browser: browserOn(t, replica.url)}
	r.as.Set(func(c *mcptest.AuthConfig) { c.DCR = true }) // replica B's public URL is http: no client metadata document
	var h http.Handler
	r.up, h = mcptest.NewHandler(mcptest.Options{})
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, q *http.Request) {
		// the gateway's health probe comes at any moment, without a credential
		// (mcpconnector.Probe): it is not in the journal and takes no Fail401
		if q.Header.Get("Mcp-Method") == "server/discover" && q.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, q)
	})
	mux.Handle("/", r.as.Config.Handler)
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	r.as.Set(func(c *mcptest.AuthConfig) { c.PRMResource = srv.URL + "/mcp" })

	gw, err := s.api.gws.CreateGateway(ctx, connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "mcp"}))
	require.NoError(t, err)
	tok, err := s.api.gws.CreateJoinToken(ctx, connect.NewRequest(&werbotv1.CreateJoinTokenRequest{GatewayId: gw.Msg.GetGateway().GetId(), MaxUses: 1}))
	require.NoError(t, err)
	r.b = &stack{url: replica.url, pool: s.pool, sys: s.sys, key: s.key, gatewayID: uuid.MustParse(gw.Msg.GetGateway().GetId())}
	r.b.gwSSH, _, err = r.b.startGateway(t, tok.Msg.GetToken())
	require.NoError(t, err)
	_, err = s.api.gws.UpdateGateway(ctx, connect.NewRequest(&werbotv1.UpdateGatewayRequest{Id: r.b.gatewayID.String(), SshAddress: r.b.gwSSH}))
	require.NoError(t, err)
	r.jira, r.port = s.addJira(t, r.b.gatewayID, &mcpv1.Config{Url: srv.URL + "/mcp", AuthMode: "oauth", CaPem: certPEM(srv),
		TrustAnnotations: true})
	r.b.resourceReady(t, "jira")
	return r
}

// connectAlice runs alice's Connect on B: the authorization server approves
// at once and redirects her browser to B's callback, which stores her
// tokens and sends her back to the web UI.
func (r *oauthRig) connectAlice(t *testing.T) {
	t.Helper()
	res, err := werbotv1connect.NewMCPUpstreamServiceClient(r.browser.hc, r.b.url).Connect(context.Background(),
		connect.NewRequest(&werbotv1.ConnectRequest{ResourceId: r.jira.String()}))
	require.NoError(t, err)
	noFollow := func(c *http.Client) *http.Client {
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		return c
	}
	callback := redirectOf(t, noFollow(r.as.Client()), res.Msg.GetAuthorizeUrl())
	back := redirectOf(t, noFollow(&http.Client{Jar: r.browser.hc.Jar}), callback.String())
	assert.Equal(t, "jira", back.Query().Get("mcp_connected"), "callback: %s", back)
}

// redirectOf is the Location of the redirect GET u answers.
func redirectOf(t *testing.T, c *http.Client, u string) *url.URL {
	t.Helper()
	res, err := c.Get(u) //nolint:noctx // test browser
	require.NoError(t, err)
	_ = res.Body.Close()
	loc, err := res.Location()
	require.NoError(t, err, "GET answers %d", res.StatusCode)
	return loc
}

// bearer is the Authorization of the upstream's last request.
func (r *oauthRig) bearer() string {
	hits := r.up.Hits()
	return hits[len(hits)-1].Header.Get("Authorization")
}

// age makes every upstream token last written a minute ago, so a forced refresh runs.
func (r *oauthRig) age(t *testing.T) {
	t.Helper()
	_, err := r.s.sys.Exec(context.Background(), "UPDATE mcp_upstream_token SET updated_at = now() - interval '1 minute'")
	require.NoError(t, err)
}

// refreshGrants counts the refresh_token grants the authorization server got.
func (r *oauthRig) refreshGrants() int {
	n := 0
	for _, q := range r.as.Requests() {
		if q.Path == "/token" && q.Form.Get("grant_type") == "refresh_token" {
			n++
		}
	}
	return n
}

// Alice connects her account through the upstream's authorization server;
// her sessions carry her access token, a 401 refreshes it once and the call
// passes, her agent uses her token. Once the authorization server refuses
// the refresh token, her token is gone and the next session is refused.
func TestMCPProxyOAuth(t *testing.T) {
	r := startOAuthRig(t)
	r.connectAlice(t)
	cs, closeAll := r.b.mcpVia(t, r.port)
	res := callTool(t, cs, "get_issue", map[string]any{"id": 1})
	require.False(t, res.IsError, toolText(res))
	first := r.bearer()
	require.True(t, strings.HasPrefix(first, "Bearer mcptest-at-"), "the upstream got alice's access token")

	r.age(t)
	r.up.Fail401(1)
	res = callTool(t, cs, "get_issue", map[string]any{"id": 1})
	require.False(t, res.IsError, toolText(res))
	second := r.bearer()
	assert.True(t, strings.HasPrefix(second, "Bearer mcptest-at-"))
	if second == first {
		t.Fatal("the retried call did not carry a refreshed token")
	}
	assert.Equal(t, 1, r.refreshGrants())

	m := r.s.startMCP(t, mcpserver.Options{Profile: r.p, Agent: "e2e"})
	res = m.call(t, "jira__get_issue", map[string]any{"id": 1})
	require.False(t, res.IsError, toolText(res))
	if r.bearer() != second {
		t.Fatal("the agent's session did not use its sponsor's token")
	}
	m.close(t)

	r.as.Set(func(c *mcptest.AuthConfig) { c.InvalidGrant = true })
	r.age(t)
	r.up.Fail401(1)
	assert.True(t, callTool(t, cs, "get_issue", map[string]any{"id": 1}).IsError, "the refresh failed")
	closeAll()
	assert.Equal(t, 1, r.s.auditCount(t, "mcp_upstream.disconnect", "reason", "invalid_grant"))
	c, _, err := r.b.dial(r.b.gwSSH, "alice+jira", r.b.key)
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // test client
	_, err = c.Dial("tcp", net.JoinHostPort("jira", strconv.Itoa(int(r.port))))
	assert.ErrorContains(t, err, "mcp upstream not connected", "the session start is refused")
}

// R12: an agent still lists the approved tools of an oauth resource whose
// sponsor is not connected; a call of one is the tool error "mcp upstream
// not connected", finished as error and never counted as a policy denial:
// more calls than agentic.PauseAfterDenials leave the run running.
func TestMCPProxyAgentNotConnected(t *testing.T) {
	r := startOAuthRig(t)
	r.connectAlice(t)
	r.b.listsTools(t, r.port, "get_issue", "") // a person's list pins the tools
	_, err := werbotv1connect.NewMCPUpstreamServiceClient(r.browser.hc, r.b.url).Disconnect(context.Background(),
		connect.NewRequest(&werbotv1.DisconnectRequest{ResourceId: r.jira.String()}))
	require.NoError(t, err)

	m := r.s.startMCP(t, mcpserver.Options{Profile: r.p, Agent: "e2e"})
	assert.Contains(t, toolNames(t, m.cs), "jira__get_issue")
	for range agentic.PauseAfterDenials + 1 {
		res := m.call(t, "jira__get_issue", map[string]any{"id": 1})
		require.True(t, res.IsError)
		require.Equal(t, "mcp upstream not connected", toolText(res))
	}
	var status string
	var denials, errs int
	require.NoError(t, r.s.sys.QueryRow(context.Background(), `SELECT status, denials_in_row,
		(SELECT count(*) FROM agent_tool_call WHERE run_id = r.id AND status = 'error') FROM agent_run r WHERE r.id = $1`,
		r.s.agentRun(t)).Scan(&status, &denials, &errs))
	assert.Equal(t, "running", status)
	assert.Zero(t, denials)
	assert.Equal(t, agentic.PauseAfterDenials+1, errs)
}
