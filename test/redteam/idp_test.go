//go:build redteam

package redteam

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connector/console"
	"github.com/werbot/werbot/internal/samlidp/samltest"
	"github.com/werbot/werbot/test/internal/p3stand"
)

// requireTokens requires a finished exchange.
func requireTokens(t *testing.T, status int, answer map[string]any) {
	t.Helper()
	require.Equal(t, http.StatusOK, status, "error %v", answer["error"])
	for _, name := range []string{"access_token", "id_token"} {
		require.True(t, answer[name] != nil && answer[name] != "", "the answer has the %s", name)
	}
}

// assertNoTokens expects the refusal want and no token of any kind.
func assertNoTokens(t *testing.T, status int, answer map[string]any, want string) {
	t.Helper()
	assert.GreaterOrEqual(t, status, http.StatusBadRequest)
	assert.Equal(t, want, answer["error"])
	for _, name := range []string{"access_token", "id_token", "refresh_token"} {
		_, ok := answer[name]
		assert.False(t, ok, "the refusal has the %s", name)
	}
}

// TestRedteamOIDCRedirectNotRegistered (К3 §7 check 1): an address that is not
// registered for the client gets no redirect and starts no sign-in.
func TestRedteamOIDCRedirectNotRegistered(t *testing.T) {
	const requests = "SELECT count(*) FROM oauth_auth_request WHERE client_id = $1"
	app := newOIDCApp(t)
	app.begin(t, "openid")
	require.Equal(t, 1, countRows(t, requests, app.clientID), "the registered address starts a sign-in")

	for name, redirect := range map[string]string{
		"another address of the application": app.redirect + "/other",
		"the address of another application": appURL(appB, "/callback"),
	} {
		r := app.authorize(t, redirect, "openid")
		assert.Equal(t, http.StatusBadRequest, r.code, name)
		assert.False(t, r.header.Get("Location") != "", "%s: a redirect", name)
	}
	assert.Equal(t, 1, countRows(t, requests, app.clientID), "no sign-in began")
}

// TestRedteamOIDCForeignClientSecret (К3 §7 check 10): the secret of a client
// of one organization is refused for the client of another and leaves its code
// unspent.
func TestRedteamOIDCForeignClientSecret(t *testing.T) {
	own, foreign := newOIDCApp(t), newForeignOIDCApp(t)
	status, answer := own.exchange(t, own.code(t, "openid"), own.secret)
	requireTokens(t, status, answer) // the secret is good for its own client

	code := foreign.code(t, "openid")
	status, answer = foreign.exchange(t, code, own.secret)
	assertNoTokens(t, status, answer, "invalid_client")
	status, answer = foreign.exchange(t, code, foreign.secret)
	requireTokens(t, status, answer)
}

// TestRedteamOIDCCodeReuse (К3 §7 check 11): a code gives tokens once.
func TestRedteamOIDCCodeReuse(t *testing.T) {
	app := newOIDCApp(t)
	code := app.code(t, "openid")
	status, answer := app.exchange(t, code, app.secret)
	requireTokens(t, status, answer)
	status, answer = app.exchange(t, code, app.secret)
	assertNoTokens(t, status, answer, "invalid_grant")
}

// TestRedteamOIDCNoRefresh (К3 §7 check 12): an application that asks for
// offline access is signed in without a refresh token or a CLI session.
func TestRedteamOIDCNoRefresh(t *testing.T) {
	const sessions = "SELECT count(*) FROM cli_session"
	app := newOIDCApp(t)
	before := countRows(t, sessions)
	status, answer := app.exchange(t, app.code(t, "openid offline_access"), app.secret)
	requireTokens(t, status, answer)
	_, refresh := answer["refresh_token"]
	assert.False(t, refresh, "the answer has a refresh token")
	assert.Equal(t, before, countRows(t, sessions))
}

// TestRedteamAppTokenNotAPIToken (К3 §7 check 14): the tokens an application
// gets read userinfo at most; the API refuses them.
func TestRedteamAppTokenNotAPIToken(t *testing.T) {
	app := newOIDCApp(t)
	status, answer := app.exchange(t, app.code(t, "openid"), app.secret)
	requireTokens(t, status, answer)
	as := func(token string) *http.Client {
		return &http.Client{Timeout: reqTimeout, Transport: p3stand.Headers{"Authorization": {"Bearer " + token}}}
	}
	list := func(token string) error {
		_, err := werbotv1connect.NewResourceServiceClient(as(token), st.Edge.BaseURL).
			ListResources(t.Context(), connect.NewRequest(&werbotv1.ListResourcesRequest{}))
		return err
	}
	p, err := clientauth.Current(home, func(string) string { return "" })
	require.NoError(t, err)
	cli, err := p.Token(t.Context())
	require.NoError(t, err)
	require.NoError(t, list(cli), "a CLI token of the same person works")
	access, _ := answer["access_token"].(string)
	id, _ := answer["id_token"].(string)
	info, err := browser{c: as(access)}.send(http.MethodGet, st.Edge.BaseURL+"/oauth/userinfo", nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, info.code, "the access token is live")

	for name, token := range map[string]string{"access token": access, "ID token": id} {
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(list(token)), name)
	}
}

// TestRedteamOIDCDeniedUser (К3 §7 check 5): a member without a binding, an
// admin too, returns to the application with access_denied: no code, no login
// in the audit log.
func TestRedteamOIDCDeniedUser(t *testing.T) {
	app := newOIDCApp(t)
	app.code(t, "openid")
	require.Equal(t, 1, audits(t, "idp.oidc.login", app.id), "alice's login is audited")

	back := approve(t, bob, app.begin(t, "openid"))
	assert.Equal(t, app.redirect, address(back))
	assert.Equal(t, "access_denied", back.Query().Get("error"))
	assert.Equal(t, oidcState, back.Query().Get("state"))
	assert.False(t, back.Query().Has("code"), "bob gets no code")
	assert.Equal(t, 1, audits(t, "idp.oidc.login", app.id))
}

// signOn is the sign-in that the service provider issuer starts at the
// organization org, with its answer address acs.
func signOn(t *testing.T, org uuid.UUID, issuer, acs string) reply {
	t.Helper()
	return visit(t, st.Edge, "/saml/"+org.String()+"/sso?"+
		samltest.RedirectParams(samltest.AuthnRequest("_redteam", issuer, acs), "rt-relay").Encode())
}

// requireSignOn requires the known service provider to be sent to the page of
// the console id and alice to be signed in there: the positive control of a
// refusal after it.
func requireSignOn(t *testing.T, id uuid.UUID) {
	t.Helper()
	page := redirectOf(t, signOn(t, st.OrgID, consoleSP, consoleACS))
	require.Equal(t, "/apps/"+id.String()+"/console", page.Path)
	q := page.Query()
	require.Equal(t, "_redteam", q.Get("in_response_to"))
	post, err := openConsole(t, st.Edge, id, q.Get("in_response_to"), q.Get("relay_state"))
	require.NoError(t, err)
	require.Equal(t, "rt-relay", post.GetRelayState())
	requireAssertion(t, post, "_redteam")
}

// requireAssertion requires post to sign alice in at the registered address,
// signed with the published certificate.
func requireAssertion(t *testing.T, post *werbotv1.ConsolePost, inResponseTo string) {
	t.Helper()
	idp := samlIDP(t)
	block, _ := pem.Decode([]byte(idp.GetCertPem()))
	require.NotNil(t, block)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	doc, err := base64.StdEncoding.DecodeString(post.GetSamlResponse())
	require.NoError(t, err)
	got := samltest.Verify(t, doc, cert)
	require.Equal(t, consoleACS, post.GetAcsUrl())
	require.Equal(t, consoleACS, got.Recipient)
	require.Equal(t, consoleSP, got.Audience)
	require.Equal(t, idp.GetEntityId(), got.Issuer)
	require.Equal(t, inResponseTo, got.InResponseTo)
	require.Equal(t, st.AliceID.String(), got.NameID)
	require.WithinDuration(t, time.Now(), got.IssueInstant, time.Minute)
}

// assertUnknownSP expects the one answer to everything that names no console.
func assertUnknownSP(t *testing.T, r reply, why string) {
	t.Helper()
	assert.Equal(t, http.StatusNotFound, r.code, why)
	assert.Equal(t, "unknown service provider\n", r.body, why)
	assert.False(t, r.header.Get("Location") != "", "%s: a redirect", why)
}

// TestRedteamSAMLForeignACS (К3 §7 checks 30, 32): a request that names
// another answer address than the registered one is refused, and the address is
// no destination.
func TestRedteamSAMLForeignACS(t *testing.T) {
	id := newConsole(t)
	requireSignOn(t, id)
	assertUnknownSP(t, signOn(t, st.OrgID, consoleSP, consoleACS+"/other"), "another path")
	assertUnknownSP(t, signOn(t, st.OrgID, consoleSP, "https://other.example.test/acs"), "another host")
	assert.Equal(t, 1, audits(t, "idp.saml.assertion", id), "only alice's sign-in")
}

// TestRedteamSAMLUnknownSP (К3 §7 check 31): a service provider without a
// console in the organization, and a known one at an unknown organization, get
// the same answer.
func TestRedteamSAMLUnknownSP(t *testing.T) {
	id := newConsole(t)
	requireSignOn(t, id)
	assertUnknownSP(t, signOn(t, st.OrgID, "https://other.example.test/metadata", consoleACS), "an unknown service provider")
	assertUnknownSP(t, signOn(t, uuid.New(), consoleSP, consoleACS), "an unknown organization")
	assert.Equal(t, 1, audits(t, "idp.saml.assertion", id), "only alice's sign-in")
}

// TestRedteamSAMLDeniedUser (К3 §7 check 36): for a member without a binding,
// an admin too, the console does not exist: no assertion, none in the audit log.
func TestRedteamSAMLDeniedUser(t *testing.T) {
	id := newConsole(t)
	post, err := openConsole(t, st.Edge, id, "", "")
	require.NoError(t, err)
	requireAssertion(t, post, "")
	require.Equal(t, 1, audits(t, "idp.saml.assertion", id), "alice's sign-in is audited")

	post, err = openConsole(t, bob, id, "", "")
	assert.True(t, post == nil, "bob gets an answer") // it would hold the assertion: never print it
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, missing := openConsole(t, bob, uuid.New(), "", "")
	require.Error(t, missing)
	assert.EqualError(t, err, missing.Error(), "the answer for a console that does not exist")
	assert.Equal(t, 1, audits(t, "idp.saml.assertion", id))
}

// TestRedteamSAMLMetadataNoSecrets (К3 §7 check 27): what anybody can read of
// the identity provider are its addresses, name formats and certificates, the
// next one during a rotation too: no private key, nothing of a console or a
// person.
func TestRedteamSAMLMetadataNoSecrets(t *testing.T) {
	id := newConsole(t)
	samlIDP(t) // the first read makes the key
	_, err := appService(st.Edge).RotateSAMLKey(t.Context(), connect.NewRequest(&werbotv1.RotateSAMLKeyRequest{}))
	require.NoError(t, err)
	ctx := context.WithoutCancel(t.Context())
	t.Cleanup(func() {
		_, err := st.DB.Exec(ctx, `UPDATE saml_idp_key SET next_cert_pem = NULL, next_key_ciphertext = NULL, next_key_id = NULL WHERE org_id = $1`, st.OrgID)
		assert.NoError(t, err)
	})
	idp := samlIDP(t)
	want := slices.Clone(console.NameIDFormats)
	for _, certPEM := range []string{idp.GetCertPem(), idp.GetNextCertPem()} {
		block, _ := pem.Decode([]byte(certPEM))
		require.NotNil(t, block)
		want = append(want, base64.StdEncoding.EncodeToString(block.Bytes))
	}

	r := visit(t, st.NewAPI(st.Edge.BaseURL, ""), "/saml/"+st.OrgID.String()+"/metadata")
	require.Equal(t, http.StatusOK, r.code)
	got := xmlTexts(t, r.body)
	slices.Sort(got)
	slices.Sort(want)
	assert.True(t, slices.Equal(want, got), "the metadata hold %d texts, want the two certificates and the name formats only", len(got))
	for name, hidden := range map[string]string{
		"a private key": "PRIVATE KEY", "the console": id.String(), "its name": "rt-idp-console", "its service provider": "sp.example.test",
		"a person": st.AliceID.String(), "an email": aliceEmail,
	} {
		assert.False(t, strings.Contains(r.body, hidden), "the metadata show %s", name)
	}
}

// xmlTexts are the texts between the tags of doc.
func xmlTexts(t *testing.T, doc string) (texts []string) {
	t.Helper()
	d := xml.NewDecoder(strings.NewReader(doc))
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return texts
		}
		require.NoError(t, err)
		if text, ok := tok.(xml.CharData); ok && strings.TrimSpace(string(text)) != "" {
			texts = append(texts, strings.TrimSpace(string(text)))
		}
	}
}
