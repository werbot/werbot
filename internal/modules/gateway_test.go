package modules

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// TestInitGateway: only modules with InitGateway run, by Name; the first error
// stops it; the GatewayHost answers grants from Licenses.
func TestInitGateway(t *testing.T) {
	log, reg := slog.New(slog.DiscardHandler), metrics.NewRegistry()
	var hosts []sdk.GatewayHost
	initA := func(_ context.Context, h sdk.GatewayHost) error {
		hosts = append(hosts, h)
		h.Metrics().Counter("werbot_ee_a_total", "a").Inc()
		return nil
	}
	a := sdk.Module{Name: "a", Init: noopInit, InitGateway: initA}
	b := sdk.Module{Name: "b", Init: noopInit}
	c := sdk.Module{Name: "c", Init: noopInit, InitGateway: func(context.Context, sdk.GatewayHost) error { return errors.New("boom") }}

	_, err := InitGateway(t.Context(), []sdk.Module{c, b, a}, gateway.NewLicenses(), nil, log, reg)
	require.ErrorContains(t, err, `module "c": init gateway: boom`)
	require.Len(t, hosts, 1, "a runs before c")

	lic := gateway.NewLicenses()
	names, err := InitGateway(t.Context(), []sdk.Module{b, a}, lic, nil, log, reg)
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, names)
	h := hosts[1]
	assert.Equal(t, sdk.Grant{}, h.License(sdk.FeatureSAML), "no snapshot yet")
	lic.Set(&gatewayv1.LicenseGrants{Grants: map[string]*gatewayv1.Grant{"saml": {Enforce: true}}})
	assert.Equal(t, sdk.Grant{Enforce: true}, h.License(sdk.FeatureSAML), "the grants of the last snapshot")
	assert.NotNil(t, h.Logger())

	names, err = InitGateway(t.Context(), []sdk.Module{b}, lic, nil, log, reg)
	require.NoError(t, err)
	assert.Empty(t, names, "server-only modules")
}

// TestGatewayHostReportLicensed: without the grant of its module Report
// answers PermissionDenied and stores nothing; with it the report goes to
// the Runtime (here without a spool: ErrNotReady).
func TestGatewayHostReportLicensed(t *testing.T) {
	log, reg := slog.New(slog.DiscardHandler), metrics.NewRegistry()
	var h sdk.GatewayHost
	m := sdk.Module{Name: "m", Init: noopInit, Features: []sdk.Feature{sdk.FeatureDynamicDBUsers},
		InitGateway: func(_ context.Context, gh sdk.GatewayHost) error { h = gh; return nil }}
	lic := gateway.NewLicenses()
	_, err := InitGateway(t.Context(), []sdk.Module{m}, lic, gateway.NewRuntime(reg, log), log, reg)
	require.NoError(t, err)

	err = h.Report(t.Context(), "dyncreds.drop", []byte("a"))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	require.NotErrorIs(t, err, gateway.ErrNotReady, "refused before the Runtime")

	lic.Set(&gatewayv1.LicenseGrants{Grants: map[string]*gatewayv1.Grant{string(sdk.FeatureDynamicDBUsers): {Enforce: true}}})
	require.ErrorIs(t, h.Report(t.Context(), "dyncreds.drop", []byte("a")), gateway.ErrNotReady, "licensed: passed to the Runtime")
}

// credIssuer is a CredentialIssuer of feature for postgres that applies
// when applies is set.
type credIssuer struct {
	feature sdk.Feature
	applies bool
}

func (i credIssuer) Feature() sdk.Feature        { return i.feature }
func (i credIssuer) Types() []string             { return []string{"postgres"} }
func (i credIssuer) Applies(sdkgw.Resource) bool { return i.applies }
func (i credIssuer) Issue(context.Context, sdkgw.Session, sdkgw.Secret) (sdkgw.Secret, func(context.Context) error, error) {
	return sdkgw.Secret{Kind: "password", Value: []byte("dyn")}, nil, nil
}

// TestGatewayHostCredentialIssuer: an issuer applies only while its feature
// is enforced and its own Applies agrees; adding one outside InitGateway or
// of a feature the module lacks panics.
func TestGatewayHostCredentialIssuer(t *testing.T) {
	grants := map[sdk.Feature]sdk.Grant{}
	grant := func(f sdk.Feature) sdk.Grant { return grants[f] }
	is := issuerOf(credIssuer{feature: sdk.FeatureDynamicDBUsers, applies: true}, grant)
	assert.Equal(t, "dynamic_db_users", is.Feature)
	assert.Equal(t, []string{"postgres"}, is.Types)
	assert.False(t, is.Applies(sdkgw.Resource{}), "not licensed")
	grants[sdk.FeatureDynamicDBUsers] = sdk.Grant{Configure: true}
	assert.False(t, is.Applies(sdkgw.Resource{}), "configure only")
	grants[sdk.FeatureDynamicDBUsers] = sdk.Grant{Enforce: true}
	assert.True(t, is.Applies(sdkgw.Resource{}), "positive control: enforced")
	assert.False(t, issuerOf(credIssuer{feature: sdk.FeatureDynamicDBUsers}, grant).Applies(sdkgw.Resource{}), "its own Applies")
	sec, _, err := is.Issue(t.Context(), sdkgw.Session{}, sdkgw.Secret{})
	require.NoError(t, err)
	assert.Equal(t, "dyn", string(sec.Value))

	log, reg := slog.New(slog.DiscardHandler), metrics.NewRegistry()
	var kept sdk.GatewayHost
	mod := func(f sdk.Feature) sdk.Module {
		return sdk.Module{Name: "m", Init: noopInit, Features: []sdk.Feature{sdk.FeatureDynamicDBUsers},
			InitGateway: func(_ context.Context, h sdk.GatewayHost) error {
				kept = h
				h.AddCredentialIssuer(credIssuer{feature: f})
				return nil
			}}
	}
	_, err = InitGateway(t.Context(), []sdk.Module{mod(sdk.FeatureDynamicDBUsers)}, gateway.NewLicenses(), gateway.NewRuntime(reg, log), log, reg)
	require.NoError(t, err, "positive control: in InitGateway, its own feature")
	assert.PanicsWithValue(t, "sdk: AddCredentialIssuer called outside InitGateway", func() { kept.AddCredentialIssuer(credIssuer{}) })
	assert.PanicsWithValue(t, `sdk: credential issuer feature "rotation" not in module "m"`, func() {
		_, _ = InitGateway(t.Context(), []sdk.Module{mod(sdk.FeatureRotation)}, gateway.NewLicenses(), gateway.NewRuntime(reg, log), log, reg)
	})
}
