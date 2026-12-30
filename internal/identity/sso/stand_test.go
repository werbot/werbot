package sso

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oidclogin"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/sdk"
)

// connector is a saml AuthConnector: Begin records the id and redirects to
// the IdP, or answers beginErr; Finish answers finish.
type connector struct {
	begun    []uuid.UUID
	beginErr error
	finish   func(r *http.Request) (identity.IdPRef, identity.ExternalIdentity, error)
}

func (c *connector) Kind() string         { return "saml" }
func (c *connector) Feature() sdk.Feature { return sdk.FeatureSAML }
func (c *connector) List(context.Context, uuid.UUID) ([]sdk.IdPInfo, error) {
	return nil, nil
}
func (c *connector) Begin(_ context.Context, id uuid.UUID, w http.ResponseWriter, r *http.Request) error {
	c.begun = append(c.begun, id)
	if c.beginErr != nil {
		return c.beginErr
	}
	http.Redirect(w, r, "https://idp.test/sso", http.StatusFound)
	return nil
}
func (c *connector) Finish(_ context.Context, r *http.Request) (identity.IdPRef, identity.ExternalIdentity, error) {
	return c.finish(r)
}
func (c *connector) Password(context.Context, uuid.UUID, string, string) (identity.IdPRef, identity.ExternalIdentity, error) {
	return identity.IdPRef{}, identity.ExternalIdentity{}, sdk.ErrNotSupported
}
func (c *connector) Recheck(context.Context, uuid.UUID, string) (sdk.RecheckResult, error) {
	return sdk.RecheckResult{}, sdk.ErrNotSupported
}
func (c *connector) StaleLinks(context.Context, time.Duration, int) ([]sdk.ExternalLink, error) {
	return nil, nil
}

// stand is the /api/sso/ routes of one saml connector; bob@example.com is a
// member of org, the IdP is idp.
type stand struct {
	t    *testing.T
	app  *pgxpool.Pool // werbot_app: for a Service or a limiter of the test
	pool *pgxpool.Pool // werbot_system: raw SQL
	svc  *identity.Service
	box  *secretbox.Box
	conn *connector
	srv  *httptest.Server
	org  uuid.UUID
	bob  uuid.UUID
	idp  uuid.UUID
}

// newStand serves the routes with an https web URL or an http one; the connector
// vouches for email (verified) when the form value SAMLResponse starts with "ok".
func newStand(t *testing.T, secure bool, email string) *stand {
	t.Helper()
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	box, err := secretbox.New(bytes.Repeat([]byte{7}, 32), nil)
	require.NoError(t, err)
	s := &stand{t: t, app: app, pool: pool, box: box, conn: &connector{}, org: dbtest.Org(t, pool), idp: uuid.New()}
	s.bob = dbtest.User(t, pool, s.org, principal.RoleMember)
	_, err = pool.Exec(context.Background(), "UPDATE users SET email = 'bob@example.com' WHERE id = $1", s.bob)
	require.NoError(t, err)
	conns := identity.NewConnectors()
	require.NoError(t, conns.Add(s.conn))
	s.svc = identity.New(app, &dbtest.Mails{}, identity.Config{WebURL: "https://werbot.test", Box: box, Connectors: conns})
	s.conn.finish = func(r *http.Request) (identity.IdPRef, identity.ExternalIdentity, error) {
		if !strings.HasPrefix(r.FormValue("SAMLResponse"), "ok") {
			return identity.IdPRef{}, identity.ExternalIdentity{}, sdk.ErrInvalidCredentials
		}
		return s.ref(), identity.ExternalIdentity{Subject: "sub-bob", Email: email, EmailVerified: true}, nil
	}
	webURL := "http://werbot.test"
	if secure {
		webURL = "https://werbot.test"
	}
	cfg := oidclogin.Config{WebURL: webURL,
		HashKey: bytes.Repeat([]byte{1}, 32), BlockKey: bytes.Repeat([]byte{2}, 32)}
	s.srv = httptest.NewServer(Handler(s.svc, app, cfg))
	t.Cleanup(s.srv.Close)
	return s
}

// ref is the IdPRef the connector answers: a foreign kind and a form login,
// which the core replaces; no link exists yet.
func (s *stand) ref() identity.IdPRef {
	return identity.IdPRef{OrgID: s.org, IdPID: s.idp, Kind: "oidc", Password: true,
		Lookup: func(context.Context, string) (uuid.UUID, bool, error) { return uuid.Nil, false, nil },
		Link:   func(context.Context, pgx.Tx, uuid.UUID, string) error { return nil }}
}

// browser keeps cookies and stops at every redirect.
func (s *stand) browser() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// reply is what a test reads of a response.
type reply struct {
	StatusCode     int
	Location, Body string
	Cookies        []*http.Cookie
}

func (s *stand) do(c *http.Client, req *http.Request) reply {
	s.t.Helper()
	res, err := c.Do(req)
	require.NoError(s.t, err)
	body, err := io.ReadAll(res.Body)
	require.NoError(s.t, err)
	require.NoError(s.t, res.Body.Close())
	return reply{StatusCode: res.StatusCode, Location: res.Header.Get("Location"), Body: string(body), Cookies: res.Cookies()}
}

func (s *stand) start(c *http.Client, next string) reply {
	s.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		s.srv.URL+"/api/sso/saml/"+s.idp.String()+"/start?next="+url.QueryEscape(next), http.NoBody)
	require.NoError(s.t, err)
	return s.do(c, req)
}

// callback posts the form SAMLResponse=value as the IdP's browser does.
func (s *stand) callback(c *http.Client, value string) reply {
	s.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, s.srv.URL+"/api/sso/saml/callback",
		strings.NewReader(url.Values{"SAMLResponse": {value}}.Encode()))
	require.NoError(s.t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return s.do(c, req)
}

// session is the principal of the session cookie res sets; ok is false without one.
func (s *stand) session(res reply) (p principal.Principal, ok bool) {
	s.t.Helper()
	for _, c := range res.Cookies {
		if c.Name == "werbot_session" && c.Value != "" {
			p, err := s.svc.AuthenticateSession(context.Background(), c.Value)
			require.NoError(s.t, err)
			return p, true
		}
	}
	return p, false
}

func (s *stand) count(query string) int {
	s.t.Helper()
	var n int
	require.NoError(s.t, s.pool.QueryRow(context.Background(), query).Scan(&n))
	return n
}
