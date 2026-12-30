package session

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	azureportalv1 "github.com/werbot/werbot/gen/werbot/connector/azure_portal/v1"
	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/samlidp/samltest"
)

// The metadata exist from the first key on and carry the current and the next
// certificate; a public request makes no key.
func TestSAMLMetadataRoute(t *testing.T) {
	e := newAppEnv(t)
	idp := samlProvider(t, e.svc)
	h, org, owner := idp.Handler(), e.f.OrgID.String(), e.f.Principal(e.f.OwnerID)
	metadata := func(org string) samlAnswer { return samlCall(t, h, http.MethodGet, org, "metadata", nil) }

	assert.Equal(t, noMetadata, metadata(org), "no key yet")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM saml_idp_key"), "a public request made a key")

	published := func() (certs []string) {
		t.Helper()
		got := metadata(org)
		require.Equal(t, http.StatusOK, got.code)
		assert.Equal(t, "application/samlmetadata+xml", got.contentType)
		assert.Equal(t, "max-age=300", got.caches)
		assert.Equal(t, "nosniff", got.sniffing)
		var doc struct {
			EntityID string   `xml:"entityID,attr"`
			Certs    []string `xml:"IDPSSODescriptor>KeyDescriptor>KeyInfo>X509Data>X509Certificate"`
			Formats  []string `xml:"IDPSSODescriptor>NameIDFormat"`
			SSO      []struct {
				Location string `xml:"Location,attr"`
			} `xml:"IDPSSODescriptor>SingleSignOnService"`
		}
		require.NoError(t, xml.Unmarshal([]byte(got.body), &doc))
		assert.Equal(t, idpPublicURL+"/saml/"+org+"/metadata", doc.EntityID)
		assert.Len(t, doc.Formats, 3)
		require.Len(t, doc.SSO, 2)
		for _, s := range doc.SSO {
			assert.Equal(t, idpPublicURL+"/saml/"+org+"/sso", s.Location)
		}
		key, err := idp.Key(t.Context(), e.f.OrgID)
		require.NoError(t, err)
		assert.False(t, showsKey(t, key, got.body), "the metadata show the private key")
		return doc.Certs
	}
	// inPEM reports whether certPEM is the certificate of the metadata.
	inPEM := func(cert, certPEM string) bool {
		return cert != "" && strings.Contains(strings.ReplaceAll(certPEM, "\n", ""), "-----"+cert+"-----")
	}

	first, err := idp.Info(t.Context(), owner)
	require.NoError(t, err)
	certs := published()
	require.Len(t, certs, 1)
	assert.True(t, inPEM(certs[0], first.CertPEM))

	next, err := idp.RotateKey(t.Context(), owner, false, "")
	require.NoError(t, err)
	certs = published()
	require.Len(t, certs, 2)
	assert.True(t, inPEM(certs[0], first.CertPEM), "the current certificate comes first")
	assert.True(t, inPEM(certs[1], next.NextCertPEM), "the next certificate is published before it signs")

	_, err = idp.RotateKey(t.Context(), owner, true, next.NextCertPEM)
	require.NoError(t, err)
	certs = published()
	require.Len(t, certs, 1)
	assert.True(t, inPEM(certs[0], next.NextCertPEM))

	other, logs := dbtest.Seed(t, e.pool), captureLogs(t)
	for name, org := range map[string]string{"an organization without a key": other.OrgID.String(), "an unknown organization": uuid.NewString(),
		"not an id": "acme", "the zero id": uuid.Nil.String()} {
		assert.Equal(t, noMetadata, metadata(org), name)
	}
	assert.Empty(t, logs.String(), "anybody can fill the log")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM saml_idp_key"), "a public request made a key")
	assert.Equal(t, http.StatusMethodNotAllowed, samlCall(t, h, http.MethodPost, org, "metadata", nil).code)
}

// A known service provider is sent to the console page of the UI, in both
// bindings, with or without its ACS URL; nothing is written.
func TestSSORedirectToUI(t *testing.T) {
	e := newAppEnv(t)
	h, org := samlProvider(t, e.svc).Handler(), e.f.OrgID.String()
	gcp := e.ssoGCP(t, e.f.OrgID, "gcp", ssoSP, ssoACS)
	const azureSP, azureACS = "https://azure.example.test/tenant/", "https://azure.example.test/login"
	azure := e.ssoConsole(t, e.f.OrgID, "azure", "azure_portal",
		&azureportalv1.Config{SpEntityId: azureSP, AcsUrl: azureACS, TenantId: "tenant.example.test"})
	audited := e.count(t, "SELECT count(*) FROM audit_event")

	for _, acs := range []string{"", ssoACS} {
		assert.Equal(t, toConsole(gcp, ""), sso(t, h, org, ssoSP, acs, ""))
	}
	assert.Equal(t, toConsole(azure, ""), sso(t, h, org, azureSP, azureACS, ""))
	for _, state := range []string{"https://other.example.test/x?a=1&in_response_to=_r2#f", "//other.example.test", " +%26&;="} {
		assert.Equal(t, toConsole(gcp, state), sso(t, h, org, ssoSP, ssoACS, state), "the RelayState is one value of the query")
	}

	assert.Zero(t, e.count(t, "SELECT count(*) FROM saml_idp_key"), "a public request made a key")
	assert.Equal(t, audited, e.count(t, "SELECT count(*) FROM audit_event"))
}

func TestSSOLongRelayState(t *testing.T) {
	e := newAppEnv(t)
	h, org := samlProvider(t, e.svc).Handler(), e.f.OrgID.String()
	id := e.ssoGCP(t, e.f.OrgID, "gcp", ssoSP, ssoACS)
	for _, n := range []int{81, 2048} {
		state := strings.Repeat("a", n)
		assert.Equal(t, toConsole(id, state), sso(t, h, org, ssoSP, ssoACS, state), n)
	}
	assert.Equal(t, invalidRequest, sso(t, h, org, ssoSP, ssoACS, strings.Repeat("a", 2049)))
}

// An ACS URL that is not exactly the registered one gets the answer of an
// unknown service provider.
func TestSSOForeignACS(t *testing.T) {
	e := newAppEnv(t)
	h, org := samlProvider(t, e.svc).Handler(), e.f.OrgID.String()
	id := e.ssoGCP(t, e.f.OrgID, "gcp", ssoSP, ssoACS)
	e.ssoGCP(t, e.f.OrgID, "other", "https://other.example.test/metadata", "https://other.example.test/acs")
	require.Equal(t, toConsole(id, ""), sso(t, h, org, ssoSP, ssoACS, ""), "positive control")
	for name, acs := range map[string]string{
		"another host": "https://foreign.example.test/acs?idp=1", "of another console": "https://other.example.test/acs",
		"longer": ssoACS + "0", "shorter": strings.TrimSuffix(ssoACS, "1"), "letter case": strings.ToUpper(ssoACS), "white space": ssoACS + " ",
	} {
		assert.Equal(t, unknownSP, sso(t, h, org, ssoSP, acs, ""), name)
	}
}

// Whatever is unknown has one answer, which does not tell what it was.
func TestSSOUnknownSP(t *testing.T) {
	e := newAppEnv(t)
	h, org := samlProvider(t, e.svc).Handler(), e.f.OrgID.String()
	id := e.ssoGCP(t, e.f.OrgID, "gcp", ssoSP, ssoACS)
	other := dbtest.Seed(t, e.pool)
	const foreignSP, siteSP = "https://foreign.example.test/metadata", "https://site.example.test/metadata"
	foreign := e.ssoGCP(t, other.OrgID, "gcp", foreignSP, ssoACS)
	e.ssoConsole(t, e.f.OrgID, "wiki", "site", &gcpconsolev1.Config{SpEntityId: siteSP, AcsUrl: ssoACS})
	require.Equal(t, toConsole(id, ""), sso(t, h, org, ssoSP, ssoACS, ""), "positive control")
	require.Equal(t, toConsole(foreign, ""), sso(t, h, other.OrgID.String(), foreignSP, ssoACS, ""), "positive control")

	logs := captureLogs(t)
	for name, c := range map[string]struct{ org, issuer string }{
		"an unknown issuer":          {org, "https://unknown.example.test/metadata"},
		"of another organization":    {org, foreignSP},
		"a resource, not a console":  {org, siteSP},
		"letter case":                {org, strings.ToUpper(ssoSP)},
		"a longer issuer":            {org, ssoSP + "/"},
		"an unknown organization":    {uuid.NewString(), ssoSP},
		"the organization is no id":  {"acme", ssoSP},
		"the zero id":                {uuid.Nil.String(), ssoSP},
		"the console of another one": {other.OrgID.String(), ssoSP},
	} {
		for _, acs := range []string{"", ssoACS} {
			assert.Equal(t, unknownSP, sso(t, h, c.org, c.issuer, acs, ""), name)
		}
	}
	assert.Empty(t, logs.String(), "anybody can fill the log")
}

// Several consoles with one entity ID are told apart by the ACS URL of the
// request; when that leaves more than one, none is chosen.
func TestSSOSharedIssuer(t *testing.T) {
	e := newAppEnv(t)
	h, org := samlProvider(t, e.svc).Handler(), e.f.OrgID.String()
	const secondACS = "https://sp.example.test/acs?idp=2"
	first := e.ssoGCP(t, e.f.OrgID, "first", ssoSP, ssoACS)
	other := dbtest.Seed(t, e.pool)
	e.ssoGCP(t, other.OrgID, "first", ssoSP, ssoACS)
	require.Equal(t, toConsole(first, ""), sso(t, h, org, ssoSP, "", ""), "a console of another organization does not count")

	second := e.ssoGCP(t, e.f.OrgID, "second", ssoSP, secondACS)
	assert.Equal(t, toConsole(first, ""), sso(t, h, org, ssoSP, ssoACS, ""))
	assert.Equal(t, toConsole(second, ""), sso(t, h, org, ssoSP, secondACS, ""))
	assert.Equal(t, unknownSP, sso(t, h, org, ssoSP, "", ""), "two consoles and no ACS URL")

	twin := e.ssoConsole(t, e.f.OrgID, "twin", "azure_portal", &azureportalv1.Config{SpEntityId: ssoSP, AcsUrl: ssoACS})
	assert.Equal(t, unknownSP, sso(t, h, org, ssoSP, ssoACS, ""), "two consoles with one ACS URL")
	assert.Equal(t, toConsole(second, ""), sso(t, h, org, ssoSP, secondACS, ""), "the third one stays reachable")

	e.exec(t, "DELETE FROM resource WHERE id = $1", twin)
	assert.Equal(t, toConsole(first, ""), sso(t, h, org, ssoSP, ssoACS, ""))
}

// An unreadable request has one answer, which repeats nothing of it.
func TestSSOInvalidRequest(t *testing.T) {
	e := newAppEnv(t)
	h, org := samlProvider(t, e.svc).Handler(), e.f.OrgID.String()
	id := e.ssoGCP(t, e.f.OrgID, "gcp", ssoSP, ssoACS)
	require.Equal(t, toConsole(id, ""), sso(t, h, org, ssoSP, ssoACS, ""), "positive control")
	doc := samltest.AuthnRequest("_r1", ssoSP, ssoACS)
	for name, params := range map[string]url.Values{
		"no request": {}, "not base64": {"SAMLRequest": {"marker!"}}, "not a request": {"SAMLRequest": {"bWFya2Vy"}},
		"the encoding of no binding": {"SAMLRequest": {doc}},
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			assert.Equal(t, invalidRequest, samlCall(t, h, method, org, "sso", params), "%s, %s", name, method)
		}
	}
	assert.Equal(t, invalidRequest, samlCall(t, h, http.MethodPost, org, "sso", samltest.PostParams(strings.Repeat(" ", 200<<10), "")), "too large")
	assert.Equal(t, http.StatusMethodNotAllowed, samlCall(t, h, http.MethodPut, org, "sso", nil).code)
}

// Without the database there is no redirect, and the cause stays in the log.
func TestSAMLRoutesFailClosed(t *testing.T) {
	e := newAppEnv(t)
	logs := captureLogs(t)
	h, org := samlProvider(t, e.svc).Handler(), e.f.OrgID.String()
	id := e.ssoGCP(t, e.f.OrgID, "gcp", ssoSP, ssoACS)
	require.Equal(t, toConsole(id, ""), sso(t, h, org, ssoSP, ssoACS, ""), "positive control")
	e.pool.Close()

	failed := samlAnswer{code: 500, body: "Internal Server Error\n", contentType: "text/plain; charset=utf-8", sniffing: "nosniff"}
	assert.Equal(t, failed, sso(t, h, org, ssoSP, ssoACS, "state"))
	assert.Equal(t, failed, samlCall(t, h, http.MethodGet, org, "metadata", nil))
	assert.Contains(t, logs.String(), "closed pool")
	assert.NotContains(t, logs.String(), "SAMLRequest", "the log repeats the request")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	before := logs.String()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "/saml/"+org+"/metadata", nil))
	assert.Equal(t, before, logs.String(), "a client that went away is no fault")
}
