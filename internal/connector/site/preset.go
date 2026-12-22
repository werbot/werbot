package site

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/site/presets"
)

const (
	maxRoleRules = 32
	maxRole      = 64 // characters
)

// PresetOf is the built-in preset of cfg; false when cfg names none.
func PresetOf(cfg *sitev1.Config) (presets.Preset, bool) {
	return presets.Lookup(cfg.GetPreset())
}

// UsesJWT reports whether the upstream gets the assertion: jwt is on, or the
// preset signs users in with it.
func UsesJWT(cfg *sitev1.Config) bool {
	p, _ := PresetOf(cfg)
	return cfg.GetJwt() || p.SSOMode == presets.ModeJWT
}

// AppRole is the role in the application p of a member of teamIDs: that of
// the first role rule of one of the teams, else the default of p; "" when p
// maps no roles.
func AppRole(cfg *sitev1.Config, p presets.Preset, teamIDs []uuid.UUID) string {
	if p.RoleMap == nil {
		return ""
	}
	for _, r := range cfg.GetRoleRules() {
		if id, err := uuid.Parse(r.GetTeamId()); err == nil && slices.Contains(teamIDs, id) {
			return r.GetRole()
		}
	}
	return p.RoleMap.Default
}

// RoleClaim is the claim in which the preset of cfg puts the role of a user,
// and that role; both are "" when it puts none there. mode is the way the
// caller signs users in, presets.ModeJWT (the assertion) or presets.ModeOIDC
// (the ID token): a role goes only the way of its preset. teams lists the
// user's teams and is asked only when there is a role to find.
//
// In an ID token "groups" carries either roles or team names: when cfg has
// role rules and none is the user's, the claim is "groups" with no role, so
// that a team named like a role does not give it.
func RoleClaim(cfg *sitev1.Config, mode string, teams func() ([]uuid.UUID, error)) (claim, role string, err error) {
	p, _ := PresetOf(cfg)
	if p.SSOMode != mode || p.RoleMap == nil {
		return "", "", nil
	}
	name, ok := strings.CutPrefix(p.RoleMap.Target, "claim:")
	if !ok {
		return "", "", nil
	}
	ids, err := teams()
	if err != nil {
		return "", "", err
	}
	emptyGroups := mode == presets.ModeOIDC && name == "groups" && len(cfg.GetRoleRules()) > 0
	if role = AppRole(cfg, p, ids); role == "" && !emptyGroups {
		return "", "", nil
	}
	return name, role, nil
}

// HeaderValue reports whether every application reads v from a header as it
// was sent: printable ASCII without a space at an end, which a reader cuts off.
func HeaderValue(v string) bool {
	return v != "" && v == strings.TrimSpace(v) && !strings.ContainsFunc(v, func(r rune) bool { return r < ' ' || r > '~' })
}

// HeaderSSOUnverified reports whether cfg signs users in with an identity
// header that nothing lets the application verify: neither a shared secret
// (a preset of check "secret" with a primary credential of kind headers) nor
// its proxy allowlist.
func HeaderSSOUnverified(cfg *sitev1.Config, kind connector.CredentialKind) bool {
	p, _ := PresetOf(cfg)
	switch {
	case p.SSOMode != presets.ModeHeader:
		return false
	case p.Inject.HeaderCheck == presets.CheckSecret:
		return kind != connector.CredentialHeaders
	case p.Inject.HeaderCheck == presets.CheckAllowlist:
		return !cfg.GetHeaderSsoAllowlist()
	}
	return true
}

// Info describes p to a client. The lists are the catalogue's: read only.
func Info(p presets.Preset) *sitev1.PresetInfo {
	info := &sitev1.PresetInfo{
		SsoMode: p.SSOMode, MinVersion: p.MinVersion, PaidEdition: p.PaidEdition,
		Upstream: p.Upstream, CredentialKind: p.Inject.Credential,
		HeaderCheck: p.Inject.HeaderCheck, CredentialHeaders: p.Inject.Headers,
	}
	if p.RoleMap != nil {
		info.Roles = p.RoleMap.Roles
	}
	return info
}

// validatePreset checks preset and the settings that depend on it.
func validatePreset(c *sitev1.Config) error {
	p, ok := PresetOf(c)
	switch {
	case !ok && c.GetPreset() != "":
		return fmt.Errorf("site: unknown preset %s", c.GetPreset())
	case p.Inject.JWTHeader == "Authorization" && c.GetPassAuthorization():
		return fmt.Errorf("site: preset %s sends the JWT in Authorization; pass_authorization must be off", p.Name)
	}
	return cmp.Or(validateHeaderSSO(c, p), validateRoleRules(c, p))
}

// validateHeaderSSO checks header_sso_ack and header_sso_allowlist against p,
// the zero Preset when c names none.
func validateHeaderSSO(c *sitev1.Config, p presets.Preset) error {
	switch {
	case p.SSOMode == presets.ModeHeader && !c.GetHeaderSsoAck():
		return errors.New("site: header SSO requires acknowledgement")
	case !c.GetHeaderSsoAllowlist():
		return nil
	case p.Name == "":
		return errors.New("site: header_sso_allowlist needs a preset")
	case p.Inject.HeaderCheck != presets.CheckAllowlist:
		return fmt.Errorf("site: preset %s has no proxy allowlist", p.Name)
	}
	return nil
}

// validateRoleRules checks role_rules against the role mapping of p, the
// zero Preset when c names none.
func validateRoleRules(c *sitev1.Config, p presets.Preset) error {
	rules := c.GetRoleRules()
	switch {
	case len(rules) == 0:
		return nil
	case p.Name == "":
		return errors.New("site: role_rules need a preset")
	case p.RoleMap == nil:
		return fmt.Errorf("site: preset %s has no role mapping", p.Name)
	case len(rules) > maxRoleRules:
		return fmt.Errorf("site: at most %d role_rules", maxRoleRules)
	}
	for _, r := range rules {
		if err := validateRoleRule(r, p.RoleMap.Roles); err != nil {
			return err
		}
		if p.SSOMode == presets.ModeHeader && !HeaderValue(r.GetRole()) {
			return errors.New("site: invalid role_rules role: a header takes printable ASCII without a space at an end")
		}
	}
	return nil
}

// validateRoleRule checks one rule; roles empty means any role.
func validateRoleRule(r *sitev1.RoleRule, roles []string) error {
	role := r.GetRole()
	team, err := uuid.Parse(r.GetTeamId())
	switch {
	// Only the canonical form: the server and the UI compare the same string.
	case err != nil || team.String() != r.GetTeamId():
		return errors.New("site: invalid role_rules team_id")
	case role == "" || !utf8.ValidString(role) || utf8.RuneCountInString(role) > maxRole ||
		strings.ContainsFunc(role, func(c rune) bool { return !unicode.IsPrint(c) }):
		return errors.New("site: invalid role_rules role")
	case len(roles) > 0 && !slices.Contains(roles, role):
		return fmt.Errorf("site: role %s is not one of %s", role, strings.Join(roles, ", "))
	}
	return nil
}
