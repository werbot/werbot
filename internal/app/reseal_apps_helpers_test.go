package app

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/test/wildcard"
)

// storeAppSecrets stores the secrets of applications for the organization of s.f: the
// certificate of the apps domain, an OIDC client and two SAML keys. The secret of the
// client has no reader here: TestAppsAroundReseal signs in with it.
func storeAppSecrets(t *testing.T, s mcpStage, out orgSecrets) {
	t.Helper()
	ctx, org, d := t.Context(), s.f.OrgID, s.stage4.d
	owner := s.f.Principal(s.f.OwnerID)
	as, domain := principal.With(ctx, owner), "t"+org.String()[24:]+".example.test"

	cert, key, err := wildcard.Pair(domain, time.Now())
	require.NoError(t, err)
	_, err = d.Gateways.SetAppsDomain(as, inventory.SetAppsDomainInput{GatewayID: s.f.GatewayID, Domain: domain, CertPEM: cert, KeyPEM: key})
	require.NoError(t, err)
	out["apps certificate"] = func() (string, error) {
		c, err := d.Gateways.AppsTLS(ctx, org, s.f.GatewayID)
		return string(c.KeyPEM), err
	}

	site, err := d.Inventory.Create(as, org, inventory.CreateInput{Name: "site", Type: "site", GatewayID: &s.f.GatewayID,
		Config: &sitev1.Config{Upstream: "http://10.0.0.1"}})
	require.NoError(t, err)
	p, err := oauth.New(s.pool, d.MCP.keys, d.Identity, nil, oauth.Config{Issuer: testIssuer, WebURL: testIssuer, Apps: idpApps{d}, AppKeys: d.Keys})
	require.NoError(t, err)
	_, err = oauth.NewAppClientHandler(p).SetOIDCClient(as, connect.NewRequest(&werbotv1.SetOIDCClientRequest{ResourceId: site.ID.String()}))
	require.NoError(t, err)

	idp := newSAMLProvider(config.Config{PublicURL: testIssuer, WebURL: testIssuer}, d)
	_, err = idp.Info(ctx, owner)
	require.NoError(t, err)
	_, err = idp.RotateKey(ctx, owner, false, "") // the next key waits
	require.NoError(t, err)
	out["saml key"] = func() (string, error) {
		k, err := idp.Key(ctx, org)
		if err != nil {
			return "", err
		}
		return string(k.Cert.Raw), nil
	}
}
