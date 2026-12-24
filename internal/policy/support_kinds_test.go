package policy

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/werbot/werbot/internal/connector/mcp"
	_ "github.com/werbot/werbot/internal/connector/tcp"
)

// everyKind is a snapshot with a rule of every kind, for people and for agents. It fails for
// a list of Snapshot that is empty here: a new kind of rule has to come in.
func everyKind(t *testing.T) Snapshot {
	t.Helper()
	people := userRule(denyID, "deny", "", "write")
	people.Subjects = Subjects{AllUsers: true, Teams: []uuid.UUID{teamID}, AllAgents: true}
	s := agentSnap(people, agentRule(allowID, "allow", "write"), agentRule(apprID, "approval", "privilege"))
	s.Bindings = append(s.Bindings, SnapshotBinding{ID: uuid.New(), SubjectType: "team", SubjectID: teamID, ResourceIDs: []uuid.UUID{resID}})
	s.Rules = []ResourceRules{{ResourceID: res2ID, Networks: []NetworkRule{{CIDR: netip.MustParsePrefix("10.0.0.0/8"), Effect: EffectAllow}},
		Countries: []CountryRule{{Country: "DE", Effect: EffectAllow}}, Schedule: []Slot{{Weekday: 1, Hour: 9}}}}
	s.Grants = []SnapshotGrant{{ID: grantID, UserID: userID, ResourceID: res2ID, ExpiresUnix: noExpiry}}
	s.Locks = []SnapshotLock{{ID: lockID, TargetType: "all_agents", ExpiresUnix: 1}}
	s.ClassRules = []SnapshotClassRule{{Pattern: "x", Classes: []string{"read"}}}
	s.CustomPolicies = []SnapshotCustomPolicy{{ID: customID, Cedar: `permit (principal, action, resource); forbid (principal, action, resource) when { context.port == 1 };`},
		{ID: custom2ID, Cedar: `permit (principal is Werbot::Agent, action, resource);`}}
	s.PathRules = []SnapshotPathRule{pathRule(pathDenyID, "deny", "any", "", "/etc/**")}
	s.TerminalRules = []SnapshotTerminalRule{terminalRule(termDenyID, "deny", res3ID)}
	s.MFARules = []SnapshotMFARule{mfaRule(mfaAnyID, 60, "any", res3ID)}
	s.BlockedRuns, s.DisabledUsers = []uuid.UUID{run2ID}, []uuid.UUID{uuid.New()}

	v := reflect.ValueOf(s)
	for i := range v.NumField() {
		if f := v.Field(i); f.Kind() == reflect.Slice && v.Type().Field(i).Name != "SupportUsers" {
			require.NotZero(t, f.Len(), "Snapshot.%s: add a rule of this kind", v.Type().Field(i).Name)
		}
	}
	return s
}

// TestSupportPermitsAreDecided: every permit that a policy can have, by the kind in its id,
// has a decision about support. A new one fails here until it has one: it names the person
// (named), leaves support out (excepted) or is for agents, whose sponsor passes too.
func TestSupportPermitsAreDecided(t *testing.T) {
	named := func(text string) bool { return strings.Contains(text, "permit (principal == Werbot::User::") }
	excepted := func(text string) bool { return strings.HasSuffix(text, supportClause+";") }
	agents := func(text string) bool { return strings.Contains(text, "permit (principal is Werbot::Agent, ") }
	decisions := map[string]func(string) bool{
		"binding":        func(text string) bool { return named(text) != excepted(text) }, // to the person or to a team
		"grant":          named,
		"custom":         excepted,
		"command":        agents,
		"agent:baseline": agents,
	}
	seen := map[string]bool{}
	for text := range strings.SplitSeq(strings.TrimSpace(compileText(t, asSupport(everyKind(t)))), "\n\n") {
		id, rest, ok := strings.Cut(strings.TrimPrefix(text, `@id("`), `")`)
		require.True(t, ok, text)
		if !strings.Contains(rest, "\npermit (") {
			assert.NotContains(t, rest, supportClause, "a forbid holds for support: %s", id)
			continue
		}
		kind := id[:strings.LastIndex(id, ":")]
		if first, _, _ := strings.Cut(id, ":"); decisions[first] != nil {
			kind = first // the id has a number or a suffix after that of the rule
		}
		if assert.Contains(t, decisions, kind, "no decision about support: %s", text) {
			assert.True(t, decisions[kind](text), text)
		}
		seen[kind] = true
	}
	assert.Len(t, seen, len(decisions), "a kind without a permit: %v", seen)
}
