package app

import (
	"context"
	"encoding/pem"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/connector/console"
	"github.com/werbot/werbot/internal/samlidp"
	"github.com/werbot/werbot/internal/samlidp/samltest"
)

// A member signs in to the clouds through Werbot, from Werbot and from the
// cloud, and the cloud verifies who it is with the certificates of the
// metadata. The signing key changes in the middle: both certificates are
// published before the next one signs. Of two browser sessions, the one that
// opens the console says when the member signed in. Azure opens only while the
// member's email is verified.
func TestSAMLConsoleE2E(t *testing.T) {
	a := startServerOnly(t)
	ctx := context.Background()
	gcp, azure := startSP(t, gcpEntity), startSP(t, azureEntity)
	gcpID, azureID := a.addConsoleOf(t, gcp), a.addConsoleOf(t, azure)
	a.opsTeam(t)
	info := a.idpInfo(t)
	gcp.learn(t, info.GetMetadataUrl())
	azure.learn(t, info.GetMetadataUrl())
	require.Len(t, gcp.certs, 1)
	assert.Equal(t, info.GetEntityId(), gcp.idp.EntityID)
	old := gcp.certs[0]
	assert.Equal(t, info.GetCertPem(), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: old.Raw})))
	started := a.backdate(t, 2*time.Hour)
	later := werbotv1connect.NewAppServiceClient(login(t, a.url, "alice@example.com").hc, a.url)
	laterStarted := a.backdate(t, time.Hour)
	assertions := func(id uuid.UUID, sp string) int {
		return a.count(t, `SELECT count(*) FROM audit_event WHERE action = 'idp.saml.assertion'
			AND target_id = $1 AND actor_user_id = $2 AND data->>'sp' = $3`, id.String(), a.alice, sp)
	}

	// The sign-in starts at Werbot.
	got := signInTo(t, a.apps, gcp, &werbotv1.OpenConsoleRequest{ResourceId: gcpID.String()})
	assert.Equal(t, info.GetEntityId(), got.Issuer)
	assert.Equal(t, gcpEntity, got.Audience)
	assert.Equal(t, gcp.URL+"/acs", got.Recipient)
	assert.Empty(t, got.InResponseTo)
	assert.Equal(t, a.alice, got.NameID)
	assert.Equal(t, console.NameIDPersistent, got.NameIDFormat)
	assert.Equal(t, map[string][]string{"email": {"alice@example.com"}, "groups": {"ops"}}, got.Attributes)
	assert.True(t, got.AuthnInstant.Equal(started), "the start of the browser session: %s, not %s", got.AuthnInstant, started)
	assert.Equal(t, "https://console.cloud.google/", got.relayState)
	assert.True(t, got.cert.Equal(old))
	assert.Equal(t, 1, assertions(gcpID, gcpEntity))
	got = signInTo(t, later, gcp, &werbotv1.OpenConsoleRequest{ResourceId: gcpID.String()})
	assert.True(t, got.AuthnInstant.Equal(laterStarted), "the start of the other browser session: %s, not %s", got.AuthnInstant, laterStarted)

	// The next key: published beside the current one, which goes on signing.
	next, err := a.apps.RotateSAMLKey(ctx, connect.NewRequest(&werbotv1.RotateSAMLKeyRequest{}))
	require.NoError(t, err)
	gcp.learn(t, info.GetMetadataUrl())
	azure.learn(t, info.GetMetadataUrl())
	require.Len(t, azure.certs, 2)
	assert.True(t, azure.certs[0].Equal(old))
	assert.Equal(t, next.Msg.GetNextCertPem(), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: azure.certs[1].Raw})))

	// Azure goes by the email: until alice has proven hers, neither the portal
	// nor an assertion.
	emailRefused := func(why string) {
		t.Helper()
		before := assertions(azureID, azureEntity)
		for _, req := range []*werbotv1.OpenConsoleRequest{{ResourceId: azureID.String()}, a.consolePage(t, azure.redirected(t, a.web))} {
			_, err := a.apps.OpenConsole(ctx, connect.NewRequest(req))
			assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), why)
			assert.ErrorContains(t, err, "your email is not verified", why)
		}
		assert.Equal(t, before, assertions(azureID, azureEntity), why)
	}
	emailRefused("the email of the setup")
	a.verifyEmail(t)

	// The sign-in starts at the cloud. Werbot alone only opens the portal.
	res, err := a.apps.OpenConsole(ctx, connect.NewRequest(&werbotv1.OpenConsoleRequest{ResourceId: azureID.String()}))
	require.NoError(t, err)
	assert.Equal(t, "https://portal.azure.com/"+azureTenant, res.Msg.GetUrl())
	assert.Zero(t, assertions(azureID, azureEntity))
	req := a.consolePage(t, azure.redirected(t, a.web))
	assert.Equal(t, azureID.String(), req.GetResourceId(), "the console of the request's issuer")
	got = signInTo(t, a.apps, azure, req)
	assert.Equal(t, info.GetEntityId(), got.Issuer)
	assert.Equal(t, azureEntity, got.Audience)
	assert.Equal(t, azure.URL+"/acs", got.Recipient)
	assert.Equal(t, azure.request(), got.InResponseTo)
	assert.Equal(t, a.alice, got.NameID)
	assert.Equal(t, console.NameIDPersistent, got.NameIDFormat)
	assert.Equal(t, map[string][]string{"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress": {"alice@example.com"}}, got.Attributes)
	assert.True(t, got.AuthnInstant.Equal(started), "the start of the browser session")
	assert.Equal(t, relayState, got.relayState)
	assert.True(t, got.cert.Equal(old), "the current key signs until the promotion")
	assert.Equal(t, 1, assertions(azureID, azureEntity))

	// The promotion names the certificate; the clouds know it already.
	_, err = a.apps.RotateSAMLKey(ctx, connect.NewRequest(&werbotv1.RotateSAMLKeyRequest{Promote: true, NextCertPem: next.Msg.GetNextCertPem()}))
	require.NoError(t, err)
	got = signInTo(t, a.apps, azure, a.consolePage(t, azure.redirected(t, a.web)))
	assert.Equal(t, azure.request(), got.InResponseTo)
	assert.True(t, got.cert.Equal(azure.certs[1]), "the new certificate verifies")
	_, err = samltest.Check([]byte(got.plain), old)
	assert.Error(t, err, "the old certificate does not")
	azure.learn(t, info.GetMetadataUrl())
	require.Len(t, azure.certs, 1)
	assert.False(t, azure.certs[0].Equal(old), "the old certificate is gone")

	// An email that nobody has proven: the same browser session no longer opens Azure.
	// The profile takes a new one only after its owner confirms it, so the row changes here.
	_, err = a.sys.Exec(ctx, "UPDATE users SET email = 'alice2@example.com', email_verified_at = NULL WHERE id = $1", a.alice)
	require.NoError(t, err)
	emailRefused("a changed email")
	signInTo(t, a.apps, gcp, &werbotv1.OpenConsoleRequest{ResourceId: gcpID.String()})
}

// The same sign-in from the cloud when the users reach only `werbot web`: the metadata, the
// request in both bindings, from the site of the cloud, and the page that answers it.
func TestSAMLConsoleThroughWeb(t *testing.T) {
	a := startServerAt(t, freeAddr(t), freeAddr(t))
	azure := startSP(t, azureEntity)
	id := a.addConsoleOf(t, azure)
	a.verifyEmail(t)
	info := a.idpInfo(t)
	require.Equal(t, a.url+"/saml/"+a.orgID(t).String()+"/metadata", info.GetMetadataUrl())
	azure.learn(t, info.GetMetadataUrl())
	require.Len(t, azure.certs, 1)

	got := signInTo(t, a.apps, azure, a.consolePage(t, azure.redirected(t, a.web)))
	assert.Equal(t, azure.request(), got.InResponseTo)
	assert.Equal(t, a.alice, got.NameID)
	assert.Equal(t, relayState, got.relayState)

	post := func(doc string) (int, string) {
		form := samltest.PostParams(doc, relayState).Encode()
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.url+"/saml/"+a.orgID(t).String()+"/sso", strings.NewReader(form))
		require.NoError(t, err)
		r.Header = http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Origin": {azure.URL}, "Sec-Fetch-Site": {"cross-site"}}
		res, err := http.DefaultTransport.RoundTrip(r)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		return res.StatusCode, res.Header.Get("Location")
	}
	doc := samltest.AuthnRequest("_posted", azureEntity, azure.URL+"/acs")
	code, location := post(doc + strings.Repeat(" ", samlidp.MaxRequestBytes-len(doc)))
	require.Equal(t, http.StatusSeeOther, code, "the largest request")
	page, err := url.Parse(location)
	require.NoError(t, err)
	req := a.consolePage(t, page)
	assert.Equal(t, id.String(), req.GetResourceId())
	assert.Equal(t, "_posted", signInTo(t, a.apps, azure, req).InResponseTo)
	code, _ = post(doc + strings.Repeat(" ", 4*samlidp.MaxRequestBytes))
	assert.Equal(t, http.StatusBadRequest, code, "too large: the answer of the server")
}

// An MFA rule holds for a console with the factor that the browser session
// recorded: after a sign-in with a recovery code the cloud gets nothing, after
// a step-up it does, with the start of the session as the time of sign-in.
func TestSAMLConsoleMFAE2E(t *testing.T) {
	a := startServerOnly(t)
	ctx := context.Background()
	gcp := startSP(t, gcpEntity)
	id := a.addConsoleOf(t, gcp)
	gcp.learn(t, a.idpInfo(t).GetMetadataUrl())
	web := newMFAClients(a.web, a.url)
	secret := enrollTOTP(t, web)
	codes, err := web.mfa.GenerateRecoveryCodes(ctx, connect.NewRequest(&werbotv1.GenerateRecoveryCodesRequest{}))
	require.NoError(t, err)
	_, err = a.api.pol.CreateMFARule(ctx, connect.NewRequest(&werbotv1.CreateMFARuleRequest{
		Name: "cloud-mfa", Subjects: &werbotv1.Subjects{AllUsers: true}, MaxAge: durationpb.New(time.Minute), Strength: "any",
		ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{id.String()}}}))
	require.NoError(t, err)

	hc, _ := jarClient(t, http.DefaultTransport)
	c := newMFAClients(hc, a.url)
	res, err := c.auth.Login(ctx, connect.NewRequest(&werbotv1.LoginRequest{Email: "alice@example.com", Password: ownerPassword}))
	require.NoError(t, err)
	_, err = c.auth.CompleteMFA(ctx, connect.NewRequest(&werbotv1.CompleteMFARequest{MfaToken: res.Msg.GetMfaToken(),
		Proof: &werbotv1.CompleteMFARequest_RecoveryCode{RecoveryCode: codes.Msg.GetCodes()[0]}}))
	require.NoError(t, err)
	started := a.backdate(t, 2*time.Hour)
	apps, req := werbotv1connect.NewAppServiceClient(hc, a.url), &werbotv1.OpenConsoleRequest{ResourceId: id.String()}
	_, err = apps.OpenConsole(ctx, connect.NewRequest(req))
	assertDenied(t, err, "mfa required", "a recovery code is no factor of a console")
	assert.Zero(t, a.count(t, "SELECT count(*) FROM audit_event WHERE action = 'idp.saml.assertion'"))

	stepUp(t, c, totpAt(t, secret, 0))
	got := signInTo(t, apps, gcp, req)
	assert.Equal(t, a.alice, got.NameID)
	assert.True(t, got.AuthnInstant.Equal(started), "the sign-in, not the step-up: %s, not %s", got.AuthnInstant, started)
}

// An agent's run token neither opens a console, nor reads or rotates the
// signing key, nor approves a sign-in to an application.
func TestAgentCannotUseIdP(t *testing.T) {
	a := startServerOnly(t)
	ctx := context.Background()
	app := a.startOIDCApp(t)
	gcp := startSP(t, gcpEntity)
	id := a.addConsoleOf(t, gcp)
	info := a.idpInfo(t)
	gcp.learn(t, info.GetMetadataUrl())
	alice := app.around(t, "alice")
	pending := app.begin(t, alice)
	_, p := a.cliLogin(t, false)
	token := (&agentRig{base: a.url, token: p.AccessToken}).runToken(t, "e2e")
	run := &http.Client{Transport: headerTransport{"Authorization", "Bearer " + token}}
	apps := werbotv1connect.NewAppServiceClient(run, a.url)

	const refused = "not allowed for agent tokens"
	_, err := apps.OpenConsole(ctx, connect.NewRequest(&werbotv1.OpenConsoleRequest{ResourceId: id.String()}))
	assertDenied(t, err, refused, "a console")
	_, err = apps.GetSAMLIdP(ctx, connect.NewRequest(&werbotv1.GetSAMLIdPRequest{}))
	assertDenied(t, err, refused, "the identity provider")
	_, err = apps.RotateSAMLKey(ctx, connect.NewRequest(&werbotv1.RotateSAMLKeyRequest{}))
	assertDenied(t, err, refused, "a rotation")
	_, err = app.approve(t, run, pending)
	assertDenied(t, err, refused, "an application login")
	assert.Zero(t, a.count(t, "SELECT count(*) FROM audit_event WHERE action IN ('idp.saml.assertion', 'idp.oidc.login', 'idp.saml_key.rotate')"))
	assert.Empty(t, a.idpInfo(t).GetNextCertPem())

	signInTo(t, a.apps, gcp, &werbotv1.OpenConsoleRequest{ResourceId: id.String()})
	u, err := app.approve(t, alice, pending)
	require.NoError(t, err, "positive control: the person approves the same login")
	assert.True(t, u.Query().Has("proof"))
}

// The identity provider is the server's alone: a pool gets its application and
// never a console, and every sign-in works while no gateway runs.
func TestIdPServerOnly(t *testing.T) {
	a := startServerOnly(t)
	ctx := context.Background()
	app := a.startOIDCApp(t)
	gcp, azure := startSP(t, gcpEntity), startSP(t, azureEntity)
	gcpID, azureID := a.addConsoleOf(t, gcp), a.addConsoleOf(t, azure)
	a.verifyEmail(t)

	snap, err := tunnelSnapshots{s: a.services(t), logger: slog.New(slog.DiscardHandler)}.Pool(ctx, &gatewayv1.Snapshot{}, a.orgID(t), a.gatewayID)
	require.NoError(t, err)
	require.Len(t, snap.GetResources(), 1)
	assert.Equal(t, app.id.String(), snap.GetResources()[0].GetId())

	info := a.idpInfo(t)
	gcp.learn(t, info.GetMetadataUrl())
	azure.learn(t, info.GetMetadataUrl())
	signInTo(t, a.apps, gcp, &werbotv1.OpenConsoleRequest{ResourceId: gcpID.String()})
	req := a.consolePage(t, azure.redirected(t, a.web))
	require.Equal(t, azureID.String(), req.GetResourceId())
	signInTo(t, a.apps, azure, req)
	assert.Equal(t, "alice@example.com", app.signIn(t, app.around(t, "alice")).userinfo["email"])
	assert.Zero(t, a.count(t, "SELECT count(*) FROM gateway_instance"), "no gateway ever enrolled")
}
