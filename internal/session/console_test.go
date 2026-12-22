package session

import (
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	azureportalv1 "github.com/werbot/werbot/gen/werbot/connector/azure_portal/v1"
	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector/console"
	"github.com/werbot/werbot/internal/samlidp"
	"github.com/werbot/werbot/internal/samlidp/samltest"
)

// A member with access gets the signed assertion for the registered service
// provider, and the opening is audited without it.
func TestOpenConsoleGCP(t *testing.T) {
	e := newConsoleEnv(t)
	id := e.gcp(t)
	e.exec(t, "UPDATE user_session SET created_at = now() - interval '3 hours', mfa_at = now() WHERE id = $1", e.userSession)
	p := e.browser()
	p.MFAAt = new(time.Now())
	res, err := e.open(t, p, &werbotv1.OpenConsoleRequest{ResourceId: id.String()})
	require.NoError(t, err)
	assert.Equal(t, testACS, res.GetPost().GetAcsUrl())
	assert.Equal(t, "https://console.cloud.google/", res.GetPost().GetRelayState())

	got := e.verify(t, res.GetPost())
	assert.Equal(t, samltest.Parsed{
		Issuer: idpPublicURL + "/saml/" + e.f.OrgID.String() + "/metadata", Audience: testSP, Recipient: testACS,
		NameID: e.f.MemberID.String(), NameIDFormat: console.NameIDPersistent, AuthnContext: got.AuthnContext,
		NotBefore: got.NotBefore, NotOnOrAfter: got.NotOnOrAfter, IssueInstant: got.IssueInstant, AuthnInstant: got.AuthnInstant,
		Attributes: map[string][]string{"email": {memberEmail}, "groups": {"dev", "ops"}},
	}, got)
	assert.WithinDuration(t, time.Now().Add(-3*time.Hour), got.AuthnInstant, time.Minute, "the sign-in to Werbot, not the second factor")
	assert.Equal(t, []consoleAsk{{p, id, netip.MustParseAddr(testClient)}}, e.fake.asked, "the rule is asked about the caller")

	var data, target string
	require.NoError(t, e.pool.QueryRow(t.Context(), `SELECT data::text, target_id FROM audit_event
		WHERE action = 'idp.saml.assertion' AND org_id = $1 AND actor_user_id = $2 AND ip = $3`, e.f.OrgID, e.f.MemberID, testClient).Scan(&data, &target))
	assert.JSONEq(t, `{"sp": "`+testSP+`", "acs_url": "`+testACS+`", "resource_id": "`+id.String()+`"}`, data)
	assert.Equal(t, id.String(), target)
}

// A field that a newer server has stored does not close the console.
func TestOpenConsoleUnknownField(t *testing.T) {
	e := newConsoleEnv(t)
	id := e.gcp(t)
	e.exec(t, `UPDATE resource SET config = config || '{"fieldOfANewerServer": true}' WHERE id = $1`, id)
	res, err := e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: id.String()})
	require.NoError(t, err)
	assert.Equal(t, testSP, e.verify(t, res.GetPost()).Audience)
}

// Without a request the Azure portal is only opened; an answer to a request
// carries its id.
func TestOpenConsoleAzureURL(t *testing.T) {
	e := newConsoleEnv(t)
	id := e.azure(t).String()
	res, err := e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: id})
	require.NoError(t, err)
	assert.Equal(t, "https://portal.azure.com/"+testTenant, res.GetUrl())
	assert.Nil(t, res.GetPost())
	assert.Len(t, e.fake.asked, 1, "the address is behind the access rule too")
	assert.Zero(t, e.assertions(t))

	res, err = e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: id, InResponseTo: "_r1", RelayState: "state 1"})
	require.NoError(t, err)
	assert.Equal(t, azureACS, res.GetPost().GetAcsUrl())
	assert.Equal(t, "state 1", res.GetPost().GetRelayState())
	got := e.verify(t, res.GetPost())
	assert.Equal(t, []string{"_r1", azureSP, azureACS, e.f.MemberID.String(), console.NameIDPersistent},
		[]string{got.InResponseTo, got.Audience, got.Recipient, got.NameID, got.NameIDFormat})
	assert.Equal(t, map[string][]string{azureEmail: {memberEmail}}, got.Attributes)
	assert.Equal(t, 1, e.assertions(t))
}

// A sign-in that a service provider started goes to the registered address of
// the resource; its RelayState comes back unchanged, none stays none.
func TestOpenConsoleUsesRegisteredACS(t *testing.T) {
	e := newConsoleEnv(t)
	id := e.gcp(t)
	other := e.console(t, e.f.OrgID, "gcp2", "gcp_console", &gcpconsolev1.Config{SpEntityId: testSP + "2", AcsUrl: testACS + "2"})
	for resource, want := range map[uuid.UUID][2]string{id: {testACS, testSP}, other: {testACS + "2", testSP + "2"}} {
		for _, relay := range []string{"", "https://elsewhere.example.test/acs"} {
			res, err := e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: resource.String(), InResponseTo: "_r2", RelayState: relay})
			require.NoError(t, err)
			assert.Equal(t, want[0], res.GetPost().GetAcsUrl())
			assert.Equal(t, relay, res.GetPost().GetRelayState())
			got := e.verify(t, res.GetPost()) // the envelope's Destination equals Recipient
			assert.Equal(t, want, [2]string{got.Recipient, got.Audience})
			assert.Equal(t, "_r2", got.InResponseTo)
		}
	}
}

// Every NameID format and attribute source carries its fact of the user; an
// attribute without a value is not sent.
func TestOpenConsoleSubject(t *testing.T) {
	e := newConsoleEnv(t)
	cfg := &gcpconsolev1.Config{SpEntityId: testSP, AcsUrl: testACS, NameIdFormat: console.NameIDEmail,
		Attributes: map[string]string{"m": "email", "n": "name", "g": "groups", "u": "user_id", "o": "org_id"}}
	open := func(id uuid.UUID) samltest.Parsed {
		res, err := e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: id.String()})
		require.NoError(t, err)
		return e.verify(t, res.GetPost())
	}
	got := open(e.console(t, e.f.OrgID, "mail", "gcp_console", cfg))
	assert.Equal(t, []string{memberEmail, console.NameIDEmail}, []string{got.NameID, got.NameIDFormat})
	assert.Equal(t, map[string][]string{"m": {memberEmail}, "n": {"Alice"}, "g": {"dev", "ops"},
		"u": {e.f.MemberID.String()}, "o": {e.f.OrgID.String()}}, got.Attributes)

	cfg.NameIdFormat = console.NameIDUnspecified
	e.fake.user = ConsoleUser{}
	got = open(e.console(t, e.f.OrgID, "id", "gcp_console", cfg))
	assert.Equal(t, []string{e.f.MemberID.String(), console.NameIDUnspecified}, []string{got.NameID, got.NameIDFormat})
	assert.Equal(t, map[string][]string{"u": {e.f.MemberID.String()}, "o": {e.f.OrgID.String()}}, got.Attributes)
}

// An assertion lives five minutes from now.
func TestOpenConsoleAssertionExpiry(t *testing.T) {
	e := newConsoleEnv(t)
	res, err := e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: e.gcp(t).String()})
	require.NoError(t, err)
	got := e.verify(t, res.GetPost())
	assert.Equal(t, 5*time.Minute, got.NotOnOrAfter.Sub(got.IssueInstant))
	assert.Equal(t, samlidp.ClockSkew, got.IssueInstant.Sub(got.NotBefore))
}

// The stored key signs, not the next one of a rotation.
func TestOpenConsoleSignsWithCurrentKey(t *testing.T) {
	e := newConsoleEnv(t)
	owner := e.f.Principal(e.f.OwnerID)
	info, err := e.idp.RotateKey(t.Context(), owner, false, "")
	require.NoError(t, err)
	require.NotEmpty(t, info.NextCertPEM)
	res, err := e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: e.gcp(t).String()})
	require.NoError(t, err)
	e.verify(t, res.GetPost()) // with the current certificate
}

// A person whose Azure tenant is a domain is sent to that domain.
func TestOpenConsoleAzureDomain(t *testing.T) {
	e := newConsoleEnv(t)
	id := e.console(t, e.f.OrgID, "azure", "azure_portal", &azureportalv1.Config{TenantId: "contoso.example.test", SpEntityId: "urn:federation:MicrosoftOnline"})
	res, err := e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: id.String()})
	require.NoError(t, err)
	assert.Equal(t, "https://portal.azure.com/contoso.example.test", res.GetUrl())
}
