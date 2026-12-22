package modules

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// stubConnector counts the calls that reach it; every call succeeds. Its
// identities and links are of org.
type stubConnector struct {
	kind    string
	feature sdk.Feature
	org     uuid.UUID
	calls   int
}

func (s *stubConnector) Kind() string         { return s.kind }
func (s *stubConnector) Feature() sdk.Feature { return s.feature }

func (s *stubConnector) List(context.Context, uuid.UUID) ([]sdk.IdPInfo, error) {
	s.calls++
	return []sdk.IdPInfo{{Name: "corp", Kind: s.kind}}, nil
}

func (s *stubConnector) Begin(context.Context, uuid.UUID, http.ResponseWriter, *http.Request) error {
	s.calls++
	return nil
}

func (s *stubConnector) Finish(context.Context, *http.Request) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	s.calls++
	return sdk.IdPRef{OrgID: s.org}, sdk.ExternalIdentity{Subject: "x"}, nil
}

func (s *stubConnector) Password(context.Context, uuid.UUID, string, string) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	s.calls++
	return sdk.IdPRef{OrgID: s.org}, sdk.ExternalIdentity{Subject: "x"}, nil
}

func (s *stubConnector) Recheck(context.Context, uuid.UUID, string) (sdk.RecheckResult, error) {
	s.calls++
	return sdk.RecheckResult{Active: true}, nil
}

func (s *stubConnector) StaleLinks(context.Context, time.Duration, int) ([]sdk.ExternalLink, error) {
	s.calls++
	return []sdk.ExternalLink{{Ref: sdk.IdPRef{OrgID: s.org}, Subject: "x"}}, nil
}

// connectorModule registers c in Init and keeps its Host in *h.
func connectorModule(c sdk.AuthConnector, h *sdk.Host, features ...sdk.Feature) sdk.Module {
	return sdk.Module{Name: "m", Features: features, Init: func(_ context.Context, host sdk.Host) error {
		*h = host
		host.AddAuthConnector(c)
		return nil
	}}
}

func TestAddAuthConnectorOnlyInInit(t *testing.T) {
	conns := identity.NewConnectors()
	var h sdk.Host
	newTestHost(t, Config{Connectors: conns}, grants{}, connectorModule(&stubConnector{kind: "saml", feature: sdk.FeatureSAML}, &h, sdk.FeatureSAML))
	_, ok := conns.Get("saml")
	assert.True(t, ok, "positive control: registered in Init")
	assert.PanicsWithValue(t, "sdk: AddAuthConnector called outside Init", func() {
		h.AddAuthConnector(&stubConnector{kind: "ldap", feature: sdk.FeatureSAML})
	})
	_, ok = conns.Get("ldap")
	assert.False(t, ok)
}

func TestAddAuthConnectorFeatureOfModule(t *testing.T) {
	cfg := Config{Connectors: identity.NewConnectors(), Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{}, Grant: grants{}.fn}
	add := func(kind string, f sdk.Feature) func() {
		return func() {
			var h sdk.Host
			_ = New(cfg, []sdk.Module{connectorModule(&stubConnector{kind: kind, feature: f}, &h, sdk.FeatureLDAP)}).Init(t.Context(), http.NewServeMux(), nil)
		}
	}
	assert.NotPanics(t, add("ldap", sdk.FeatureLDAP), "positive control: the module's own feature")
	assert.PanicsWithValue(t, `sdk: auth connector feature "saml" not in module "m"`, add("saml", sdk.FeatureSAML))
	assert.PanicsWithValue(t, `sdk: reserved auth connector kind "oidc"`, add("oidc", sdk.FeatureLDAP))
	assert.PanicsWithValue(t, `sdk: invalid auth connector kind "LDAP"`, add("LDAP", sdk.FeatureLDAP))
	assert.PanicsWithValue(t, `sdk: duplicate auth connector "ldap"`, add("ldap", sdk.FeatureLDAP))
}

func TestLicensedConnectorWrapper(t *testing.T) {
	conns := identity.NewConnectors()
	inner := &stubConnector{kind: "saml", feature: sdk.FeatureSAML, org: uuid.New()}
	g := grants{sdk.FeatureSAML: {Enforce: true}, sdk.FeatureLDAP: {Enforce: true, Configure: true}}
	var h sdk.Host
	newTestHost(t, Config{Connectors: conns}, g, connectorModule(inner, &h, sdk.FeatureSAML, sdk.FeatureLDAP))
	c, ok := conns.Get("saml")
	require.True(t, ok)
	assert.Equal(t, "saml", c.Kind())
	assert.Equal(t, sdk.FeatureSAML, c.Feature())
	ctx := t.Context()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", http.NoBody)
	callAll := func() (errs []error, list []sdk.IdPInfo, links []sdk.ExternalLink) {
		list, err := c.List(ctx, uuid.New())
		errs = append(errs, err, c.Begin(ctx, uuid.New(), httptest.NewRecorder(), req))
		_, _, err = c.Finish(ctx, req)
		errs = append(errs, err)
		_, _, err = c.Password(ctx, uuid.New(), "u", "p")
		errs = append(errs, err)
		_, err = c.Recheck(ctx, uuid.New(), "s")
		errs = append(errs, err)
		links, err = c.StaleLinks(ctx, time.Hour, 10)
		return append(errs, err), list, links
	}

	errs, list, links := callAll()
	for _, err := range errs {
		assert.NoError(t, err, "positive control: Enforce without Configure reaches the connector")
	}
	assert.Len(t, list, 1)
	assert.Len(t, links, 1)
	assert.Equal(t, 6, inner.calls)

	g[sdk.FeatureSAML] = sdk.Grant{} // the module keeps its grant through ldap
	errs, list, links = callAll()
	assert.Empty(t, list)
	assert.Empty(t, links)
	assert.NoError(t, errs[0], "List: hidden")
	for _, err := range errs[1:4] {
		require.ErrorIs(t, err, apperr.ErrPermissionDenied)
		assert.Equal(t, "permission_denied: feature not licensed", apperr.ToConnect(err).Error(), "the text of the module guard")
	}
	assert.ErrorIs(t, errs[4], sdk.ErrNotSupported, "Recheck")
	assert.NoError(t, errs[5], "StaleLinks: none")
	assert.Equal(t, 6, inner.calls, "no call reaches the connector")

	g[sdk.FeatureSAML] = sdk.Grant{Enforce: true}
	errs, _, _ = callAll()
	assert.NoError(t, errs[1], "a new grant is seen without a restart")
	assert.Equal(t, 12, inner.calls)
}

func TestHostIdentityExternalLogin(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	svc := identity.New(pool, nil, identity.Config{Logger: slog.New(slog.DiscardHandler)})
	var got sdk.Identity
	newTestHost(t, Config{Pool: pool, Identity: svc}, grants{}, sdk.Module{Name: "m", Init: func(_ context.Context, h sdk.Host) error {
		got = h.Identity()
		return nil
	}})
	require.NotNil(t, got, "usable in Init")
	idpID := uuid.New()
	ref := sdk.IdPRef{OrgID: f.OrgID, IdPID: idpID, Kind: "saml",
		Lookup: func(context.Context, string) (uuid.UUID, bool, error) { return f.MemberID, true, nil },
		Link:   func(context.Context, pgx.Tx, uuid.UUID, string) error { return nil }}
	res, err := got.ExternalLogin(t.Context(), ref, sdk.ExternalIdentity{Subject: "s"}, "ua")
	require.NoError(t, err)
	p, err := svc.AuthenticateSession(t.Context(), res.Token)
	require.NoError(t, err)
	assert.Equal(t, f.MemberID, p.UserID)
	var data string
	require.NoError(t, sys.QueryRow(t.Context(), `SELECT data::text FROM audit_event WHERE action = 'auth.login' AND actor_user_id = $1`,
		f.MemberID).Scan(&data))
	assert.JSONEq(t, `{"method":"saml","idp_id":"`+idpID.String()+`"}`, data)
}

func TestHostWebURL(t *testing.T) {
	var h sdk.Host
	var inInit string
	newTestHost(t, Config{WebURL: "https://w.example/"}, grants{}, sdk.Module{Name: "m", Init: func(_ context.Context, host sdk.Host) error {
		h, inInit = host, host.WebURL()
		return nil
	}})
	assert.Equal(t, "https://w.example", inInit, "usable in Init")
	assert.Equal(t, "https://w.example", h.WebURL())
}
