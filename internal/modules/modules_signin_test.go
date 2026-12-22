package modules

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk"
)

type probeKey struct{}

// signInConnector is an auth connector of org that opens its sealed secret in
// every sign-in step and records what its context holds.
type signInConnector struct {
	stubConnector
	t      *testing.T
	h      sdk.Host
	sealed []byte
	keyID  string
}

// step checks one context of a sign-in: no principal, everything else kept,
// and the secret of the connector's organization opens.
func (c *signInConnector) step(ctx context.Context, name string) {
	c.calls++
	_, ok := principal.From(ctx)
	assert.False(c.t, ok, "%s: principal.From", name)
	_, err := principal.Require(ctx)
	assert.Error(c.t, err, "%s: principal.Require", name)
	_, err = c.h.Auth().Principal(ctx)
	assert.Error(c.t, err, "%s: Host.Auth", name)

	assert.Equal(c.t, "kept", ctx.Value(probeKey{}), name)
	_, deadline := ctx.Deadline()
	assert.True(c.t, deadline, "%s: deadline", name)
	assert.Equal(c.t, netip.MustParseAddr("192.0.2.7"), clientip.From(ctx), name)
	job, _ := tenancy.OrgFrom(ctx)
	assert.Equal(c.t, c.org, job, "%s: organization of the job", name)

	plain, err := c.h.OpenOrg(ctx, c.org, c.sealed, c.keyID)
	require.NoError(c.t, err, name)
	assert.Equal(c.t, "idp secret", string(plain), name)
}

func (c *signInConnector) Begin(ctx context.Context, _ uuid.UUID, _ http.ResponseWriter, r *http.Request) error {
	c.step(ctx, "Begin ctx")
	c.step(r.Context(), "Begin request")
	return nil
}

func (c *signInConnector) Finish(ctx context.Context, r *http.Request) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	c.step(ctx, "Finish ctx")
	c.step(r.Context(), "Finish request")
	assert.Equal(c.t, "v", r.PostFormValue("SAMLResponse"), "the request is the caller's")
	return sdk.IdPRef{OrgID: c.org}, sdk.ExternalIdentity{Subject: "x"}, nil
}

func (c *signInConnector) Password(ctx context.Context, _ uuid.UUID, _, _ string) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	c.step(ctx, "Password")
	return sdk.IdPRef{OrgID: c.org}, sdk.ExternalIdentity{Subject: "x"}, nil
}

// TestSignInIgnoresEarlierSession: Begin, Finish and Password of an auth
// connector do not depend on who the browser is signed in as: a user of A
// signs in to B, whose secret the connector opens.
func TestSignInIgnoresEarlierSession(t *testing.T) {
	pool, _ := dbtest.New(t)
	a := dbtest.Seed(t, pool)
	b := dbtest.NewTenant(t, pool, "b").ID
	box := newTestBox(t)
	keys, err := orgkey.New(t.Context(), pool, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)

	conns := identity.NewConnectors()
	c := &signInConnector{stubConnector: stubConnector{kind: "saml", feature: sdk.FeatureSAML, org: b}, t: t}
	newTestHost(t, Config{Pool: pool, Box: box, Keys: keys, Connectors: conns},
		grants{sdk.FeatureSAML: {Enforce: true, Configure: true}}, connectorModule(c, &c.h, sdk.FeatureSAML))
	c.sealed, c.keyID, err = c.h.SealOrg(t.Context(), b, []byte("idp secret"))
	require.NoError(t, err)
	wrapped, ok := conns.Get("saml")
	require.True(t, ok)

	var ctx context.Context
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/sso/saml/callback", http.NoBody)
	req.RemoteAddr = "192.0.2.7:1234"
	clientip.Middleware(nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { ctx = r.Context() })).
		ServeHTTP(httptest.NewRecorder(), req)
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, probeKey{}, "kept"), time.Minute)
	defer cancel()
	ctx = principal.With(tenancy.WithOrg(ctx, b), principal.Principal{UserID: a.OwnerID, OrgID: a.OrgID, Role: principal.RoleOwner})
	_, err = c.h.OpenOrg(ctx, b, c.sealed, c.keyID)
	require.EqualError(t, err, "sdk: organization mismatch", "positive control: outside a sign-in the session of a counts")

	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/sso/saml/callback", strings.NewReader("SAMLResponse=v"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	require.NoError(t, wrapped.Begin(ctx, uuid.New(), httptest.NewRecorder(), r))
	_, _, err = wrapped.Finish(ctx, r)
	require.NoError(t, err)
	_, _, err = wrapped.Password(ctx, uuid.New(), "login", "password")
	require.NoError(t, err)
	assert.Equal(t, 5, c.calls, "every step ran")

	p, ok := principal.From(r.Context())
	assert.True(t, ok, "the caller's request keeps its session")
	assert.Equal(t, a.OrgID, p.OrgID)
}
