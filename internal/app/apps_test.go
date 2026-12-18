package app

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/session"
)

const (
	testAppsDomain = "apps.example.test"
	appState       = "c3RhdGUtb2YtdGhlLWJyb3dzZXItMDEyMzQ1Njc4OWE"
)

// wildcardCert is a self-signed certificate for *.<testAppsDomain>, generated in the test.
func wildcardCert(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: testAppsDomain},
		DNSNames: []string{"*." + testAppsDomain}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	require.NoError(t, err)
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder})
}

// appOrg is an organization with an owner, a pool with an apps domain and a
// site resource in it.
type appOrg struct {
	ctx      context.Context
	org, uid uuid.UUID
	site     uuid.UUID
	session  uuid.UUID // the user's cookie session
}

func (s stage4) appOrg(t *testing.T) appOrg {
	t.Helper()
	ctx, org, user := s.org(t, "owner")
	gw, err := s.d.Gateways.Create(ctx, "edge")
	require.NoError(t, err)
	cert, key := wildcardCert(t)
	_, err = s.d.Gateways.SetAppsDomain(ctx, inventory.SetAppsDomainInput{GatewayID: gw.ID, Domain: testAppsDomain, CertPEM: cert, KeyPEM: key})
	require.NoError(t, err)
	site, err := s.d.Inventory.Create(ctx, org, inventory.CreateInput{Name: "grafana", Type: "site", GatewayID: &gw.ID,
		Config: &sitev1.Config{Upstream: "http://upstream.example.test:8080"}})
	require.NoError(t, err)
	var sess uuid.UUID
	require.NoError(t, s.pool.QueryRow(ctx, `INSERT INTO user_session (token_hash, user_id, org_id, expires_at)
		VALUES (sha256(gen_random_uuid()::text::bytea), $1, $2, now() + interval '1 day') RETURNING id`, user, org).Scan(&sess))
	return appOrg{ctx: ctx, org: org, uid: user, site: site.ID, session: sess}
}

// appClient serves AppService as mountApps does, with the principal named by X-User.
func (s stage4) appClient(t *testing.T, users map[string]principal.Principal) werbotv1connect.AppServiceClient {
	return s.appClientWith(t, s.d.Policy, users)
}

// appClientWith is appClient over the policy pol.
func (s stage4) appClientWith(t *testing.T, pol *policy.Service, users map[string]principal.Principal) werbotv1connect.AppServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(werbotv1connect.NewAppServiceHandler(session.NewAppHandler(s.d.Sessions, appAccess{pol}), connect.WithInterceptors(validate.NewInterceptor())))
	srv := httptest.NewServer(clientip.Middleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p, ok := users[r.Header.Get("X-User")]; ok {
			r = r.WithContext(principal.With(r.Context(), p))
		}
		mux.ServeHTTP(w, r)
	})))
	t.Cleanup(srv.Close)
	return werbotv1connect.NewAppServiceClient(srv.Client(), srv.URL)
}

func openApp(c werbotv1connect.AppServiceClient, user, resource string) (string, connect.Code) {
	req := connect.NewRequest(&werbotv1.OpenAppRequest{ResourceId: resource, State: appState})
	req.Header().Set("X-User", user)
	res, err := c.OpenApp(context.Background(), req)
	if err != nil {
		return "", connect.CodeOf(err)
	}
	return res.Msg.GetUrl(), 0
}

// The adapter over the policy: a bound application opens, an unbound one and
// one of another organization are not found, and nothing of the other
// organization changes.
func TestAppServiceForeignOrg(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	a, b := s.appOrg(t), s.appOrg(t)
	s.bind(a.ctx, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: a.uid.String(), ResourceId: a.site.String()})
	s.bind(b.ctx, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: b.uid.String(), ResourceId: b.site.String()})
	c := s.appClient(t, map[string]principal.Principal{
		"a": {UserID: a.uid, OrgID: a.org, Role: "owner", AuthMethod: principal.AuthMethodCookie, SessionID: a.session},
		"b": {UserID: b.uid, OrgID: b.org, Role: "owner", AuthMethod: principal.AuthMethodCookie, SessionID: b.session}})

	url, code := openApp(c, "a", a.site.String())
	require.Zero(t, code, "positive control: a bound application of the caller's organization")
	assert.Contains(t, url, "https://grafana."+testAppsDomain+"/.werbot/callback?code=")
	var issued int
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT count(*) FROM app_login_code").Scan(&issued))
	require.Equal(t, 1, issued, "positive control issued a code")

	_, code = openApp(c, "a", b.site.String())
	assert.Equal(t, connect.CodeNotFound, code, "an application of another organization")
	_, code = openApp(c, "a", uuid.NewString())
	assert.Equal(t, connect.CodeNotFound, code)
	_, code = openApp(c, "none", a.site.String())
	assert.Equal(t, connect.CodeUnauthenticated, code)

	other, err := s.d.Inventory.Create(a.ctx, a.org, inventory.CreateInput{Name: "wiki", Type: "site",
		Config: &sitev1.Config{Upstream: "http://wiki.example.test:8080"}})
	require.NoError(t, err)
	_, code = openApp(c, "a", other.ID.String())
	assert.Equal(t, connect.CodeNotFound, code, "no binding: the policy denies, the resource does not show")

	var codes int
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT count(*) FROM app_login_code").Scan(&codes))
	assert.Equal(t, 1, codes, "no code was issued for the refused requests")
	var opened int
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT count(*) FROM audit_event WHERE action = 'app.open'").Scan(&opened))
	assert.Equal(t, 1, opened, "only the positive control is audited")
}

// An agent token never opens an application; a CLI token of the owner reaches the service.
func TestAppServiceRefusesAgentTokens(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	c := werbotv1connect.NewAppServiceClient(http.DefaultClient, r.base)
	run := r.runToken(t, "claude")

	_, err := c.OpenApp(ctx, withBearer(&werbotv1.OpenAppRequest{ResourceId: uuid.NewString()}, r.token))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "positive control: the owner's token reaches the handler")
	_, err = c.OpenApp(ctx, withBearer(&werbotv1.OpenAppRequest{ResourceId: uuid.NewString()}, run))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "a run token")
}

// A policy that fails to decide refuses: no code is issued and the error does
// not carry the failure's text or the login state.
func TestAppAccessPolicyError(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	a := s.appOrg(t)
	s.bind(a.ctx, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: a.uid.String(), ResourceId: a.site.String()})
	users := map[string]principal.Principal{"a": {UserID: a.uid, OrgID: a.org, Role: "owner", AuthMethod: principal.AuthMethodCookie, SessionID: a.session}}
	count := func() (n int) {
		require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT count(*) FROM app_login_code").Scan(&n))
		return n
	}

	_, code := openApp(s.appClient(t, users), "a", a.site.String())
	require.Zero(t, code, "positive control: the working policy opens the application")
	require.Equal(t, 1, count())

	broken := policy.New(policy.Deps{Pool: s.pool, Resources: policyResources{s.d.Inventory}, Bindings: policyBindings{s.d.Access},
		Teams: teamsFunc(func(context.Context, uuid.UUID, uuid.UUID) ([]uuid.UUID, error) {
			return nil, errors.New("teams backend secret-detail")
		}), Logger: slog.New(slog.DiscardHandler)})
	req := connect.NewRequest(&werbotv1.OpenAppRequest{ResourceId: a.site.String(), State: appState})
	req.Header().Set("X-User", "a")
	_, err := s.appClientWith(t, broken, users).OpenApp(context.Background(), req)
	require.Error(t, err, "a policy that cannot decide refuses")
	assert.NotContains(t, err.Error(), "secret-detail")
	assert.NotContains(t, err.Error(), appState)
	assert.Equal(t, 1, count(), "no code was issued")
}
