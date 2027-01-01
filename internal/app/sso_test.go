package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// ssoConnector is a module connector listing the IdP idp in every
// organization. Kind "saml": Begin records the id and redirects to the IdP,
// Finish vouches for the owner of ownerSetup. Other kinds have no redirect
// login.
type ssoConnector struct {
	kind    string
	feature sdk.Feature
	idp     uuid.UUID
	pool    *pgxpool.Pool
	sys     *pgxpool.Pool // raw test SQL runs as werbot_system
	mu      sync.Mutex
	begun   []uuid.UUID
}

func (c *ssoConnector) Kind() string         { return c.kind }
func (c *ssoConnector) Feature() sdk.Feature { return c.feature }
func (c *ssoConnector) List(context.Context, uuid.UUID) ([]sdk.IdPInfo, error) {
	return []sdk.IdPInfo{{ID: c.idp, Name: "Corp " + c.kind}}, nil
}
func (c *ssoConnector) Begin(_ context.Context, id uuid.UUID, w http.ResponseWriter, r *http.Request) error {
	if c.kind != "saml" {
		return sdk.ErrNotSupported
	}
	c.mu.Lock()
	c.begun = append(c.begun, id)
	c.mu.Unlock()
	http.Redirect(w, r, "https://idp.test/sso", http.StatusFound)
	return nil
}
func (c *ssoConnector) Finish(ctx context.Context, _ *http.Request) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	var org uuid.UUID
	err := c.sys.QueryRow(ctx, "SELECT id FROM organization").Scan(&org)
	ref := sdk.IdPRef{OrgID: org, IdPID: c.idp,
		Lookup: func(context.Context, string) (uuid.UUID, bool, error) { return uuid.Nil, false, nil },
		Link:   func(context.Context, pgx.Tx, uuid.UUID, string) error { return nil }}
	return ref, sdk.ExternalIdentity{Subject: "sub-owner", Email: ownerSetup.GetEmail(), EmailVerified: true}, err
}
func (c *ssoConnector) Password(context.Context, uuid.UUID, string, string) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	return sdk.IdPRef{}, sdk.ExternalIdentity{}, sdk.ErrNotSupported
}
func (c *ssoConnector) Recheck(context.Context, uuid.UUID, string) (sdk.RecheckResult, error) {
	return sdk.RecheckResult{}, sdk.ErrNotSupported
}
func (c *ssoConnector) StaleLinks(context.Context, time.Duration, int) ([]sdk.ExternalLink, error) {
	return nil, nil
}

// begins is a copy of the ids Begin got.
func (c *ssoConnector) begins() []uuid.UUID {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]uuid.UUID(nil), c.begun...)
}

// TestSSOStart runs a module connector through serve: the module host gets
// the identity service, the connector registry and the web URL, and the
// /api/sso/ routes, the login list and the license gate reach the connector.
func TestSSOStart(t *testing.T) {
	pool, _ := dbtest.New(t)
	saml := &ssoConnector{kind: "saml", feature: sdk.FeatureSAML, idp: uuid.New(), pool: pool, sys: dbtest.SystemPool(t, pool)}
	nosup := &ssoConnector{kind: "ssonosup", feature: sdk.FeatureLDAP, idp: uuid.New(), pool: pool, sys: dbtest.SystemPool(t, pool)}
	var host sdk.Host
	mods := []sdk.Module{{Name: "ssotest", Features: []sdk.Feature{sdk.FeatureSAML, sdk.FeatureLDAP},
		Init: func(_ context.Context, h sdk.Host) error {
			host = h
			h.AddAuthConnector(saml)
			h.AddAuthConnector(nosup)
			return nil
		}}}
	storeLicense(t, pool, []string{"ldap"}, time.Now().AddDate(1, 0, 0)) // the module runs, saml is not granted
	cfg := config.Config{HTTPAddr: freeAddr(t), WebEmbedded: true}
	startServeKeys(t, cfg, pool, mods, fstest.MapFS{}, slog.New(slog.DiscardHandler), testLicenseKeys)
	base := "http://" + cfg.HTTPAddr
	hc, _ := jarClient(t, http.DefaultTransport)
	_, err := werbotv1connect.NewAuthServiceClient(hc, base).Setup(context.Background(), connect.NewRequest(ownerSetup))
	require.NoError(t, err)

	assert.Equal(t, testPublicURL, host.WebURL())
	require.NotNil(t, host.Identity())
	browser := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string) ssoReply {
		t.Helper()
		res, err := browser.Get(base + path) //nolint:noctx // loopback test server
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		return ssoReply{code: res.StatusCode, location: res.Header.Get("Location"), body: string(body), cookies: res.Cookies()}
	}
	start := "/api/sso/saml/" + saml.idp.String() + "/start?next=/activity/requests"

	res := get(start)
	assert.Equal(t, http.StatusForbidden, res.code, "saml not granted")
	assert.Equal(t, "feature not licensed\n", res.body)
	assert.Equal(t, http.StatusNotFound, get("/api/sso/nope/"+saml.idp.String()+"/start").code, "unknown kind")
	assert.Equal(t, http.StatusNotFound, get("/api/sso/ssonosup/"+nosup.idp.String()+"/start").code, "no redirect login")
	res = get("/api/sso/saml/callback")
	assert.Equal(t, "/login?error=sso", res.location, "callback without the grant")
	assert.Empty(t, saml.begins(), "the unlicensed connector is never called")
	assert.Equal(t, []string{"Corp ssonosup ssonosup"}, loginList(t, base), "an unlicensed connector is hidden")

	storeLicense(t, pool, []string{"saml", "ldap"}, time.Now().AddDate(1, 0, 0))
	require.Eventually(t, func() bool { return get(start).code == http.StatusFound }, 5*time.Second, 50*time.Millisecond)
	res = get(start)
	assert.Equal(t, "https://idp.test/sso", res.location)
	assert.Equal(t, saml.idp, saml.begins()[len(saml.begins())-1])
	require.Len(t, res.cookies, 1)
	assert.Equal(t, "werbot_sso_next", res.cookies[0].Name)
	assert.Equal(t, []string{"Corp saml saml", "Corp ssonosup ssonosup"}, loginList(t, base))
	res = get("/api/sso/saml/callback")
	assert.Equal(t, http.StatusFound, res.code)
	assert.Equal(t, "/", res.location)
	require.Len(t, res.cookies, 2, "the next cookie is spent, the session set")
	assert.Equal(t, "__Host-werbot_session", res.cookies[1].Name, "the identity service opened the session")
	assert.Equal(t, 1, samlLogins(t, pool))
}

// ssoReply is what TestSSOStart reads of a response.
type ssoReply struct {
	code           int
	location, body string
	cookies        []*http.Cookie
}

// loginList is "<name> <kind>" of every IdP the public login list of base
// offers.
func loginList(t *testing.T, base string) []string {
	t.Helper()
	res, err := werbotv1connect.NewAuthServiceClient(http.DefaultClient, base).ListIdentityProviders(context.Background(),
		connect.NewRequest(&werbotv1.AuthServiceListIdentityProvidersRequest{}))
	require.NoError(t, err)
	var out []string
	for _, p := range res.Msg.GetProviders() {
		out = append(out, p.GetName()+" "+p.GetKind())
	}
	return out
}

// samlLogins counts the auth.login events of saml logins.
func samlLogins(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	sys := dbtest.SystemPool(t, pool)
	var n int
	require.NoError(t, sys.QueryRow(context.Background(),
		"SELECT count(*) FROM audit_event WHERE action = 'auth.login' AND data->>'method' = 'saml'").Scan(&n))
	return n
}
