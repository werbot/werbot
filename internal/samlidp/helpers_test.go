package samlidp_test

import (
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/werbot/werbot/internal/samlidp"
)

const (
	entityID   = "https://werbot.test/saml/org/metadata"
	ssoURL     = "https://werbot.test/saml/org/sso"
	spEntityID = "https://sp.example.test/metadata"
	acsURL     = "https://sp.example.test/acs"
	persistent = "urn:oasis:names:tc:SAML:2.0:nameid-format:persistent"
)

// testKey is a new signing key that is valid now.
func testKey(t testing.TB) samlidp.Key {
	t.Helper()
	priv, der, err := samlidp.NewKey("Werbot SAML IdP test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return samlidp.Key{Signer: priv, Cert: cert}
}

func testAssertion() samlidp.Assertion {
	return samlidp.Assertion{
		Issuer: entityID, Audience: spEntityID, ACSURL: acsURL, InResponseTo: "_r1",
		NameID: "0195-user", NameIDFormat: persistent,
		Attributes: []samlidp.Attribute{
			{Name: "email", Values: []string{"a@example.test"}},
			{Name: "name", Values: []string{"Alice"}},
			{Name: "groups", Values: []string{"ops", "dev"}},
		},
		AuthnAt: time.Now().Add(-time.Hour), Now: time.Now(),
	}
}

func respond(t testing.TB, k samlidp.Key, a samlidp.Assertion) []byte {
	t.Helper()
	doc, err := samlidp.Response(k, a)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func redirect(v url.Values) *http.Request {
	return httptest.NewRequest(http.MethodGet, "/saml/org/sso?"+v.Encode(), http.NoBody)
}

func post(v url.Values) *http.Request { return postBody(v.Encode()) }

func postBody(body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/saml/org/sso", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}
