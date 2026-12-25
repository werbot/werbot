package azureportal

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	azureportalv1 "github.com/werbot/werbot/gen/werbot/connector/azure_portal/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/console"
)

const tenant = "0a1b2c3d-0000-4000-8000-000000000001"

func TestAzurePortalRegistered(t *testing.T) {
	ty, ok := connector.Lookup("azure_portal")
	require.True(t, ok)
	assert.Equal(t, connector.CategoryClouds, ty.Category)
	assert.Equal(t, "L1", ty.Level)
	assert.Equal(t, []string{"azure_portal.connect"}, ty.Actions)
	assert.Empty(t, ty.Kinds, "no gateway session")
	assert.Empty(t, ty.Credentials)
	_, ok, err := ty.EndpointOf([]byte(`{}`))
	require.NoError(t, err)
	assert.False(t, ok, "nothing to dial")
}

func TestAzurePortalDefaults(t *testing.T) {
	c := &azureportalv1.Config{TenantId: strings.ToUpper(tenant)}
	require.NoError(t, Validate(c))
	assert.Equal(t, tenant, c.GetTenantId(), "a tenant id is written in lower case")
	assert.Equal(t, "https://login.microsoftonline.com/"+tenant+"/", c.GetSpEntityId())
	assert.Equal(t, "https://login.microsoftonline.com/login.srf", c.GetAcsUrl())
	assert.Equal(t, console.NameIDPersistent, c.GetNameIdFormat())
	assert.Equal(t, map[string]string{"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress": "email"}, c.GetAttributes())

	// An older federation keeps its own audience, also with a domain.
	for _, id := range []string{tenant, "contoso.example.test"} {
		c = &azureportalv1.Config{TenantId: id, SpEntityId: "urn:federation:MicrosoftOnline", AcsUrl: "https://sp.example.test/acs",
			Attributes: map[string]string{"mail": "email"}}
		require.NoError(t, Validate(c), id)
		assert.Equal(t, "urn:federation:MicrosoftOnline", c.GetSpEntityId())
		assert.Equal(t, "https://sp.example.test/acs", c.GetAcsUrl())
		assert.Equal(t, map[string]string{"mail": "email"}, c.GetAttributes())
	}
}

func TestAzurePortalValidate(t *testing.T) {
	const sp = "urn:federation:MicrosoftOnline"
	require.NoError(t, Validate(&azureportalv1.Config{TenantId: "contoso.example.test", SpEntityId: sp}))
	require.EqualError(t, Validate(&azureportalv1.Config{TenantId: "contoso.example.test"}),
		"sp_entity_id is required when tenant_id is a domain")
	for _, id := range []string{"", "a b", "contoso", "contoso..test", "-a.test", "a.test/x", "a.test?x", "192.0.2.1", "{" + tenant + "}", "urn:uuid:" + tenant,
		strings.ReplaceAll(tenant, "-", ""), strings.Repeat("a.", 126) + "ab"} {
		assert.EqualError(t, Validate(&azureportalv1.Config{TenantId: id, SpEntityId: sp}), "tenant_id must be a tenant id or domain", id)
	}
	require.NoError(t, Validate(&azureportalv1.Config{TenantId: strings.Repeat("a.", 125) + "abc", SpEntityId: sp}), "253 bytes")
	require.EqualError(t, Validate(&azureportalv1.Config{TenantId: tenant, AcsUrl: "http://sp.example.test/"}), "acs_url must be an https URL")
	assert.Error(t, Validate(wrapperspb.String("x")))
}

// The default audience of a tenant is refused for another one: it is stored
// with the config, so it stays when only tenant_id changes.
func TestAzurePortalTenantChange(t *testing.T) {
	const other = "0a1b2c3d-0000-4000-8000-000000000002"
	c := &azureportalv1.Config{TenantId: tenant}
	require.NoError(t, Validate(c))
	old := c.GetSpEntityId()
	require.NoError(t, Validate(c), "the stored config of the same tenant")

	const want = "sp_entity_id names another tenant than tenant_id: leave it empty for the default of tenant_id"
	for _, id := range []string{old, strings.ToUpper(old)} {
		c = &azureportalv1.Config{TenantId: other, SpEntityId: id}
		require.EqualError(t, Validate(c), want)
		assert.Equal(t, id, c.GetSpEntityId(), "refused, not rewritten")
	}

	c = &azureportalv1.Config{TenantId: other}
	require.NoError(t, Validate(c))
	assert.Equal(t, "https://login.microsoftonline.com/"+other+"/", c.GetSpEntityId(), "an empty field gets the new default")
	require.NoError(t, Validate(&azureportalv1.Config{TenantId: tenant, SpEntityId: strings.ToUpper(old)}), "letter case")
	for _, id := range []string{other, "contoso.example.test"} {
		require.NoError(t, Validate(&azureportalv1.Config{TenantId: id, SpEntityId: "urn:federation:MicrosoftOnline"}), id)
	}
	require.NoError(t, Validate(&azureportalv1.Config{TenantId: "contoso.example.test", SpEntityId: old}), "a domain does not tell its tenant id")
}

// Members write their own name, so the claim that names a guest to Microsoft
// carries the email only. Other names take every source.
func TestAzurePortalEmailClaim(t *testing.T) {
	const claim = "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress"
	const want = "the emailaddress claim takes the source email only"
	config := func(attrs map[string]string) *azureportalv1.Config {
		return &azureportalv1.Config{TenantId: tenant, Attributes: attrs}
	}
	for _, name := range []string{claim, strings.ToUpper(claim), claim + " "} {
		require.NoError(t, Validate(config(map[string]string{name: "email", "display": "name", "teams": "groups"})), name)
		for _, source := range []string{"name", "groups", "user_id", "org_id", "phone"} {
			assert.EqualError(t, Validate(config(map[string]string{name: source, "mail": "email"})), want, "%s = %s", name, source)
		}
	}
	assert.EqualError(t, Validate(config(map[string]string{claim: "email", strings.ToUpper(claim): "name"})), want)
}
