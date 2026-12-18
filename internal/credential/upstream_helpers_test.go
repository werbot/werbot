package credential_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

const (
	publicURL = "https://werbot.test"
	webURL    = "https://app.werbot.test"
)

// fakeResources is credential.MCPResources over a map.
type fakeResources map[uuid.UUID]credential.MCPUpstream

func (f fakeResources) MCPUpstream(_ context.Context, _, id uuid.UUID) (credential.MCPUpstream, error) {
	r, ok := f[id]
	if !ok {
		return r, apperr.ErrNotFound
	}
	return r, nil
}

func (f fakeResources) OAuthUpstreams(context.Context, uuid.UUID) ([]credential.MCPUpstream, error) {
	var out []credential.MCPUpstream
	for _, r := range f {
		if r.AuthMode == "oauth" {
			out = append(out, r)
		}
	}
	return out, nil
}

// fakeAccessible lists the same resources for everyone.
type fakeAccessible []uuid.UUID

func (f fakeAccessible) AccessibleResources(context.Context, uuid.UUID, uuid.UUID, netip.Addr, time.Time) ([]uuid.UUID, error) {
	return f, nil
}

// upEnv is an organization with a member, another member, the oauth
// resource jira behind an mcptest.AuthServer and its Upstream.
type upEnv struct {
	pool        *pgxpool.Pool
	sys         *pgxpool.Pool // werbot_system: test SQL
	url         string
	box         *secretbox.Box
	svc         *credential.Service
	as          *mcptest.AuthServer
	res         fakeResources
	org, jira   uuid.UUID
	user, other principal.Principal
	up          *credential.Upstream
}

func upSetup(t *testing.T) *upEnv {
	t.Helper()
	pool, dbURL := dbtest.New(t)
	org := dbtest.Org(t, pool)
	member := func() principal.Principal {
		return principal.Principal{UserID: dbtest.User(t, pool, org, "member"), OrgID: org, Role: "member", SessionID: uuid.New()}
	}
	e := &upEnv{pool: pool, sys: dbtest.SystemPool(t, pool), url: dbURL, box: box(t, key(7)), as: mcptest.NewAuthServer(t), org: org, user: member(), other: member()}
	e.svc = credential.New(pool, e.box)
	e.jira = dbtest.Resource(t, pool, org, "jira", nil)
	e.res = fakeResources{e.jira: {ID: e.jira, Name: "jira", URL: e.as.ResourceURL(), AuthMode: "oauth", Scopes: []string{"read", "write"}}}
	e.up = e.upstream(publicURL, e.as.Client())
	e.as.Set(func(c *mcptest.AuthConfig) { c.RedirectURIs = []string{webURL + "/api/mcp-upstream/callback"} }) // registered for werbot-app and the CIMD client
	return e
}

func (e *upEnv) upstream(public string, c *http.Client) *credential.Upstream {
	return credential.NewUpstream(e.svc, e.res, fakeAccessible(keys(e.res)), credential.UpstreamConfig{PublicURL: public, WebURL: webURL, HTTPClient: c})
}

func keys(m fakeResources) []uuid.UUID {
	var out []uuid.UUID
	for k := range m {
		out = append(out, k)
	}
	return out
}

func (e *upEnv) ctx(p principal.Principal) context.Context {
	return principal.With(context.Background(), p)
}

// authorize follows an authorize URL and returns the query of the redirect to the callback.
func (e *upEnv) authorize(t *testing.T, authorizeURL string) url.Values {
	t.Helper()
	c := *e.as.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := c.Get(authorizeURL)
	require.NoError(t, err)
	_ = res.Body.Close()
	require.Equal(t, http.StatusFound, res.StatusCode)
	loc, err := url.Parse(res.Header.Get("Location"))
	require.NoError(t, err)
	require.Equal(t, webURL+"/api/mcp-upstream/callback", loc.Scheme+"://"+loc.Host+loc.Path)
	return loc.Query()
}

// callback calls the callback handler as p (nil: no subject).
func (e *upEnv) callback(p *principal.Principal, q url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, webURL+"/api/mcp-upstream/callback?"+q.Encode(), nil)
	if p != nil {
		r = r.WithContext(principal.With(r.Context(), *p))
	}
	w := httptest.NewRecorder()
	e.up.CallbackHandler().ServeHTTP(w, r)
	return w
}

// connect runs Connect, the authorization and the callback for the member.
func (e *upEnv) connect(t *testing.T) {
	t.Helper()
	u, err := e.up.Connect(e.ctx(e.user), e.user, e.jira)
	require.NoError(t, err)
	w := e.callback(&e.user, e.authorize(t, u))
	require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
}

// rows counts the member's token rows for jira.
func (e *upEnv) rows(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, e.sys.QueryRow(context.Background(),
		"SELECT count(*) FROM mcp_upstream_token WHERE user_id = $1 AND resource_id = $2", e.user.UserID, e.jira).Scan(&n))
	return n
}

// expire sets the member's token to expire in expiresIn, last written a minute ago.
func (e *upEnv) expire(t *testing.T, expiresIn time.Duration) {
	t.Helper()
	_, err := e.sys.Exec(context.Background(),
		"UPDATE mcp_upstream_token SET expires_at = now() + make_interval(secs => $1), updated_at = now() - interval '1 minute'", expiresIn.Seconds())
	require.NoError(t, err)
}

// tokenRequests are the requests to /token so far.
func (e *upEnv) tokenRequests() []mcptest.Request {
	var out []mcptest.Request
	for _, r := range e.as.Requests() {
		if r.Path == "/token" {
			out = append(out, r)
		}
	}
	return out
}

// captureLogs sends the default slog logger to a buffer for the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// noTokens fails when s holds a token of the AuthServer.
func noTokens(t *testing.T, s, where string) {
	t.Helper()
	if strings.Contains(s, "mcptest-at-") || strings.Contains(s, "mcptest-rt-") {
		t.Fatal("a token value appears in " + where)
	}
}
