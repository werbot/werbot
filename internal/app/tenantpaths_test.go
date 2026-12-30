//go:build unix

package app

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// tenantPaths says for each pattern of the public mux whether a request can name something
// of an organization: "asked", then TestTenantPaths asks for it from another one, or
// "none: " and why nobody can ask there for what is not of their organization. A new path
// needs a line here. The methods have test/tenancy, /mcp, in front of the mux, has
// TestMCPForeignOrganization; the modules, /api/ee/, have their own tests in werbot-ee.
var tenantPaths = map[string]string{
	"/":                                     "none: the files of the web interface",
	"/healthz":                              "none: about the server",
	"/readyz":                               "none: about the server",
	"/install.sh":                           "none: one script for everybody",
	"/.well-known/":                         "none: one document for everybody",
	"/.well-known/oauth-protected-resource": "none: one document for everybody",
	"/.well-known/oauth-protected-resource/mcp": "none: one document for everybody",
	"/oauth/":                         "none: the login, code or token in the request decides, not who is signed in",
	"GET /oauth/mcp-client":           "none: one document for everybody",
	"/api/oidc/":                      "none: the sign-in, before anybody has an organization",
	"/api/sso/":                       "none: the sign-in, before anybody has an organization",
	"/saml/":                          "none: public metadata and the way to the sign-in, the same for everybody",
	"GET /api/terminal":               "asked",
	"GET /api/recordings/{file}":      "asked",
	"GET /api/sessions/{id}/live":     "asked",
	"GET /api/sessions/{id}/moderate": "asked",
	"GET /api/exports/{id}":           "asked",
	"GET /api/mcp-upstream/callback":  "asked",
	"GET /v1/ssh/{pool_id}":           "asked",
}

// TestTenantPathDecidesEveryPath: every pattern that the server mounts has its decision,
// and every decision has a pattern.
func TestTenantPathDecidesEveryPath(t *testing.T) {
	decidesEveryPath(t, tenantPaths, "whether the path can name something of another organization")
	for pattern, d := range tenantPaths {
		why, none := strings.CutPrefix(d, "none: ")
		assert.True(t, d == "asked" || none && why != "", pattern)
	}
}

// tenantPathCase asks one path for something of B.
type tenantPathCase struct {
	own, unknown string       // the address with the id of B, and with one that nobody has
	inA, inB     *http.Client // the same person in both organizations
	ws           bool
	refused      int    // the status of the refusal, of an open WebSocket its close code
	served       string // B gets this
}

// tenantPathAnswer is what a client can tell two answers apart by.
type tenantPathAnswer struct {
	status int // of an open WebSocket its close code
	header http.Header
	body   string
}

// tenantPathGet sends method to addr as hc and follows no redirect.
func tenantPathGet(t *testing.T, hc *http.Client, method, addr string, header http.Header) tenantPathAnswer {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, addr, nil)
	require.NoError(t, err)
	req.Header = header.Clone()
	noFollow := *hc
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := noFollow.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	res.Header.Del("Date")
	return tenantPathAnswer{res.StatusCode, res.Header, string(body)}
}

// tenantPathDial opens the WebSocket addr as hc and reads until the server closes it or
// has sent until.
func tenantPathDial(t *testing.T, hc *http.Client, addr string, header http.Header, until string) (got tenantPathAnswer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wsWait)
	defer cancel()
	conn, res, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(addr, "http"), &websocket.DialOptions{HTTPClient: hc, HTTPHeader: header}) //nolint:bodyclose // websocket.Dial owns the body
	require.NotNil(t, res, "%s: %v", addr, err)
	res.Header.Del("Date")
	res.Header.Del("Sec-Websocket-Accept")
	got = tenantPathAnswer{status: res.StatusCode, header: res.Header}
	if err != nil {
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		got.body = string(body)
		return got
	}
	defer func() { _ = conn.CloseNow() }()
	for until == "" || !strings.Contains(got.body, until) {
		_, b, err := conn.Read(ctx)
		if err != nil {
			if closed, ok := errors.AsType[websocket.CloseError](err); ok {
				got.status, got.body = int(closed.Code), got.body+closed.Reason
			}
			return got
		}
		got.body += string(b)
	}
	return got
}

// ask sends method to addr as hc, with the Origin of the web interface.
func (c tenantPathCase) ask(t *testing.T, hc *http.Client, method, addr, ranges, until string) tenantPathAnswer {
	t.Helper()
	u, err := url.Parse(addr)
	require.NoError(t, err)
	header := http.Header{"Origin": {u.Scheme + "://" + u.Host}}
	if ranges != "" {
		header.Set("Range", ranges)
	}
	if c.ws && method == http.MethodGet {
		return tenantPathDial(t, hc, addr, header, until)
	}
	return tenantPathGet(t, hc, method, addr, header)
}

// tenantPathExport makes an export of the organization of hc and returns its address.
func tenantPathExport(t *testing.T, base string, hc *http.Client) string {
	t.Helper()
	api := werbotv1connect.NewOrgExportServiceClient(hc, base)
	made, err := api.StartExport(t.Context(), connect.NewRequest(&werbotv1.StartExportRequest{}))
	require.NoError(t, err)
	id := made.Msg.GetExport().GetId()
	require.Eventually(t, func() bool {
		x, err := api.GetExport(t.Context(), connect.NewRequest(&werbotv1.GetExportRequest{Id: id}))
		return err == nil && x.Msg.GetExport().GetStatus() == "ready"
	}, time.Minute, 100*time.Millisecond)
	return base + "/api/exports/" + id
}

// tenantPathCallback lets alice (hc) connect to a new mcp resource jira of pool and
// returns the address of the callback that her browser gets, not opened yet. It is on a
// replica that trusts the test servers.
func (s *stack) tenantPathCallback(t *testing.T, hc *http.Client, pool uuid.UUID) *url.URL {
	t.Helper()
	as := mcptest.NewAuthServer(t)
	as.Set(func(c *mcptest.AuthConfig) { c.DCR = true })
	jira := s.createResource(t, pool, "jira", "mcp", &mcpv1.Config{Url: as.ResourceURL(), AuthMode: "oauth"}, "", true)
	res, err := werbotv1connect.NewMCPUpstreamServiceClient(hc, s.startRemoteReplica(t).url).Connect(t.Context(),
		connect.NewRequest(&werbotv1.ConnectRequest{ResourceId: jira.String()}))
	require.NoError(t, err)
	browser := as.Client()
	browser.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return redirectOf(t, browser, res.Msg.GetAuthorizeUrl())
}

// tenantPathOrg makes the organization A, in which alice and bob have the roles that they
// have in B, and returns the CLI of alice and the browsers of both there.
func (s *stack) tenantPathOrg(t *testing.T) (cli, alice, bob *http.Client) {
	t.Helper()
	cli = s.secondOrgClient(t)
	var a, bobID uuid.UUID
	require.NoError(t, s.sys.QueryRow(t.Context(), `INSERT INTO membership (org_id, user_id, role)
		SELECT o.id, u.id, $1 FROM organization o, users u WHERE o.name = 'Second' AND u.login = 'bob' RETURNING org_id, user_id`,
		principal.RoleAdmin).Scan(&a, &bobID))
	alice, bob = clientIn(t, s.sys, a, uuid.MustParse(s.alice)), clientIn(t, s.sys, a, bobID)
	_, err := s.sys.Exec(t.Context(), "UPDATE user_session SET mfa_at = now() WHERE org_id = $1", a)
	require.NoError(t, err)
	return cli, alice, bob
}

// tenantPathCases builds in the organization B of alice what every asked path serves.
func (s *stack) tenantPathCases(t *testing.T, srv, gated uuid.UUID) map[string]tenantPathCase {
	t.Helper()
	bob, alice := s.moderator(t), s.aliceHTTP(t)
	_, cli := s.cliLogin(t, false)
	pool := uuid.MustParse(localPool(t, s.api.gws, 1, settle).GetId())
	out, code := s.exec(t, s.gwSSH, "alice+srv", "echo hi")
	require.Equal(t, []any{"hi\n", 0}, []any{out, code})
	var recorded string
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT id FROM session WHERE resource_id = $1 AND kind = 'exec' ORDER BY started_at DESC LIMIT 1", srv).Scan(&recorded))
	s.recording(t, recorded)
	export, callback := tenantPathExport(t, s.url, alice), s.tenantPathCallback(t, alice, pool)
	cliInA, aliceInA, bobInA := s.tenantPathOrg(t)
	_, running := gatedTerminal(t, s, gated)
	ticket, err := werbotv1connect.NewSessionServiceClient(bob, s.url).ModerateSession(t.Context(),
		connect.NewRequest(&werbotv1.ModerateSessionRequest{Id: running.String()}))
	require.NoError(t, err)

	nobody := uuid.NewString()
	sessions, unknownState := s.url+"/api/sessions/", *callback
	unknownState.RawQuery = url.Values{"state": {"x"}, "code": {callback.Query().Get("code")}}.Encode()
	return map[string]tenantPathCase{
		"GET /api/terminal": {own: s.url + "/api/terminal?resource=" + tgatePrefix, unknown: s.url + "/api/terminal?resource=nope",
			inA: aliceInA, inB: alice, ws: true, refused: 4003, served: tgateWait},
		"GET /api/recordings/{file}": {own: s.url + "/api/recordings/" + recorded + ".cast", unknown: s.url + "/api/recordings/" + nobody + ".cast",
			inA: aliceInA, inB: alice, refused: http.StatusNotFound, served: "hi"},
		"GET /api/sessions/{id}/live": {own: sessions + running.String() + "/live", unknown: sessions + nobody + "/live",
			inA: aliceInA, inB: alice, ws: true, refused: 4004, served: `"type":"resize"`},
		"GET /api/sessions/{id}/moderate": {own: sessions + running.String() + "/moderate?ticket=" + ticket.Msg.GetTicketId(),
			unknown: sessions + nobody + "/moderate?ticket=" + nobody, inA: bobInA, inB: bob, ws: true, refused: 4004, served: `"event":"joined"`},
		"GET /api/exports/{id}": {own: export, unknown: s.url + "/api/exports/" + nobody,
			inA: aliceInA, inB: alice, refused: http.StatusNotFound, served: "\x1f\x8b"},
		"GET /api/mcp-upstream/callback": {own: callback.String(), unknown: unknownState.String(),
			inA: aliceInA, inB: alice, refused: http.StatusBadRequest, served: "mcp_connected=jira"},
		"GET /v1/ssh/{pool_id}": {own: s.url + "/v1/ssh/" + pool.String(), unknown: s.url + "/v1/ssh/" + nobody,
			inA: cliInA, inB: cli.HTTPClient(), ws: true, refused: http.StatusNotFound, served: "SSH-2.0-"},
	}
}

// tenantPathRows are the rows of org without those that its gateway writes all the time.
func (s *stack) tenantPathRows(t *testing.T, org uuid.UUID) map[string]string {
	t.Helper()
	rows := (&supportServer{lifeServer: &lifeServer{sys: s.sys}}).digest(t, org)
	for _, table := range []string{"gateway_instance", "resource_health"} {
		require.Contains(t, rows, table)
		delete(rows, table)
	}
	return rows
}

// TestTenantPaths: on a built server a person who is signed in to A gets from every path
// the same answer for an id of B as for one that nobody has, by GET, for a range and by
// HEAD, and no row of B changes, although the person is a member of B too. Signed in to B
// they then get it from the same address.
func TestTenantPaths(t *testing.T) {
	s, srv, gated, _ := gatedStack(t)
	b := s.orgID(t)
	cases := s.tenantPathCases(t, srv, gated)
	var asked []string
	for pattern, d := range tenantPaths {
		if d == "asked" {
			asked = append(asked, pattern)
		}
	}
	require.ElementsMatch(t, asked, slices.Collect(maps.Keys(cases)))

	const part = "bytes=0-9"
	before := s.tenantPathRows(t, b)
	for pattern, c := range cases {
		for _, r := range []struct{ method, ranges string }{{http.MethodGet, ""}, {http.MethodGet, part}, {http.MethodHead, ""}} {
			foreign := c.ask(t, c.inA, r.method, c.own, r.ranges, "")
			assert.Equal(t, c.ask(t, c.inA, r.method, c.unknown, r.ranges, ""), foreign, "%s, asked by %s %s", pattern, r.method, r.ranges)
			if r.method == http.MethodGet {
				assert.Equal(t, c.refused, foreign.status, "%s: %s", pattern, foreign.body)
			}
		}
	}
	assert.Equal(t, before, s.tenantPathRows(t, b))

	for pattern, c := range cases {
		assert.Contains(t, c.ask(t, c.inB, http.MethodGet, c.own, "", c.served).body, c.served, "control: %s", pattern)
	}
	for _, pattern := range []string{"GET /api/recordings/{file}", "GET /api/exports/{id}"} {
		c := cases[pattern]
		assert.Equal(t, http.StatusOK, c.ask(t, c.inB, http.MethodHead, c.own, "", "").status, "control: HEAD of %s", pattern)
		assert.Contains(t, c.ask(t, c.inB, http.MethodGet, c.own, part, "").body, c.served, "control: a range of %s", pattern)
	}
}
