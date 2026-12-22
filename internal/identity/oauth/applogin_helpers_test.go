package oauth_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

const (
	testAppRedirect = testAppOrigin + "/login/cb"
	appLoginPage    = testWebURL + "/apps/authorize"
)

// accessCall is one question for Access.
type accessCall struct {
	org, user, resource uuid.UUID
	ip                  netip.Addr
}

// loginApps is fakeApps with a list of the users who may open the applications.
type loginApps struct {
	fakeApps
	mu      sync.Mutex
	allowed map[uuid.UUID]bool
	err     error           // of Access, instead of an answer
	barrier *sync.WaitGroup // Access waits until all of its callers are there
	calls   []accessCall
}

func (a *loginApps) Access(_ context.Context, orgID, userID, resourceID uuid.UUID, ip netip.Addr) error {
	if a.barrier != nil {
		a.barrier.Done()
		a.barrier.Wait()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, accessCall{orgID, userID, resourceID, ip})
	switch {
	case a.err != nil:
		return a.err
	case !a.allowed[userID]:
		return apperr.ErrNotFound
	}
	return nil
}

// Claims are none: a login is not about them.
func (*loginApps) Claims(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (map[string]any, error) {
	return nil, nil
}

// loginStand is a provider that serves werbot-cli, the URL client of doc and
// application clients. site is an application of fx that the member may open;
// client is its client, with testAppRedirect and PKCE.
type loginStand struct {
	cimdStand
	apps   *loginApps
	site   uuid.UUID
	client string
}

func newLoginStand(t *testing.T) loginStand {
	t.Helper()
	return newLoginStandWith(t, func(pool *pgxpool.Pool) oauth.Users { return dbUsers{pool} })
}

// newLoginStandWith is newLoginStand whose provider asks users about members.
func newLoginStandWith(t *testing.T, users func(*pgxpool.Pool) oauth.Users) loginStand {
	t.Helper()
	pool, _ := dbtest.New(t)
	fx := dbtest.Seed(t, pool)
	apps := &loginApps{allowed: map[uuid.UUID]bool{fx.MemberID: true}}
	apps.byID = map[uuid.UUID]fakeApp{fx.ResourceID: {org: fx.OrgID, app: oauth.App{Origin: testAppOrigin, RedirectPath: "/", PKCE: true}}}
	keys, doc, agents := loadKeys(t, pool), cimdServer(t, validDoc, nil), newAgents(time.Hour)
	agents.agentID = dbtest.Agent(t, pool, fx.OrgID, fx.MemberID, "claude-code")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	issuer := "http://" + ln.Addr().String()
	p, err := oauth.New(pool, keys, users(pool), agents, oauth.Config{Issuer: issuer, WebURL: testWebURL,
		MCPResource: issuer + "/mcp", Clients: doc.resolver(pool), Apps: apps, Box: testBox(t)})
	require.NoError(t, err)
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: clientip.Middleware(nil)(p.Handler())}} //nolint:gosec // test server
	srv.Start()
	t.Cleanup(srv.Close)

	s := loginStand{cimdStand: cimdStand{stand: stand{p: p, keys: keys, pool: pool, srv: srv, fx: fx}, doc: doc, resource: issuer + "/mcp", agents: agents},
		apps: apps, site: fx.ResourceID}
	s.client = s.setClient(t, fx, s.site, true, testAppRedirect)
	return s
}

// setClient creates or changes the client of an application as the admin of
// fx and returns its client_id.
func (s loginStand) setClient(t *testing.T, fx dbtest.Fixture, resource uuid.UUID, pkce bool, uris ...string) string {
	t.Helper()
	res, err := oauth.NewAppClientHandler(s.p).SetOIDCClient(admin(t, fx),
		connect.NewRequest(&werbotv1.SetOIDCClientRequest{ResourceId: resource.String(), RedirectUris: uris, Pkce: &pkce}))
	require.NoError(t, err)
	return res.Msg.GetClient().GetClientId()
}

// moveApp changes the address of the application; err: it has none.
func (s loginStand) moveApp(origin string, err error) {
	a := s.apps.byID[s.site]
	a.app.Origin, a.err = origin, err
	s.apps.byID[s.site] = a
}

// appURL is an authorization request of the client with an S256 challenge;
// extra overrides (an empty slice deletes a parameter).
func (s loginStand) appURL(challenge string, extra url.Values) string {
	q := url.Values{
		"client_id": {s.client}, "response_type": {"code"}, "scope": {"openid email profile groups"}, "redirect_uri": {testAppRedirect},
		"state": {"st-1"}, "nonce": {"n-1"}, "code_challenge": {challenge}, "code_challenge_method": {"S256"},
	}
	for k, v := range extra {
		if len(v) == 0 {
			q.Del(k)
			continue
		}
		q[k] = v
	}
	return s.srv.URL + "/oauth/authorize?" + q.Encode()
}

// noPKCE deletes the challenge of appURL.
var noPKCE = url.Values{"code_challenge": {}, "code_challenge_method": {}}

// start begins a login and returns the request id from the login page's URL.
func (s loginStand) start(t *testing.T, extra url.Values) uuid.UUID {
	t.Helper()
	_, challenge := pkce()
	code, loc := location(t, s.appURL(challenge, extra))
	require.Equal(t, http.StatusFound, code)
	require.Equal(t, appLoginPage, loc.Scheme+"://"+loc.Host+loc.Path, loc.Query().Get("error"))
	id, err := uuid.Parse(loc.Query().Get("id"))
	require.NoError(t, err)
	return id
}

// refused asserts that an authorization request gets status and no redirect,
// and that nothing was stored.
func (s loginStand) refused(t *testing.T, name, u string) {
	t.Helper()
	before := s.requests(t)
	code, loc := location(t, u)
	require.Equal(t, http.StatusBadRequest, code, name)
	require.Empty(t, loc.String(), name)
	require.Equal(t, before, s.requests(t), name)
}

// requests counts the stored authorization requests.
func (s loginStand) requests(t *testing.T) (n int) {
	t.Helper()
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT count(*) FROM oauth_auth_request").Scan(&n))
	return n
}

// browserOf is a browser session of userID in the organization of fx.
func browserOf(fx dbtest.Fixture, userID uuid.UUID) principal.Principal {
	p := cookieAs(fx, userID)
	p.SessionID = uuid.New()
	return p
}

// approve calls ApproveAppAuthRequest as p from 127.0.0.1.
func (s loginStand) approve(t *testing.T, p principal.Principal, id uuid.UUID) (string, error) {
	t.Helper()
	_, h := werbotv1connect.NewOAuthConsentServiceHandler(oauth.NewConsentHandler(s.p))
	srv := httptest.NewServer(clientip.Middleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(principal.With(r.Context(), p)))
	})))
	defer srv.Close()
	res, err := werbotv1connect.NewOAuthConsentServiceClient(srv.Client(), srv.URL).
		ApproveAppAuthRequest(t.Context(), connect.NewRequest(&werbotv1.ApproveAppAuthRequestRequest{Id: id.String()}))
	if err != nil {
		return "", err
	}
	return res.Msg.GetRedirectUrl(), nil
}

// follow GETs a callback URL of the web UI on srv, with whatever proof it
// has: status and Location.
func (s loginStand) follow(t *testing.T, redirectURL string) (int, *url.URL) {
	t.Helper()
	rest, ok := strings.CutPrefix(redirectURL, testWebURL+"/oauth/authorize/callback?id=")
	require.True(t, ok, "not a callback of the web UI")
	return location(t, s.srv.URL+"/oauth/authorize/callback?id="+rest)
}

// state is what became of request id: pending, ended, approved or code.
func (s loginStand) state(t *testing.T, id uuid.UUID) (state string) {
	t.Helper()
	require.NoError(t, s.pool.QueryRow(t.Context(), `SELECT CASE WHEN code_hash IS NOT NULL THEN 'code' WHEN user_id IS NOT NULL THEN 'approved'
		WHEN expires_at <= now() THEN 'ended' ELSE 'pending' END FROM oauth_auth_request WHERE id = $1`, id).Scan(&state))
	return state
}

// logins counts the audited application logins.
func (s loginStand) logins(t *testing.T) (n int) {
	t.Helper()
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT count(*) FROM audit_event WHERE action = 'idp.oidc.login'").Scan(&n))
	return n
}
