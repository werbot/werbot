package cedarindex

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func uid(typ string, i int) cedar.EntityUID {
	return cedar.NewEntityUID(cedar.EntityType("Werbot::"+typ), cedar.String(fmt.Sprint(i)))
}

func ref(typ string, i int) string { return fmt.Sprintf("Werbot::%s::%q", typ, fmt.Sprint(i)) }

// TestIndexedScopes: only a binding:* policy whose principal scope is
// exactly == User or in Team is indexed; everything else is general.
func TestIndexedScopes(t *testing.T) {
	text := strings.Join([]string{
		`@id("binding:1") permit (principal == Werbot::User::"1", action, resource);`,
		`@id("binding:2") permit (principal in Werbot::Team::"1", action, resource) when { context.port == 0 };`,
		`@id("binding:3") permit (principal, action, resource);`,
		`@id("binding:4") permit (principal is Werbot::User, action, resource);`,
		`@id("binding:5") permit (principal in Werbot::User::"1", action, resource);`,
		`@id("binding:6") permit (principal == Werbot::Team::"1", action, resource);`,
		`@id("binding:7") permit (principal is Werbot::User in Werbot::Team::"1", action, resource);`,
		`@id("custom:1:0") forbid (principal == Werbot::User::"1", action, resource);`,
		`@id("custom:2:0") permit (principal in Werbot::Team::"1", action, resource);`,
		`@id("lock:1") forbid (principal in Werbot::Team::"1", action, resource);`,
	}, "\n")
	s := New(parse(t, text))
	var indexed []cedar.PolicyID
	for _, m := range []map[cedar.EntityUID][]entry{s.eq, s.in} {
		for _, es := range m {
			for _, e := range es {
				indexed = append(indexed, e.id)
			}
		}
	}
	slices.Sort(indexed)
	assert.Equal(t, []cedar.PolicyID{"binding:1", "binding:2"}, indexed)
	assert.Len(t, s.general, 8)
}

// TestParity: for a randomized corpus of users, nested teams, agents,
// bindings and custom policies, Authorize through the index gives the
// decision, the reasons and the errors of the full set, for every request.
func TestParity(t *testing.T) {
	var viaTeams, viaAbsent, errs, allowed int
	for seed := range uint64(40) {
		c := newCorpus(rand.New(rand.NewPCG(seed, 7))) //nolint:gosec // reproducible corpus
		full := parse(t, c.text)
		s := New(full)
		for _, q := range c.requests() {
			want, wantDiag := cedar.Authorize(full, q.entities, q.req)
			got, gotDiag := s.Authorize(q.entities, q.req)
			require.Equal(t, want, got, "seed %d: %v", seed, q.req)
			require.Equal(t, reasons(wantDiag), reasons(gotDiag), "seed %d: %v", seed, q.req)
			require.Equal(t, errors(wantDiag), errors(gotDiag), "seed %d: %v", seed, q.req)
			if want == cedar.Allow {
				allowed++
			}
			errs += len(wantDiag.Errors)
			for _, r := range wantDiag.Reasons {
				if tm, ok := c.teamBinding[r.PolicyID]; ok {
					viaTeams++
					if !c.stored[tm] {
						viaAbsent++
					}
				}
			}
		}
	}
	assert.Positive(t, allowed, "control: some requests are allowed")
	assert.Positive(t, errs, "control: some policies fail to evaluate")
	assert.Positive(t, viaTeams, "control: some decisions come from a binding of an ancestor team")
	assert.Positive(t, viaAbsent, "control: some come from a team absent from the entity store")
}

func reasons(d cedar.Diagnostic) []string {
	var out []string
	for _, r := range d.Reasons {
		out = append(out, string(r.PolicyID))
	}
	slices.Sort(out)
	return out
}

func errors(d cedar.Diagnostic) []string {
	var out []string
	for _, e := range d.Errors {
		out = append(out, string(e.PolicyID)+": "+e.Message)
	}
	slices.Sort(out)
	return out
}

func parse(t testing.TB, text string) *cedar.PolicySet {
	t.Helper()
	list, err := cedar.NewPolicyListFromBytes("test.cedar", []byte(text))
	require.NoError(t, err)
	ps := cedar.NewPolicySet()
	for i, p := range list {
		id := cedar.PolicyID(p.Annotations()["id"])
		if id == "" {
			id = cedar.PolicyID(fmt.Sprint("policy", i))
		}
		require.True(t, ps.Add(id, p), id)
	}
	return ps
}

const users, teams, agents, resources = 6, 6, 2, 3

// corpus is one random organization: team nesting, the teams in the
// entity store, the direct teams of each user, and its policy text.
type corpus struct {
	r           *rand.Rand
	teamParents [teams][]int
	stored      [teams]bool // the products store no teams: a user's parents name absent ones
	userTeams   [users][]int
	text        string
	teamBinding map[cedar.PolicyID]int // binding id: its team
}

func newCorpus(r *rand.Rand) *corpus {
	c := &corpus{r: r, teamBinding: map[cedar.PolicyID]int{}}
	for i := range teams {
		c.stored[i] = r.IntN(2) == 0
		for j := range teams {
			if i != j && r.IntN(4) == 0 { // cycles allowed: Cedar's in must still agree
				c.teamParents[i] = append(c.teamParents[i], j)
			}
		}
	}
	for u := range users {
		for tm := range teams {
			if r.IntN(3) == 0 {
				c.userTeams[u] = append(c.userTeams[u], tm)
			}
		}
	}
	c.text = c.bindings() + c.custom()
	return c
}

// bindings are 30 bindings of random users and teams, permit and forbid
// (Compile emits no forbid binding today; the index ignores the effect).
func (c *corpus) bindings() string {
	r := c.r
	var b strings.Builder
	for n := range 30 {
		res := ref("Resource", r.IntN(resources))
		switch r.IntN(4) {
		case 0:
			fmt.Fprintf(&b, "@id(\"binding:%d\") permit (principal == %s, action, resource) when { [%s].contains(resource) };\n", n, ref("User", r.IntN(users)), res)
		case 1, 2:
			id, tm := cedar.PolicyID(fmt.Sprint("binding:", n)), r.IntN(teams)
			c.teamBinding[id] = tm
			effect := "permit"
			if r.IntN(3) == 0 {
				effect = "forbid"
			}
			fmt.Fprintf(&b, "@id(%q) %s (principal in %s, action, resource) when { [%s].contains(resource) && context.port < %d };\n", id, effect, ref("Team", tm), res, r.IntN(3))
		default:
			fmt.Fprintf(&b, "@id(\"binding:%d\") forbid (principal == %s, action, resource) when { context.port == %d };\n", n, ref("User", r.IntN(users)), r.IntN(3))
		}
	}
	return b.String()
}

// custom are 6 custom policies: principal scopes and conditions of every kind.
func (c *corpus) custom() string {
	r := c.r
	var b strings.Builder
	custom := []string{
		`forbid (principal == %[1]s, action, resource) when { context.port == 2 };`,
		`permit (principal in %[2]s, action, resource);`,
		`forbid (principal in %[2]s, action, resource) when { context.port == 1 };`,
		`forbid (principal, action, resource) when { principal == %[1]s && context.port == 0 };`,
		`permit (principal, action, resource) when { principal in %[2]s };`,
		`forbid (principal is Werbot::User, action, resource) when { principal in %[2]s && context.port == 2 };`,
		`forbid (principal, action, resource) when { principal.sponsor == %[1]s };`, // fails for users: no sponsor
		`permit (principal is Werbot::Agent, action, resource) when { principal.sponsor in %[2]s };`,
	}
	for n := range 6 {
		fmt.Fprintf(&b, "@id(\"custom:%d:0\") ", n)
		fmt.Fprintf(&b, custom[r.IntN(len(custom))]+"\n", ref("User", r.IntN(users)), ref("Team", r.IntN(teams)))
	}
	return b.String()
}

type request struct {
	entities cedar.EntityGetter
	req      cedar.Request
}

// store is the stored teams with their nesting.
func (c *corpus) store() cedar.EntityMap {
	base := cedar.EntityMap{}
	for i := range teams {
		if !c.stored[i] {
			continue
		}
		var ps []cedar.EntityUID
		for _, p := range c.teamParents[i] {
			ps = append(ps, uid("Team", p))
		}
		base[uid("Team", i)] = cedar.Entity{UID: uid("Team", i), Parents: cedar.NewEntityUIDSet(ps...)}
	}
	return base
}

// requests are every user and agent on every resource and port, with the
// entities the products give: the stored teams (and their nesting), the
// user's direct teams as its parents, an agent naming its sponsor.
func (c *corpus) requests() []request {
	base := c.store()
	var out []request
	for u := range users {
		var ps []cedar.EntityUID
		for _, tm := range c.userTeams[u] {
			ps = append(ps, uid("Team", tm))
		}
		ents := maps.Clone(base)
		ents[uid("User", u)] = cedar.Entity{UID: uid("User", u), Parents: cedar.NewEntityUIDSet(ps...)}
		for a := range agents {
			ents[uid("Agent", u*agents+a)] = cedar.Entity{UID: uid("Agent", u*agents+a),
				Attributes: cedar.NewRecord(cedar.RecordMap{"sponsor": uid("User", u)})}
		}
		principals := []cedar.EntityUID{uid("User", u)}
		for a := range agents {
			principals = append(principals, uid("Agent", u*agents+a))
		}
		for _, p := range principals {
			for res := range resources {
				for port := range 3 {
					out = append(out, request{entities: ents, req: cedar.Request{Principal: p,
						Action: cedar.NewEntityUID("Werbot::Action", "ssh.connect"), Resource: uid("Resource", res),
						Context: cedar.NewRecord(cedar.RecordMap{"port": cedar.Long(port)})}})
				}
			}
		}
	}
	return out
}
