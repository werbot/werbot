package oidclogin

import (
	"encoding/json"
	"errors"
	"net/url"
	"slices"
)

var (
	errWrongIssuer   = errors.New("oidc: issuer mismatch")
	errMissingIssuer = errors.New("oidc: issuer missing")
)

// checkIss compares the iss parameter of an authorization response (RFC 9207)
// with the issuer the browser was sent to, as plain strings. A response
// without iss passes unless required: the IdP advertises the parameter.
// zitadel/oidc does not check it.
func checkIss(q url.Values, issuer string, required bool) error {
	switch iss, ok := q["iss"]; {
	case ok && !slices.Equal(iss, []string{issuer}): // a repeated iss is refused too
		return errWrongIssuer
	case !ok && required:
		return errMissingIssuer
	}
	return nil
}

// advertisesIss: body is a discovery document that advertises the iss
// parameter, a member the discovery type of zitadel/oidc leaves out.
func advertisesIss(body []byte) bool {
	var doc struct {
		Supported bool `json:"authorization_response_iss_parameter_supported"`
	}
	return json.Unmarshal(body, &doc) == nil && doc.Supported
}
