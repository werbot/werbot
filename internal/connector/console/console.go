// Package console holds what the cloud console types (gcp_console,
// azure_portal) share: a console is a SAML service provider the organization's
// identity provider signs its members in to, without a gateway session.
package console

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/werbot/werbot/internal/connector"
)

// NameID formats of an assertion: persistent and unspecified carry the user
// id, emailAddress the email.
const (
	NameIDPersistent  = "urn:oasis:names:tc:SAML:2.0:nameid-format:persistent"
	NameIDEmail       = "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress"
	NameIDUnspecified = "urn:oasis:names:tc:SAML:1.1:nameid-format:unspecified"
)

// Limits of a console config.
const (
	maxEntityID      = 1024
	maxACSURL        = 2048
	maxAttributes    = 16
	maxAttributeName = 256
)

var (
	// NameIDFormats are the formats a console may ask for; read only.
	NameIDFormats = []string{NameIDPersistent, NameIDEmail, NameIDUnspecified}
	// Sources are what an assertion attribute may carry of the user: groups
	// are the team names; read only.
	Sources = []string{"email", "name", "groups", "user_id", "org_id"}
)

// Validate checks the service provider of a console config and sets
// *nameIDFormat "" to persistent. attrs maps attribute names to Sources.
func Validate(spEntityID, acsURL string, nameIDFormat *string, attrs map[string]string) error {
	if err := validateAddresses(spEntityID, acsURL); err != nil {
		return err
	}
	if *nameIDFormat == "" {
		*nameIDFormat = NameIDPersistent
	}
	if !slices.Contains(NameIDFormats, *nameIDFormat) {
		return errors.New("unknown name_id_format")
	}
	return validateAttributes(attrs)
}

// validateAddresses checks the entity ID and the ACS URL. Both are compared
// exactly at a sign-in, so white space pasted around them is refused here.
func validateAddresses(spEntityID, acsURL string) error {
	if strings.TrimSpace(spEntityID) != spEntityID {
		return errors.New("sp_entity_id must not start or end with white space")
	}
	if strings.TrimSpace(acsURL) != acsURL {
		return errors.New("acs_url must not start or end with white space")
	}
	if !validText(spEntityID, maxEntityID) {
		return errors.New("sp_entity_id must be 1 to 1024 characters without control characters")
	}
	if !validACS(acsURL) {
		return errors.New("acs_url must be an https URL")
	}
	return nil
}

func validateAttributes(attrs map[string]string) error {
	if len(attrs) == 0 || len(attrs) > maxAttributes {
		return fmt.Errorf("attributes: need 1 to %d", maxAttributes)
	}
	for _, name := range slices.Sorted(maps.Keys(attrs)) {
		if !validText(name, maxAttributeName) {
			return errors.New("attribute names must be 1 to 256 characters without control characters")
		}
		if !slices.Contains(Sources, attrs[name]) {
			return fmt.Errorf("unknown attribute source %s", attrs[name])
		}
	}
	return nil
}

// validText reports whether s has 1 to limit characters, none of them a
// control character.
func validText(s string, limit int) bool {
	return s != "" && utf8.RuneCountInString(s) <= limit && !strings.ContainsFunc(s, unicode.IsControl)
}

// validACS reports whether s is an https URL of at most 2048 bytes with a
// host, without userinfo or fragment.
func validACS(s string) bool {
	u, err := url.Parse(s)
	return err == nil && len(s) <= maxACSURL && !strings.Contains(s, "#") &&
		u.Scheme == "https" && u.User == nil && connector.ValidHost(u.Hostname())
}
