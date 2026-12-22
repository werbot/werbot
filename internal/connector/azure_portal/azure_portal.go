// Package azureportal registers the "azure_portal" resource type: the Azure
// portal opened with a SAML assertion, without a gateway session.
package azureportal

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	azureportalv1 "github.com/werbot/werbot/gen/werbot/connector/azure_portal/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/console"
)

// Addresses of Microsoft Entra ID for a SAML federation.
const (
	entityIDPrefix = "https://login.microsoftonline.com/" // with "<tenant id>/" the audience of a new federation
	defaultACS     = "https://login.microsoftonline.com/login.srf"
	emailClaim     = "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress"
	maxDomain      = 253
	uuidLen        = 36
)

// domainRe is a DNS name of two labels or more; the last one starts with a
// letter, so an IP address is none.
var domainRe = regexp.MustCompile(`^(?i:(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?)$`)

// tenantAudienceRe is the audience of a new federation with its tenant id.
var tenantAudienceRe = regexp.MustCompile(`^(?i:` + regexp.QuoteMeta(entityIDPrefix) + `([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})/)$`)

func init() {
	connector.Register(connector.Type{
		Name:      "azure_portal",
		Category:  connector.CategoryClouds,
		NewConfig: func() proto.Message { return &azureportalv1.Config{} },
		Validate:  Validate,
		Actions:   []string{"azure_portal.connect"},
		Level:     "L1",
	})
}

// Validate checks an *azureportalv1.Config (validateTenant,
// validateEmailClaim, console.Validate) and sets its defaults: the addresses
// of Microsoft Entra ID, persistent, the emailaddress claim.
func Validate(m proto.Message) error {
	c, ok := m.(*azureportalv1.Config)
	if !ok {
		return fmt.Errorf("azure_portal: unexpected config type %T", m)
	}
	if err := validateTenant(c); err != nil {
		return err
	}
	c.AcsUrl = cmp.Or(c.GetAcsUrl(), defaultACS)
	if len(c.GetAttributes()) == 0 {
		c.Attributes = map[string]string{emailClaim: "email"}
	}
	if err := validateEmailClaim(c.GetAttributes()); err != nil {
		return err
	}
	return console.Validate(c.GetSpEntityId(), c.GetAcsUrl(), &c.NameIdFormat, c.GetAttributes())
}

// validateEmailClaim refuses an emailaddress claim, in any spelling, that
// carries anything but the email. Microsoft may tell guests apart by it, and a
// member may write anything into the name, the email of another user too.
func validateEmailClaim(attrs map[string]string) error {
	for name, source := range attrs {
		if strings.EqualFold(strings.TrimSpace(name), emailClaim) && source != "email" {
			return errors.New("the emailaddress claim takes the source email only")
		}
	}
	return nil
}

// validateTenant checks tenant_id: a UUID, written in lower case, or a domain.
// An empty sp_entity_id becomes the audience of a UUID, and the audience of
// another tenant is refused: it stays in the config when only tenant_id
// changes. A domain does not tell the tenant id that audience needs.
func validateTenant(c *azureportalv1.Config) error {
	t := c.GetTenantId()
	if id, err := uuid.Parse(t); err == nil && len(t) == uuidLen { // Parse takes other notations too
		c.TenantId = id.String()
		if m := tenantAudienceRe.FindStringSubmatch(c.GetSpEntityId()); m != nil && !strings.EqualFold(m[1], c.TenantId) {
			return errors.New("sp_entity_id names another tenant than tenant_id: leave it empty for the default of tenant_id")
		}
		c.SpEntityId = cmp.Or(c.GetSpEntityId(), entityIDPrefix+c.TenantId+"/")
		return nil
	}
	if len(t) > maxDomain || !domainRe.MatchString(t) {
		return errors.New("tenant_id must be a tenant id or domain")
	}
	if c.GetSpEntityId() == "" {
		return errors.New("sp_entity_id is required when tenant_id is a domain")
	}
	return nil
}
