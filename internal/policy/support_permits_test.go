package policy

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
)

// asSupport is s with userID as a person of support.
func asSupport(s Snapshot) Snapshot {
	s.SupportUsers = []uuid.UUID{userID}
	return s
}

// inTeam is r by a member of teamID.
func inTeam(r Request) Request {
	r.TeamIDs = []uuid.UUID{teamID}
	return r
}

// by is r made by user.
func by(user uuid.UUID, r Request) Request {
	r.UserID = user
	return r
}

// ignored asserts that s lets userID do r as a regular member and not as support, and
// that otherID gets the same decision in both cases.
func ignored(t *testing.T, name string, s Snapshot, r Request) {
	t.Helper()
	require.True(t, authorize(t, s, r).Allow, "%s: a regular member", name)
	d := authorize(t, asSupport(s), r)
	assert.False(t, d.Allow, "%s: support", name)
	assert.Empty(t, d.Obligations, "%s: support cannot meet anything either", name)
	assert.Equal(t, authorize(t, s, by(otherID, r)), authorize(t, asSupport(s), by(otherID, r)), "%s: another member", name)
}

// ignoredPermits is ignored for each custom Cedar text alone, by name.
func ignoredPermits(t *testing.T, r Request, texts map[string]string) {
	t.Helper()
	for name, text := range texts {
		require.NoError(t, ValidateCustom(text), name)
		s := execSnap()
		s.Bindings, s.CustomPolicies = nil, []SnapshotCustomPolicy{{ID: customID, Cedar: text}}
		ignored(t, name, s, r)
	}
}

// TestSupportNamedBinding: a binding to the person opens what it names, by resource and by
// labels, and only its ports: a rule for everybody does not open the others.
func TestSupportNamedBinding(t *testing.T) {
	r := req("10.1.2.3", "DE", "")
	s := asSupport(execSnap())
	assert.True(t, authorize(t, s, r).Allow, "the resource")
	r.ResourceID = res2ID
	assert.False(t, authorize(t, s, r).Allow, "another resource")

	s.Bindings = ExpandBindings(s.Resources, []Binding{{ID: bindID, SubjectType: "user", SubjectID: userID, LabelSelector: map[string]string{"env": "prod"}}})
	assert.True(t, authorize(t, s, r).Allow, "the labels")
	r.ResourceID = res3ID
	assert.False(t, authorize(t, s, r).Allow, "other labels")

	s = asSupport(execSnap())
	s.Bindings[0].Ports = []connector.PortRange{{Port: 5432}}
	s.CustomPolicies = []SnapshotCustomPolicy{{ID: customID, Cedar: `permit (principal, action, resource);`}}
	for port, allow := range map[uint16]bool{5432: true, 22: false, 5433: false} {
		r := req("10.1.2.3", "DE", "")
		r.Port = port
		assert.Equal(t, allow, authorize(t, s, r).Allow, "port %d", port)
		assert.True(t, authorize(t, s, by(otherID, r)).Allow, "port %d of a regular member", port)
	}
}

// TestSupportTeamBindingIgnored: a binding to a team of the person opens nothing, with and
// without ports, whoever put the person there.
func TestSupportTeamBindingIgnored(t *testing.T) {
	for name, ports := range map[string][]connector.PortRange{"every port": nil, "a port": {{Port: 5432}}} {
		s := snap()
		s.Bindings[0].SubjectType, s.Bindings[0].SubjectID, s.Bindings[0].Ports = "team", teamID, ports
		r := inTeam(req("10.1.2.3", "DE", ""))
		r.Port = 5432
		ignored(t, name, s, r)
	}
}

// TestSupportPermitForEveryoneIgnored and the tests after it: no permit of a custom policy
// opens a resource to support, whatever it says of the person.
func TestSupportPermitForEveryoneIgnored(t *testing.T) {
	ignoredPermits(t, req("10.1.2.3", "DE", ""), map[string]string{
		"everybody":            `permit (principal, action, resource);`,
		"people":               `permit (principal is Werbot::User, action, resource);`,
		"with a when":          `permit (principal, action, resource) when { true };`,
		"with an unless":       `permit (principal, action, resource) unless { context.ip_blocked };`,
		"annotated":            `@message("a; b") permit (principal, action, resource);`,
		"a comment at the end": "permit (principal, action, resource); // ;",
		"second in the text":   `forbid (principal, action, resource) when { context.port == 1 }; permit (principal, action, resource);`,
	})
}

func TestSupportPermitForTeamIgnored(t *testing.T) {
	team := `Werbot::Team::"` + teamID.String() + `"`
	ignoredPermits(t, inTeam(req("10.1.2.3", "DE", "")), map[string]string{
		"scope":          `permit (principal in ` + team + `, action, resource);`,
		"typed scope":    `permit (principal is Werbot::User in ` + team + `, action, resource);`,
		"in a condition": `permit (principal, action, resource) when { principal in ` + team + ` };`,
		"in a set":       `permit (principal, action, resource) when { principal in [` + team + `] };`,
	})
}

func TestSupportPermitForPersonIgnored(t *testing.T) {
	user := `Werbot::User::"` + userID.String() + `"`
	ignoredPermits(t, req("10.1.2.3", "DE", ""), map[string]string{
		"scope":          `permit (principal == ` + user + `, action, resource);`,
		"in a condition": `permit (principal, action, resource) when { principal == ` + user + ` };`,
		"in a set":       `permit (principal is Werbot::User, action, resource) when { [` + user + `].contains(principal) };`,
	})
}

func TestSupportPermitByConditionIgnored(t *testing.T) {
	cli := uuid.New()
	r := req("10.1.2.3", "DE", "")
	r.Port, r.Kind, r.CLISessionID, r.MFAMethod, r.MFAAgeSeconds = 22, "terminal", cli, "totp", 5
	texts := map[string]string{}
	for name, cond := range map[string]string{
		"ip":                `context.ip.isInRange(ip("10.0.0.0/8"))`,
		"country":           `context.country == "DE"`,
		"hour":              `context.hour == 9`,
		"weekday":           `context.weekday == 1`,
		"port":              `context.port == 22`,
		"kind":              `context.kind == "terminal"`,
		"cli session":       `context.cli_session_id == "` + cli.String() + `"`,
		"no cli session":    `context.cli_session_id != ""`,
		"second factor":     `context.mfa_method == "totp" && context.mfa_age < 60`,
		"name of resource":  `resource.name == "db"`,
		"type of resource":  `resource.type == "ssh"`,
		"label of resource": `resource.hasTag("env") && resource.getTag("env") == "prod"`,
	} {
		texts[name] = "permit (principal, action, resource) when { " + cond + " };"
	}
	ignoredPermits(t, r, texts)
}

// TestSupportAgentPermitIgnored: an agent of support gets nothing from the permits for
// agents, the built-in ones, custom ones and those of command rules, because its sponsor
// gets nothing: the sponsor passes too, or the agent does not.
func TestSupportAgentPermitIgnored(t *testing.T) {
	bySponsor, byTeam := agentRule(denyID, "allow", "write"), agentRule(apprID, "allow", "write")
	bySponsor.Subjects = Subjects{Users: []uuid.UUID{userID}}
	byTeam.Subjects = Subjects{Teams: []uuid.UUID{teamID}}
	s := agentSnap(agentRule(allowID, "allow", "write"), bySponsor, byTeam)
	s.Bindings[0].SubjectType, s.Bindings[0].SubjectID = "team", teamID
	s.CustomPolicies = []SnapshotCustomPolicy{{ID: customID, Cedar: `permit (principal, action, resource); permit (principal is Werbot::Agent, action, resource);`}}
	for _, class := range []string{"read", "write"} {
		r := inTeam(agentReq(class))
		require.True(t, authorize(t, s, r).Allow, "the agent of a regular member: %s", class)
		assert.False(t, authorize(t, asSupport(s), r).Allow, "the agent of support: %s", class)
		bob := inTeam(asAgent(execReq(class), agent2ID, otherID))
		assert.Equal(t, authorize(t, s, bob), authorize(t, asSupport(s), bob), "the agent of another member: %s", class)
		assert.True(t, authorize(t, asSupport(s), bob).Allow)
	}
}

// TestSupportRulesStillBind: what restricts access holds for support that a binding names:
// rules for everybody, for a team of the person and for the person.
func TestSupportRulesStillBind(t *testing.T) {
	everybody, team, person := Subjects{AllUsers: true}, Subjects{Teams: []uuid.UUID{teamID}}, Subjects{Users: []uuid.UUID{userID}}
	command := func(sub Subjects) func(*Snapshot) {
		r := userRule(denyID, "deny", "", "write")
		r.Subjects = sub
		return func(s *Snapshot) { s.CommandRules = []SnapshotCommandRule{r} }
	}
	path := func(sub Subjects) func(*Snapshot) {
		r := pathRule(pathDenyID, "deny", "any", "", "/etc/**")
		r.Subjects = sub
		return func(s *Snapshot) { s.PathRules = []SnapshotPathRule{r} }
	}
	terminal := func(sub Subjects) func(*Snapshot) {
		r := terminalRule(termDenyID, "deny", resID)
		r.Subjects = sub
		return func(s *Snapshot) { s.TerminalRules = []SnapshotTerminalRule{r} }
	}
	factor := func(sub Subjects) func(*Snapshot) {
		r := mfaRule(mfaAnyID, 60, "any", resID)
		r.Subjects = sub
		return func(s *Snapshot) { s.MFARules = []SnapshotMFARule{r} }
	}
	rules := func(r ResourceRules) func(*Snapshot) {
		r.ResourceID = resID
		return func(s *Snapshot) { s.Rules = []ResourceRules{r} }
	}
	lock := func(typ string, target uuid.UUID) func(*Snapshot) {
		return func(s *Snapshot) { s.Locks = []SnapshotLock{{ID: lockID, TargetType: typ, TargetID: &target}} }
	}
	forbid := func(text string) func(*Snapshot) {
		return func(s *Snapshot) { s.CustomPolicies = []SnapshotCustomPolicy{{ID: customID, Cedar: text}} }
	}
	connect, exec := inTeam(req("10.1.2.3", "DE", "")), inTeam(execReq("write"))
	shell, hit := inTeam(shellReq("ssh.shell", resID)), inTeam(pathReq([]string{pathDenyID.String()}, nil))
	connect.MFAAgeSeconds = NoMFA
	for name, c := range map[string]struct {
		rule func(*Snapshot)
		r    Request
	}{
		"command, everybody":       {command(everybody), exec},
		"command, team":            {command(team), exec},
		"command, person":          {command(person), exec},
		"path, everybody":          {path(everybody), hit},
		"path, team":               {path(team), hit},
		"path, person":             {path(person), hit},
		"terminal, everybody":      {terminal(everybody), shell},
		"terminal, team":           {terminal(team), shell},
		"terminal, person":         {terminal(person), shell},
		"second factor, everybody": {factor(everybody), connect},
		"second factor, team":      {factor(team), connect},
		"second factor, person":    {factor(person), connect},
		"network":                  {rules(ResourceRules{Networks: []NetworkRule{{CIDR: netip.MustParsePrefix("10.0.0.0/8"), Effect: EffectDeny}}}), connect},
		"country":                  {rules(ResourceRules{Countries: []CountryRule{{Country: "DE", Effect: EffectDeny}}}), connect},
		"hours":                    {rules(ResourceRules{Schedule: []Slot{{Weekday: 1, Hour: 10}}}), connect},
		"lock of the person":       {lock("user", userID), connect},
		"lock of the team":         {lock("team", teamID), connect},
		"lock of the resource":     {lock("resource", resID), connect},
		"forbid, everybody":        {forbid(`forbid (principal, action, resource);`), connect},
		"forbid, team":             {forbid(`forbid (principal in Werbot::Team::"` + teamID.String() + `", action, resource);`), connect},
		"disabled":                 {func(s *Snapshot) { s.DisabledUsers = []uuid.UUID{userID} }, connect},
	} {
		s := asSupport(snap())
		require.True(t, authorize(t, s, c.r).Allow, "%s: without the rule", name)
		c.rule(&s)
		assert.False(t, authorize(t, s, c.r).Allow, name)
	}
}

// supportClause is what asSupport adds to a permit.
const supportClause = "\nunless { [Werbot::User::\"019a0000-0000-7000-8000-000000000001\"].contains(principal) }"

// TestSupportClauseOnlyWithSupport: the clause is all that support changes in the text, so
// the policy of an organization without support is what it was.
func TestSupportClauseOnlyWithSupport(t *testing.T) {
	s := everyKind(t)
	text, with := compileText(t, s), compileText(t, asSupport(s))
	assert.NotContains(t, text, "unless { [Werbot::User")
	assert.Equal(t, text, strings.ReplaceAll(with, supportClause, ""))
	two := s
	two.SupportUsers = []uuid.UUID{otherID, userID}
	text = compileText(t, two)
	assert.Contains(t, text, `unless { [Werbot::User::"`+userID.String()+`", Werbot::User::"`+otherID.String()+`"].contains(principal) }`)
	slices.Reverse(two.SupportUsers)
	assert.Equal(t, text, compileText(t, two), "the order of the list does not matter")
}
