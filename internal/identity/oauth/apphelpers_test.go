package oauth_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

const (
	testIssuer    = "https://werbot.example.test"
	testAppOrigin = "https://grafana.apps.example.test"
	testAdminIP   = "192.0.2.7"
)

// fakeApp is an application of org, or the error its lookup gives.
type fakeApp struct {
	org uuid.UUID
	app oauth.App
	err error
}

// fakeApps is oauth.Apps by resource; a resource of another organization is
// ErrNotFound unless trusting. It serves only App.
type fakeApps struct {
	oauth.Apps
	byID     map[uuid.UUID]fakeApp
	trusting bool
}

func (f *fakeApps) App(_ context.Context, orgID, resourceID uuid.UUID) (oauth.App, error) {
	a, ok := f.byID[resourceID]
	if !ok || (a.org != orgID && !f.trusting) {
		return oauth.App{}, apperr.ErrNotFound
	}
	return a.app, a.err
}

// appStand is a provider that serves application clients: site is the
// application of fx at testAppOrigin, with PKCE by default.
type appStand struct {
	app  *pgxpool.Pool // werbot_app: what the server uses
	pool *pgxpool.Pool // werbot_system: raw SQL
	h    *oauth.AppClientHandler
	apps *fakeApps
	fx   dbtest.Fixture
	site uuid.UUID
}

// appKeys are the organization keys of a server on pool (testBox).
func appKeys(t *testing.T, pool *pgxpool.Pool) *orgkey.Keys {
	t.Helper()
	keys, err := orgkey.New(t.Context(), pool, testBox(t))
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	return keys
}

func newAppStand(t *testing.T) appStand {
	t.Helper()
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	fx := dbtest.Seed(t, pool)
	s := appStand{app: app, pool: pool, fx: fx, site: fx.ResourceID, apps: &fakeApps{byID: map[uuid.UUID]fakeApp{
		fx.ResourceID: {org: fx.OrgID, app: oauth.App{Origin: testAppOrigin, RedirectPath: "/", PKCE: true}},
	}}}
	p, err := oauth.New(app, loadKeys(t, app), dbUsers{app}, nil,
		oauth.Config{Issuer: testIssuer, WebURL: testWebURL, Apps: s.apps, AppKeys: appKeys(t, app)})
	require.NoError(t, err)
	s.h = oauth.NewAppClientHandler(p)
	return s
}

// addApp inserts one more application of fx and returns its resource.
func (s appStand) addApp(t *testing.T, fx dbtest.Fixture, app oauth.App, err error) uuid.UUID {
	t.Helper()
	id := dbtest.Resource(t, s.pool, fx.OrgID, uuid.NewString(), nil)
	s.apps.byID[id] = fakeApp{org: fx.OrgID, app: app, err: err}
	return id
}

// admin is the context of the admin of fx, calling from testAdminIP.
func admin(t *testing.T, fx dbtest.Fixture) context.Context {
	t.Helper()
	r := httptest.NewRequestWithContext(principal.With(t.Context(), fx.Principal(fx.AdminID)), http.MethodPost, "/", nil)
	r.RemoteAddr = testAdminIP + ":1234"
	var ctx context.Context
	clientip.Middleware(nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { ctx = r.Context() })).ServeHTTP(httptest.NewRecorder(), r)
	return ctx
}

func (s appStand) get(ctx context.Context, resource uuid.UUID) (*werbotv1.GetOIDCClientResponse, error) {
	res, err := s.h.GetOIDCClient(ctx, connect.NewRequest(&werbotv1.GetOIDCClientRequest{ResourceId: resource.String()}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (s appStand) set(ctx context.Context, resource uuid.UUID, pkce *bool, uris ...string) (*werbotv1.SetOIDCClientResponse, error) {
	res, err := s.h.SetOIDCClient(ctx, connect.NewRequest(&werbotv1.SetOIDCClientRequest{ResourceId: resource.String(), RedirectUris: uris, Pkce: pkce}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (s appStand) rotate(ctx context.Context, resource uuid.UUID) (string, error) {
	res, err := s.h.RotateOIDCSecret(ctx, connect.NewRequest(&werbotv1.RotateOIDCSecretRequest{ResourceId: resource.String()}))
	if err != nil {
		return "", err
	}
	return res.Msg.GetClientSecret(), nil
}

func (s appStand) remove(ctx context.Context, resource uuid.UUID) error {
	_, err := s.h.DeleteOIDCClient(ctx, connect.NewRequest(&werbotv1.DeleteOIDCClientRequest{ResourceId: resource.String()}))
	return err
}

// clientRow is the stored client of resource as one text, "" when it has none.
func (s appStand) clientRow(t *testing.T, resource uuid.UUID) (row string) {
	t.Helper()
	require.NoError(t, s.pool.QueryRow(t.Context(),
		"SELECT coalesce((SELECT c::text FROM oidc_app_client c WHERE resource_id = $1), '')", resource).Scan(&row))
	return row
}

// storedSecret is the secret of the client of resource, unsealed, and its sealed form.
func (s appStand) storedSecret(t *testing.T, resource uuid.UUID) (secret, sealed string) {
	t.Helper()
	var ct []byte
	var keyID string
	require.NoError(t, s.pool.QueryRow(t.Context(),
		"SELECT secret_ciphertext, key_id FROM oidc_app_client WHERE resource_id = $1", resource).Scan(&ct, &keyID))
	plain, err := appKeys(t, s.app).Open(t.Context(), s.fx.OrgID, ct, keyID)
	require.NoError(t, err)
	return string(plain), string(ct)
}

// auditOf is the action and the data of every idp.client.* event of resource
// in order; each one is the admin's, from testAdminIP.
func (s appStand) auditOf(t *testing.T, resource uuid.UUID) (actions []string, data []map[string]any) {
	t.Helper()
	rows, err := s.pool.Query(t.Context(), `SELECT action, actor_user_id, org_id, host(ip), target_type, data FROM audit_event
		WHERE action LIKE 'idp.client.%' AND target_id = $1 ORDER BY id`, resource.String())
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var action, target string
		var ip *string
		var actor, org uuid.UUID
		var raw []byte
		require.NoError(t, rows.Scan(&action, &actor, &org, &ip, &target, &raw))
		require.Equal(t, s.fx.AdminID, actor)
		require.Equal(t, s.fx.OrgID, org)
		require.Equal(t, new(testAdminIP), ip)
		require.Equal(t, "resource", target)
		var d map[string]any
		require.NoError(t, json.Unmarshal(raw, &d))
		actions, data = append(actions, action), append(data, d)
	}
	require.NoError(t, rows.Err())
	return actions, data
}
