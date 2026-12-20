package oauth_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

const (
	testWebURL   = "https://ui.werbot.test"
	testRedirect = "http://127.0.0.1:53111/callback"
)

func testBox(t *testing.T) *secretbox.Box {
	t.Helper()
	box, err := secretbox.New(bytes.Repeat([]byte{7}, 32), nil)
	require.NoError(t, err)
	return box
}

// serveProvider starts one more provider on pool, behind clientip like the
// server. Its issuer is its own URL unless issuer is set (another replica);
// agents nil serves no token exchange.
func serveProvider(t *testing.T, pool *pgxpool.Pool, keys *oauth.Keys, agents oauth.Agents, issuer string) (*oauth.Provider, *httptest.Server) {
	t.Helper()
	return serveWith(t, pool, keys, agents, issuer, nil)
}

// serveWith is serveProvider that also serves the URL clients of clients
// (nil: werbot-cli only) for the resource <issuer>/mcp.
func serveWith(t *testing.T, pool *pgxpool.Pool, keys *oauth.Keys, agents oauth.Agents, issuer string, clients oauth.ClientResolver) (*oauth.Provider, *httptest.Server) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	if issuer == "" {
		issuer = "http://" + ln.Addr().String()
	}
	cfg := oauth.Config{Issuer: issuer, WebURL: testWebURL, EndSessionRuns: endRunsOf}
	if clients != nil {
		cfg.MCPResource, cfg.Clients = issuer+"/mcp", clients
	}
	p, err := oauth.New(pool, keys, dbUsers{pool}, agents, cfg)
	require.NoError(t, err)
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: clientip.Middleware(nil)(p.Handler())}} //nolint:gosec // test server
	srv.Start()
	t.Cleanup(srv.Close)
	return p, srv
}

// endRunsOf is Config.EndSessionRuns as agentic.EndSessionRuns does it,
// without its audit: the runs of the revoked sessions end with the revoke
// reason, so a test reads which revoke ended them.
func endRunsOf(ctx context.Context, tx pgx.Tx, ids []uuid.UUID, revokeReason string) error {
	_, err := tx.Exec(ctx, `UPDATE agent_run SET status = 'ended', ended_at = now(), end_reason = $2
		WHERE cli_session_id = ANY($1) AND status <> 'ended'`, ids, revokeReason)
	return err
}

// sessionRun links a running agent run to the one cli_session of s, as an
// MCP client session's run is, and returns it.
func sessionRun(t *testing.T, s stand) uuid.UUID {
	t.Helper()
	run := dbtest.AgentRun(t, s.pool, s.fx.OrgID, dbtest.Agent(t, s.pool, s.fx.OrgID, s.fx.MemberID, "claude"), 10, 1)
	exec(t, s, "UPDATE agent_run SET cli_session_id = (SELECT id FROM cli_session) WHERE id = $1", run)
	return run
}

// runEnd is the end_reason of run, "" while it runs.
func runEnd(t *testing.T, s stand, run uuid.UUID) (reason string) {
	t.Helper()
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT coalesce(end_reason, '') FROM agent_run WHERE id = $1", run).Scan(&reason))
	return reason
}

// stand is a provider with a seeded organization; key is the signing key of keys.
type stand struct {
	p    *oauth.Provider
	keys *oauth.Keys
	key  *oauth.SigningKey
	app  *pgxpool.Pool // werbot_app: for a provider of the test
	pool *pgxpool.Pool // werbot_system: raw SQL
	srv  *httptest.Server
	fx   dbtest.Fixture
}

func newStand(t *testing.T) stand {
	t.Helper()
	return newAgentStand(t, nil)
}

// newAgentStand is a stand whose provider exchanges tokens through agents.
func newAgentStand(t *testing.T, agents oauth.Agents) stand {
	t.Helper()
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	keys := loadKeys(t, app)
	p, srv := serveProvider(t, app, keys, agents, "")
	return stand{p: p, keys: keys, key: keys.Signing(time.Now()), app: app, pool: pool, srv: srv, fx: seedFixture(t, pool)}
}

// loadKeys creates the built-in signing key of pool (testBox) once and loads it.
func loadKeys(t *testing.T, pool *pgxpool.Pool) *oauth.Keys {
	t.Helper()
	require.NoError(t, oauth.EnsureSigningKey(context.Background(), pool, testBox(t)))
	keys, err := oauth.LoadKeys(context.Background(), pool, testBox(t), nil)
	require.NoError(t, err)
	return keys
}

// dbUsers is oauth.Users over the membership table (*identity.Service in the
// server), read in the organization as Service.Membership does.
type dbUsers struct{ pool *pgxpool.Pool }

func (u dbUsers) Membership(ctx context.Context, orgID, userID uuid.UUID) (string, error) {
	var role string
	err := dbx.ReadInOrg(u.pool, orgID, userID, func(rd *dbx.Read) error {
		return rd.QueryRow(ctx, "SELECT role FROM membership WHERE org_id = $1 AND user_id = $2", orgID, userID).Scan(&role)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", apperr.ErrNotFound
	}
	return role, err
}

// seedFixture is dbtest.Seed whose users are signed in: the id of a user is
// also the id of the browser session (cookieAs).
func seedFixture(t *testing.T, pool *pgxpool.Pool) dbtest.Fixture {
	t.Helper()
	fx := dbtest.Seed(t, pool)
	_, err := pool.Exec(context.Background(), `INSERT INTO user_session (id, token_hash, user_id, org_id, expires_at)
		SELECT user_id, uuid_send(user_id), user_id, org_id, now() + interval '1 day' FROM membership`)
	require.NoError(t, err)
	return fx
}

// cookieAs is the browser (cookie) principal of userID, a user of fx.
func cookieAs(fx dbtest.Fixture, userID uuid.UUID) principal.Principal {
	p := fx.Principal(userID)
	p.AuthMethod, p.SessionID = principal.AuthMethodCookie, userID
	return p
}

// pkce returns a code verifier and its S256 challenge.
func pkce() (verifier, challenge string) {
	verifier = rand.Text() + rand.Text()
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func authorizeURL(srv *httptest.Server, redirectURI, challenge string, extra url.Values) string {
	q := url.Values{
		"client_id": {oauth.ClientCLI}, "response_type": {"code"}, "scope": {"openid offline_access"},
		"redirect_uri": {redirectURI}, "state": {"st-1"}, "code_challenge": {challenge}, "code_challenge_method": {"S256"},
	}
	for k, v := range extra {
		q[k] = v
	}
	return srv.URL + "/oauth/authorize?" + q.Encode()
}

// noRedirect does not follow redirects, so tests see each Location.
var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// location GETs u without following redirects: status and Location.
func location(t *testing.T, u string) (int, *url.URL) {
	t.Helper()
	res, err := noRedirect.Get(u)
	require.NoError(t, err)
	_ = res.Body.Close()
	loc, err := url.Parse(res.Header.Get("Location"))
	require.NoError(t, err)
	return res.StatusCode, loc
}

// authorize starts a loopback request on srv and returns its id from the consent URL.
func authorize(t *testing.T, srv *httptest.Server, challenge string, extra url.Values) uuid.UUID {
	t.Helper()
	code, loc := location(t, authorizeURL(srv, testRedirect, challenge, extra))
	require.Equal(t, http.StatusFound, code)
	require.Equal(t, testWebURL+"/cli/authorize", loc.Scheme+"://"+loc.Host+loc.Path)
	id, err := uuid.Parse(loc.Query().Get("id"))
	require.NoError(t, err)
	return id
}

// callback follows a consent redirect_url (on WebURL) on srv: the loopback redirect.
func callback(t *testing.T, srv *httptest.Server, redirectURL string) *url.URL {
	t.Helper()
	require.True(t, strings.HasPrefix(redirectURL, testWebURL+"/oauth/authorize/callback?id="), redirectURL)
	code, loc := location(t, srv.URL+strings.TrimPrefix(redirectURL, testWebURL))
	require.Equal(t, http.StatusFound, code)
	return loc
}

// login runs authorize, consent by userID and the callback; it returns the code and verifier.
func login(t *testing.T, s stand, userID uuid.UUID) (code, verifier string) {
	t.Helper()
	verifier, challenge := pkce()
	id := authorize(t, s.srv, challenge, url.Values{"werbot_hostname": {"laptop-1"}})
	redirect, err := s.p.ApproveAuthRequest(context.Background(), cookieAs(s.fx, userID), id)
	require.NoError(t, err)
	loc := callback(t, s.srv, redirect)
	require.Empty(t, loc.Query().Get("error"))
	return loc.Query().Get("code"), verifier
}

type tokenResponse struct {
	Status       int    `json:"-"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Error        string `json:"error"`
}

func exchangeCode(t *testing.T, srv *httptest.Server, code, verifier, redirectURI string) tokenResponse {
	t.Helper()
	res, err := http.PostForm(srv.URL+"/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "client_id": {oauth.ClientCLI}, "code": {code},
		"code_verifier": {verifier}, "redirect_uri": {redirectURI},
	})
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	tr := tokenResponse{Status: res.StatusCode}
	require.NoError(t, json.NewDecoder(res.Body).Decode(&tr))
	return tr
}

func getJSON(t *testing.T, url string) (body []byte, doc map[string]any) {
	t.Helper()
	res, err := http.Get(url) //nolint:gosec // loopback test server
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	require.Equal(t, http.StatusOK, res.StatusCode, url)
	require.NoError(t, json.NewDecoder(res.Body).Decode(&doc))
	body, err = json.Marshal(doc)
	require.NoError(t, err)
	return body, doc
}
