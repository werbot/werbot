package presets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

const (
	maxDisplayName = 64
	maxLaunchHint  = 512
	maxRules       = 200
	maxPath        = 256
)

var (
	nameRe      = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	iconRe      = regexp.MustCompile(`^[a-z0-9-]{0,64}$`)
	methodRe    = regexp.MustCompile(`^[A-Z]{1,16}$`)
	jsonFieldRe = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,63}$`)
	claimRe     = jsonFieldRe
	maskRe      = regexp.MustCompile(`^(\*\*\.)?(\*|[A-Za-z0-9_-]+)(\.(\*|[A-Za-z0-9_-]+))*$`)
	// tokenRe is an RFC 9110 token, the syntax of a header name.
	tokenRe = regexp.MustCompile("^[-!#$%&'*+.^_`|~0-9A-Za-z]+$")
	// identityRe is printable ASCII with no braces but those of {login} and {role}.
	identityRe = regexp.MustCompile(`^(\{login\}|\{role\}|[ -z|~])+$`)
	// globRe starts with "/", has no "[" or "\" and only closed, unnested braces.
	globRe = regexp.MustCompile(`^/([^\[\\{}]|\{[^\[\\{}]*\})*$`)
)

// reservedClaims say who the user is and what a token is for: a role in one of
// them would take its place.
var reservedClaims = []string{
	"iss", "sub", "aud", "exp", "iat", "nbf", "jti", "nonce", "azp", "sid", "at_hash", "auth_time", "amr", "acr",
	"org_id", "email", "name",
}

var credentialKinds = []string{
	"none", string(connector.CredentialAPIKey), string(connector.CredentialBasic), string(connector.CredentialHeaders),
	string(connector.CredentialCookie), string(connector.CredentialClientCert),
}

// invalid names the field of a preset file that is wrong.
func invalid(field string) error { return errors.New("invalid " + field) }

// parse decodes and checks the preset file name.json.
func parse(name string, b []byte) (Preset, error) {
	var p Preset
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return Preset{}, err
	}
	if _, err := d.Token(); err != io.EOF {
		return Preset{}, errors.New("trailing data")
	}
	if p.Name != name || !nameRe.MatchString(name) {
		return Preset{}, invalid("name")
	}
	for _, check := range []func(Preset) error{checkCard, checkInject, checkOIDC, checkRoleMap, checkRules, checkPolicy} {
		if err := check(p); err != nil {
			return Preset{}, err
		}
	}
	return p, nil
}

// checkCard checks what the list of resource types shows.
func checkCard(p Preset) error {
	switch n := utf8.RuneCountInString(p.DisplayName); {
	case n == 0 || n > maxDisplayName:
		return invalid("display_name")
	case !slices.Contains([]string{ModeJWT, ModeHeader, ModeOIDC, ModeToken}, p.SSOMode):
		return invalid("sso_mode")
	case !iconRe.MatchString(p.Icon):
		return invalid("icon")
	case !slices.Contains(connector.Categories, connector.Category(p.Category)):
		return invalid("category")
	case p.DefaultPort == 0:
		return invalid("default_port")
	case len(p.LaunchHint) > maxLaunchHint:
		return invalid("launch_hint")
	case p.Upstream != "" && !httpsOrigin(p.Upstream):
		return invalid("upstream")
	}
	return nil
}

// httpsOrigin reports whether s is https://host[:port] and nothing more.
func httpsOrigin(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Hostname() != "" && s == "https://"+u.Host
}

func checkInject(p Preset) error {
	in := p.Inject
	switch {
	case !slices.Contains(credentialKinds, in.Credential):
		return invalid("inject.credential")
	case !allTokens(in.Headers):
		return invalid("inject.headers")
	case in.JWTHeader != "" && in.JWTHeader != "Authorization":
		return invalid("inject.jwt_header")
	case !allTokens(p.Strip):
		return invalid("strip")
	case p.SSOMode == ModeHeader:
		return checkIdentity(p)
	case len(in.Identity) > 0:
		return invalid("inject.identity")
	case in.HeaderCheck != "":
		return invalid("inject.header_check")
	case in.SecretHeader != "":
		return invalid("inject.secret_header")
	}
	return nil
}

// checkIdentity checks the headers of the header mode.
func checkIdentity(p Preset) error {
	in := p.Inject
	if len(in.Identity) == 0 {
		return invalid("inject.identity")
	}
	for header, template := range in.Identity {
		if !tokenRe.MatchString(header) || !identityRe.MatchString(template) {
			return invalid("inject.identity")
		}
		if strings.Contains(template, "{role}") && p.RoleMap == nil {
			return invalid("role_map: {role} needs it")
		}
	}
	return checkHeaderCheck(in)
}

// checkHeaderCheck pairs the check "secret" with the name of its header.
func checkHeaderCheck(in Inject) error {
	if !slices.Contains([]string{CheckSecret, CheckAllowlist, CheckNone}, in.HeaderCheck) {
		return invalid("inject.header_check")
	}
	if secret := in.HeaderCheck == CheckSecret; secret != (in.SecretHeader != "") || secret && !tokenRe.MatchString(in.SecretHeader) {
		return invalid("inject.secret_header")
	}
	return nil
}

// checkOIDC checks what only the mode "oidc" takes: the path of the redirect
// URI, which it needs, and pkce.
func checkOIDC(p Preset) error {
	path := p.OIDCRedirectPath
	switch {
	case p.SSOMode != ModeOIDC && p.PKCE != nil:
		return invalid("pkce")
	case p.SSOMode != ModeOIDC && path != "":
		return invalid("oidc_redirect_path")
	case p.SSOMode == ModeOIDC && (!strings.HasPrefix(path, "/") || len(path) > maxPath || strings.ContainsAny(path, "?#")):
		return invalid("oidc_redirect_path")
	}
	return nil
}

func checkRoleMap(p Preset) error {
	r := p.RoleMap
	if r == nil {
		return nil
	}
	if !validTarget(r.Target, p.SSOMode) {
		return invalid("role_map.target")
	}
	if len(r.Roles) > 0 && !slices.Contains(r.Roles, r.Default) {
		return invalid("role_map.default")
	}
	return nil
}

// validTarget reports whether target is where mode can put a role.
func validTarget(target, mode string) bool {
	kind, name, _ := strings.Cut(target, ":")
	switch {
	case kind == "claim" && (mode == ModeJWT || mode == ModeOIDC):
		return claimRe.MatchString(name) && !slices.Contains(reservedClaims, name)
	case kind == "header" && mode == ModeHeader:
		return tokenRe.MatchString(name)
	}
	return false
}

func checkRules(p Preset) error {
	if len(p.PathRules) > maxRules {
		return invalid("path_rules: more than 200")
	}
	for i, r := range p.PathRules {
		if !validRule(r) {
			return invalid(fmt.Sprintf("path_rules[%d]", i))
		}
	}
	return nil
}

func validRule(r Rule) bool {
	for _, m := range r.Methods {
		if !methodRe.MatchString(m) {
			return false
		}
	}
	if (r.JSONField != "") != (len(r.Values) > 0) || r.JSONField != "" && !jsonFieldRe.MatchString(r.JSONField) {
		return false
	}
	return globRe.MatchString(r.Glob) && shellclass.Valid(shellclass.Class(r.Class))
}

// checkPolicy checks the masked fields, the approval classes and the budget.
func checkPolicy(p Preset) error {
	if slices.ContainsFunc(p.MaskJSON, func(s string) bool { return !maskRe.MatchString(s) }) {
		return invalid("mask_json")
	}
	if slices.ContainsFunc(p.Approval, func(c string) bool { return !shellclass.Valid(shellclass.Class(c)) }) {
		return invalid("approval")
	}
	if p.Budget.PerHour < 0 || p.Budget.PerMinute < 0 {
		return invalid("budget")
	}
	return nil
}

func allTokens(names []string) bool {
	return !slices.ContainsFunc(names, func(n string) bool { return !tokenRe.MatchString(n) })
}
