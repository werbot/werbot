package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/mcpremote"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

const resourceMetaPath = "/.well-known/oauth-protected-resource"

// TestServeMountsMCP: werbot server serves POST /mcp outside the API's
// authentication (no token: 401 naming the resource metadata), refuses
// other methods with 405, serves the protected resource metadata on both
// well-known paths and advertises CIMD in its AS metadata.
func TestServeMountsMCP(t *testing.T) {
	pool, _ := dbtest.New(t)
	cfg := config.Config{HTTPAddr: freeAddr(t)}
	startServe(t, cfg, pool, nil, nil, slog.New(slog.DiscardHandler))
	base := "http://" + cfg.HTTPAddr

	req, err := http.NewRequest(http.MethodPost, base+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode)
	assert.Contains(t, res.Header.Get("WWW-Authenticate"),
		`resource_metadata="`+testPublicURL+resourceMetaPath+`/mcp"`)

	res, err = http.Get(base + "/mcp")
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusMethodNotAllowed, res.StatusCode)
	assert.Equal(t, "POST", res.Header.Get("Allow"))

	for _, p := range []string{resourceMetaPath + "/mcp", resourceMetaPath} {
		var doc map[string]any
		res, err := http.Get(base + p)
		require.NoError(t, err)
		require.NoError(t, json.NewDecoder(res.Body).Decode(&doc), p)
		_ = res.Body.Close()
		assert.Equal(t, http.StatusOK, res.StatusCode, p)
		assert.Equal(t, testPublicURL+"/mcp", doc["resource"], p)
		assert.Equal(t, []any{testPublicURL}, doc["authorization_servers"], p)
		assert.Equal(t, []any{"mcp"}, doc["scopes_supported"], p)
	}

	var meta map[string]any
	res, err = http.Get(base + "/.well-known/oauth-authorization-server")
	require.NoError(t, err)
	require.NoError(t, json.NewDecoder(res.Body).Decode(&meta))
	_ = res.Body.Close()
	assert.Equal(t, true, meta["client_id_metadata_document_supported"], "URL clients are served")
	assert.Contains(t, meta["scopes_supported"], "mcp")

	// Without serveOpts.CIMDClient documents are fetched through safehttp:
	// a client_id on a loopback address is refused before any connection.
	var conns atomic.Int32
	doc := httptest.NewUnstartedServer(http.NotFoundHandler())
	doc.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			conns.Add(1)
		}
	}
	doc.StartTLS()
	defer doc.Close()
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err = noFollow.Get(authorizeURL(base, testPublicURL, doc.URL+"/cimd.json"))
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.NotEqual(t, http.StatusFound, res.StatusCode, "no consent for a client whose document was not fetched")
	assert.Zero(t, conns.Load(), "the document fetch reached a loopback address")
}

// newServices registers the CIMD cache GC on the River client.
func TestServicesRegisterClientMetadataGC(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	assert.True(t, s.d.Jobs.PeriodicJobs().RemoveByID("oauth_client_metadata.gc"))
}

// withMCP hands exactly /mcp to the endpoint: such a request never reaches
// the inner handler (identity.Middleware and agentRoutes), and every other
// path, /mcpx and /mcp/ included, never reaches the endpoint.
func TestMCPMountOutsideIdentity(t *testing.T) {
	var got []string
	h := withMCP(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { got = append(got, "mcp") }),
		http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = append(got, "inner "+r.URL.Path) }))
	for _, p := range []string{"/mcp", "/mcpx", "/mcp/", "/werbot.v1.AgentService/GetRun"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, p, nil))
	}
	assert.Equal(t, []string{"mcp", "inner /mcpx", "inner /mcp/", "inner /werbot.v1.AgentService/GetRun"}, got)
}

// The client domains of the CIMD resolver are the organization's settings;
// a failed settings read refuses every URL client (fail closed), never
// lets any through.
func TestCIMDDomainsFailClosed(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	ctx := context.Background()
	ids := identity.New(pool, nil, identity.Config{})
	r := oauth.NewCIMDResolver(pool, http.DefaultClient, mcpDomains(ids))
	const client = "https://app.example.com/cimd.json"
	require.NoError(t, r.Allowed(ctx, f.OrgID, client), "no domains: any client")

	_, err := sys.Exec(ctx, "UPDATE org_setting SET mcp_allowed_client_domains = '{example.com}' WHERE org_id = $1", f.OrgID)
	require.NoError(t, err)
	require.NoError(t, r.Allowed(ctx, f.OrgID, client), "a subdomain of a listed domain")
	require.Error(t, r.Allowed(ctx, f.OrgID, "https://evil.test/cimd.json"), "a domain off the list")

	unread := uuid.New() // no settings row: the read fails
	_, err = mcpDomains(ids)(ctx, unread)
	require.Error(t, err)
	require.Error(t, r.Allowed(ctx, unread, client), "a failed settings read refuses the client")
}

// mcpRuns starts the run of a client session with its sponsor's role; a
// sponsor no longer in the organization gets no run info.
func TestMCPRunsRole(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	f := dbtest.Seed(t, s.pool)
	ctx := context.Background()
	agent := dbtest.Agent(t, s.pool, f.OrgID, f.MemberID, "claude")
	session := f.MCPSession(t, s.pool, f.MemberID, agent)
	runs := mcpRuns{s.d.Agents, s.d.Identity}

	info, err := runs.RunForSession(ctx, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	assert.Equal(t, "member", info.Role, "a new run: the role from identity")
	assert.NotEqual(t, uuid.Nil, info.RunID)
	_, err = s.sys.Exec(ctx, "UPDATE membership SET role = 'admin' WHERE org_id = $1 AND user_id = $2", f.OrgID, f.MemberID)
	require.NoError(t, err)
	live, err := runs.RunForSession(ctx, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	assert.Equal(t, mcpremote.RunInfo{RunID: info.RunID, Role: "admin"}, live, "the live run's read carries the current role")

	_, err = s.sys.Exec(ctx, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", f.OrgID, f.MemberID)
	require.NoError(t, err)
	_, err = runs.RunForSession(ctx, f.OrgID, session, "claude-code")
	require.Error(t, err)
}
