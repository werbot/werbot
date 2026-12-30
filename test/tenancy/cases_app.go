package tenancy

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
	"github.com/werbot/werbot/test/wildcard"
)

const (
	siteConfig    = `{"upstream": "http://10.0.0.1"}`
	clusterConfig = `{"mode": "kubeconfig", "server": "https://10.0.0.1:6443", "groupMap": [{"teamId": "*", "groups": ["devs"]}]}`
	consoleConfig = `{"spEntityId": "https://sp.example.test/metadata", "acsUrl": "https://sp.example.test/acs",
	"nameIdFormat": "urn:oasis:names:tc:SAML:2.0:nameid-format:persistent"}`
)

// AppService works on an application of the caller's organization: B's is
// NotFound for A. The SAML identity provider and its key have no id: A gets
// its own.
func init() {
	for _, m := range []string{"OpenApp", "GetOIDCClient", "SetOIDCClient", "RotateOIDCSecret", "DeleteOIDCClient"} {
		Case("/werbot.v1.AppService/"+m, spec{seed: application("site", siteConfig)}.run)
	}
	Case("/werbot.v1.AppService/OpenAppToken", spec{seed: application("kubernetes", clusterConfig)}.run)
	Case("/werbot.v1.AppService/OpenConsole", spec{seed: application("gcp_console", consoleConfig)}.run)
	for _, m := range []string{"GetSAMLIdP", "RotateSAMLKey"} {
		Case("/werbot.v1.AppService/"+m, spec{seed: noSAMLKey}.run)
	}
	Case("/werbot.v1.OAuthConsentService/ApproveAppAuthRequest", spec{seed: appAuthRequest}.run)
	Case("/werbot.v1.GatewayService/SetAppsDomain", spec{tmpl: appsCertificate}.run)
	Case("/werbot.v1.GatewayService/DeleteAppsCert", spec{seed: application("site", siteConfig)}.run)
}

// application makes a resource of typ with config that the owner may open, in
// the pool of the tenant under an apps domain; a site has an OIDC client.
func application(typ, config string) func(testing.TB, Env, werbottest.Tenant, bool) map[string]uuid.UUID {
	return func(t testing.TB, e Env, tn werbottest.Tenant, isB bool) map[string]uuid.UUID {
		t.Helper()
		noSAMLKey(t, e, tn, isB)
		_, err := e.Srv.Pool.Exec(t.Context(), "UPDATE gateway SET apps_domain = $1 WHERE id = $2", appsDomain(tn), tn.Pool)
		require.NoError(t, err)
		var id uuid.UUID
		require.NoError(t, e.Srv.Pool.QueryRow(t.Context(), `INSERT INTO resource (org_id, name, type, category, config, gateway_id)
			VALUES ($1, $2, $3, 'applications', $4, CASE WHEN $3 <> 'gcp_console' THEN $5::uuid END) RETURNING id`,
			tn.ID, "app-"+uuid.NewString()[:8], typ, config, tn.Pool).Scan(&id))
		_, err = e.Srv.Pool.Exec(t.Context(), `INSERT INTO access_binding (org_id, subject_type, subject_id, resource_id, created_by)
			VALUES ($1, 'user', $2, $3, $2)`, tn.ID, tn.Owner, id)
		require.NoError(t, err)
		if typ == "site" {
			_, err = e.Srv.Pool.Exec(t.Context(), `INSERT INTO oidc_app_client (org_id, resource_id, client_id, secret_ciphertext, key_id, redirect_uris)
				VALUES ($1, $2, $2::uuid::text, 'x', 'x', '{https://app.example.test/cb}')`, tn.ID, id)
			require.NoError(t, err)
		}
		return map[string]uuid.UUID{"AppService.resource_id": id}
	}
}

// noSAMLKey removes the placeholder of the fixture from A: the server makes a
// key that it can open. B's stays, so a change of it shows.
func noSAMLKey(t testing.TB, e Env, tn werbottest.Tenant, isB bool) map[string]uuid.UUID {
	t.Helper()
	if !isB {
		_, err := e.Srv.Pool.Exec(t.Context(), "DELETE FROM saml_idp_key WHERE org_id = $1", tn.ID)
		require.NoError(t, err)
	}
	return nil
}

// appAuthRequest stores a pending sign-in to a site of tn: nobody has approved
// it, so the client alone says whose it is.
func appAuthRequest(t testing.TB, e Env, tn werbottest.Tenant, isB bool) map[string]uuid.UUID {
	t.Helper()
	app := application("site", siteConfig)(t, e, tn, isB)["AppService.resource_id"]
	var id uuid.UUID
	require.NoError(t, e.Srv.Pool.QueryRow(t.Context(), `INSERT INTO oauth_auth_request
		(client_id, client_kind, redirect_uri, code_challenge, scopes, client_hostname, expires_at)
		VALUES ($1, 'app', 'https://app.example.test/cb', 'tenancy', '{openid}', '', now() + interval '1 hour') RETURNING id`, app.String()).Scan(&id))
	return map[string]uuid.UUID{"OAuthConsentService.id": id}
}

// appsCertificate is a domain of tn with its certificate.
func appsCertificate(t testing.TB, _ Env, tn werbottest.Tenant) string {
	t.Helper()
	cert, key, err := wildcard.Pair(appsDomain(tn), time.Now())
	require.NoError(t, err)
	b, err := json.Marshal(map[string]string{"domain": appsDomain(tn), "certPem": string(cert), "keyPem": string(key)})
	require.NoError(t, err)
	return string(b)
}

func appsDomain(tn werbottest.Tenant) string {
	return "t" + strings.ReplaceAll(tn.ID.String(), "-", "") + ".example.test"
}
