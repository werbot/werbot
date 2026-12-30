package site

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/site/presets"
)

var opsTeam, devTeam, qaTeam = uuid.New(), uuid.New(), uuid.New()

func preset(t *testing.T, name string) presets.Preset {
	t.Helper()
	p, ok := presets.Lookup(name)
	require.True(t, ok, name)
	return p
}

func rule(team uuid.UUID, role string) *sitev1.RoleRule {
	return &sitev1.RoleRule{TeamId: team.String(), Role: role}
}

func TestSiteValidatePreset(t *testing.T) {
	cfg := func(preset string, set ...func(*sitev1.Config)) *sitev1.Config {
		c := &sitev1.Config{Upstream: "https://x", Preset: preset}
		for _, f := range set {
			f(c)
		}
		return c
	}
	ack := func(c *sitev1.Config) { c.HeaderSsoAck = true }
	allow := func(c *sitev1.Config) { c.HeaderSsoAllowlist = true }
	passAuth := func(c *sitev1.Config) { c.PassAuthorization = true }
	rules := func(r ...*sitev1.RoleRule) func(*sitev1.Config) {
		return func(c *sitev1.Config) { c.RoleRules = r }
	}
	const hexTeam = "0198c1de-aaaa-7bbb-8ccc-abcdefabcdef"
	team := func(id string) func(*sitev1.Config) { return rules(&sitev1.RoleRule{TeamId: id, Role: "Admin"}) }
	many := func(n int) func(*sitev1.Config) {
		r := make([]*sitev1.RoleRule, n)
		for i := range r {
			r[i] = rule(opsTeam, "Admin")
		}
		return rules(r...)
	}

	for name, c := range map[string]*sitev1.Config{
		"no preset":            cfg(""),
		"jwt off in jwt mode":  cfg("grafana"),
		"claims of a jwt mode": cfg("grafana", func(c *sitev1.Config) { c.JwtClaims = []string{"email"} }),
		"header with ack":      cfg("gitea", ack),
		"allowlist":            cfg("grafana-proxy", ack, allow),
		"32 rules":             cfg("grafana", many(32)),
		"canonical team id":    cfg("grafana", team(hexTeam)),
		"pass authorization":   cfg("grafana", passAuth),
		"role in a header":     cfg("netbox", ack, rules(rule(opsTeam, "network ops"))),
	} {
		assert.NoError(t, Validate(c), name)
	}

	for name, tc := range map[string]struct {
		cfg  *sitev1.Config
		want string
	}{
		"unknown":             {cfg("nope"), "unknown preset nope"},
		"no ack":              {cfg("gitea"), "header SSO requires acknowledgement"},
		"no allowlist":        {cfg("gitea", ack, allow), "preset gitea has no proxy allowlist"},
		"allowlist, no mode":  {cfg("", allow), "header_sso_allowlist needs a preset"},
		"no role mapping":     {cfg("prometheus", rules(rule(opsTeam, "Admin"))), "preset prometheus has no role mapping"},
		"rules, no preset":    {cfg("", rules(rule(opsTeam, "Admin"))), "role_rules need a preset"},
		"unknown role":        {cfg("grafana", rules(rule(opsTeam, "Owner"))), "role Owner is not one of Viewer, Editor, Admin"},
		"33 rules":            {cfg("grafana", many(33)), "at most 32 role_rules"},
		"team id":             {cfg("grafana", rules(&sitev1.RoleRule{TeamId: "x", Role: "Admin"})), "invalid role_rules team_id"},
		"team id, urn":        {cfg("grafana", team("urn:uuid:"+hexTeam)), "invalid role_rules team_id"},
		"team id, braced":     {cfg("grafana", team("{"+hexTeam+"}")), "invalid role_rules team_id"},
		"team id, undashed":   {cfg("grafana", team(strings.ReplaceAll(hexTeam, "-", ""))), "invalid role_rules team_id"},
		"team id, upper case": {cfg("grafana", team(strings.ToUpper(hexTeam))), "invalid role_rules team_id"},
		"role unfit for a header": {cfg("netbox", ack, rules(rule(devTeam, "network"), rule(opsTeam, "сеть"))),
			"invalid role_rules role: a header takes printable ASCII without a space at an end"},
		"JWT in Authorization": {cfg("kibana", passAuth),
			"preset kibana sends the JWT in Authorization; pass_authorization must be off"},
		"claims without jwt": {cfg("prometheus", func(c *sitev1.Config) { c.JwtClaims = []string{"email"} }), "jwt_claims need jwt"},
	} {
		assert.ErrorContains(t, Validate(tc.cfg), tc.want, name)
	}
}

// A preset without a list of roles takes any printable role of 1 to 64
// characters.
func TestValidateRoleText(t *testing.T) {
	p := presets.Preset{Name: "x", RoleMap: &presets.RoleMap{Target: "claim:role"}}
	ok := func(role string) error {
		return validateRoleRules(&sitev1.Config{RoleRules: []*sitev1.RoleRule{rule(opsTeam, role)}}, p)
	}
	assert.NoError(t, ok(strings.Repeat("ё", 64)))
	for _, role := range []string{"", strings.Repeat("r", 65), "a\nb", "a\x00", "a\xff"} {
		assert.ErrorContains(t, ok(role), "invalid role_rules role", "%q", role)
	}
}

// A header carries only a value that every application reads as it was sent.
func TestHeaderValue(t *testing.T) {
	for _, v := range []string{"alice", "a.b+c@example.test", "Alice Smith", "~", "!"} {
		assert.True(t, HeaderValue(v), "%q", v)
	}
	for _, v := range []string{"", " ", " alice", "alice ", "a\nb", "a\rb", "a\tb", "a\x00", "a\x7f", "\u0430lice", "a\xff"} {
		assert.False(t, HeaderValue(v), "%q", v)
	}
}

func TestAppRole(t *testing.T) {
	cfg := &sitev1.Config{RoleRules: []*sitev1.RoleRule{rule(opsTeam, "Admin"), rule(devTeam, "Editor")}}
	grafana := preset(t, "grafana")
	assert.Equal(t, "Admin", AppRole(cfg, grafana, []uuid.UUID{devTeam, opsTeam}), "the order of the rules decides")
	assert.Equal(t, "Editor", AppRole(cfg, grafana, []uuid.UUID{devTeam}))
	assert.Equal(t, "Viewer", AppRole(cfg, grafana, []uuid.UUID{qaTeam}))
	assert.Equal(t, "Viewer", AppRole(&sitev1.Config{}, grafana, nil))
	assert.Empty(t, AppRole(cfg, preset(t, "prometheus"), []uuid.UUID{opsTeam}))
}

func TestSiteValidateAcceptsOIDCPreset(t *testing.T) {
	for _, p := range presets.All() {
		if p.SSOMode != presets.ModeOIDC {
			continue
		}
		cfg := &sitev1.Config{Upstream: "https://x", Preset: p.Name}
		assert.NoError(t, Validate(cfg), p.Name)
		cfg.RoleRules = []*sitev1.RoleRule{rule(opsTeam, "any role")}
		assert.NoError(t, Validate(cfg), "%s: the roles are free text", p.Name)
	}
}

func TestRoleClaim(t *testing.T) {
	rules := []*sitev1.RoleRule{rule(opsTeam, "Admin")}
	const jwt, oidc = presets.ModeJWT, presets.ModeOIDC
	for name, tc := range map[string]struct {
		preset, mode string
		team         uuid.UUID
		claim, role  string
		asked        bool
		noRules      bool
	}{
		"claim of a jwt preset":       {preset: "grafana", mode: jwt, team: opsTeam, claim: "role", role: "Admin", asked: true},
		"default of the preset":       {preset: "grafana", mode: jwt, team: qaTeam, claim: "role", role: "Viewer", asked: true},
		"claim of an oidc preset":     {preset: "argocd", mode: oidc, team: opsTeam, claim: "groups", role: "Admin", asked: true},
		"rules, none of the user's":   {preset: "argocd", mode: oidc, team: qaTeam, claim: "groups", asked: true},
		"oidc preset without rules":   {preset: "argocd", mode: oidc, team: qaTeam, asked: true, noRules: true},
		"jwt preset in an id token":   {preset: "grafana", mode: oidc, team: opsTeam},
		"oidc preset in an assertion": {preset: "argocd", mode: jwt, team: opsTeam},
		"role in a header":            {preset: "grafana-proxy", mode: jwt, team: opsTeam},
		"no role mapping":             {preset: "prometheus", mode: jwt, team: opsTeam},
		"no preset":                   {mode: oidc, team: opsTeam},
	} {
		asked := false
		cfg := &sitev1.Config{Preset: tc.preset, RoleRules: rules}
		if tc.noRules {
			cfg.RoleRules = nil
		}
		claim, role, err := RoleClaim(cfg, tc.mode, func() ([]uuid.UUID, error) {
			asked = true
			return []uuid.UUID{tc.team}, nil
		})
		require.NoError(t, err, name)
		assert.Equal(t, tc.claim, claim, name)
		assert.Equal(t, tc.role, role, name)
		assert.Equal(t, tc.asked, asked, "%s: teams are read only for a role in a claim", name)
	}
	boom := errors.New("boom")
	claim, role, err := RoleClaim(&sitev1.Config{Preset: "grafana"}, jwt, func() ([]uuid.UUID, error) { return nil, boom })
	assert.ErrorIs(t, err, boom)
	assert.Empty(t, claim+role, "no default role when the teams are unknown")
}

func TestHeaderSSOUnverified(t *testing.T) {
	for _, tc := range []struct {
		preset    string
		allowlist bool
		kind      connector.CredentialKind
		want      bool
	}{
		{preset: "gitea", want: true},
		{preset: "gitea", allowlist: true, kind: connector.CredentialHeaders, want: true},
		{preset: "pgadmin", kind: connector.CredentialHeaders},
		{preset: "pgadmin", kind: connector.CredentialAPIKey, want: true},
		{preset: "pgadmin", want: true},
		{preset: "grafana-proxy", allowlist: true},
		{preset: "grafana-proxy", kind: connector.CredentialHeaders, want: true},
		{preset: "grafana"},
		{preset: ""},
		{preset: "nope"},
	} {
		cfg := &sitev1.Config{Preset: tc.preset, HeaderSsoAllowlist: tc.allowlist}
		assert.Equal(t, tc.want, HeaderSSOUnverified(cfg, tc.kind), "%+v", tc)
	}
}

func TestPresetJWTAlwaysOn(t *testing.T) {
	assert.True(t, UsesJWT(&sitev1.Config{Preset: "grafana"}))
	assert.True(t, UsesJWT(&sitev1.Config{Jwt: true}))
	assert.True(t, UsesJWT(&sitev1.Config{Preset: "gitea", Jwt: true}))
	assert.False(t, UsesJWT(&sitev1.Config{Preset: "gitea"}))
	assert.False(t, UsesJWT(&sitev1.Config{}))
}

func TestPresetInfo(t *testing.T) {
	_, ok := PresetOf(&sitev1.Config{})
	assert.False(t, ok)
	p, ok := PresetOf(&sitev1.Config{Preset: "hetzner"})
	require.True(t, ok)

	info := Info(p)
	assert.Equal(t, "token", info.GetSsoMode())
	assert.Equal(t, "https://api.hetzner.cloud", info.GetUpstream())
	assert.Equal(t, "api_key", info.GetCredentialKind())
	assert.Equal(t, "oidc", Info(preset(t, "harbor")).GetSsoMode())

	info = Info(preset(t, "pgadmin"))
	assert.Equal(t, "secret", info.GetHeaderCheck())
	assert.Equal(t, []string{"X-Pgadmin-Webserver-Secret"}, info.GetCredentialHeaders())
	assert.Equal(t, "9.18", info.GetMinVersion())
	assert.Equal(t, []string{"Viewer", "Editor", "Admin"}, Info(preset(t, "grafana")).GetRoles())
	assert.Equal(t, "Elastic Platinum", Info(preset(t, "kibana")).GetPaidEdition())
}
