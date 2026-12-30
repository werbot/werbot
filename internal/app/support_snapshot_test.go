package app

import (
	"context"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// tableGate keeps every reader of a table waiting until it opens.
type tableGate struct {
	pgx.Tx
	table string
	waits func() (int, error) // how many wait for the table
}

func (s supportPolicy) gate(t *testing.T, table string) tableGate {
	t.Helper()
	login := dbtest.LoginPool(t, s.pool) // not s.sys: it has two connections, and a test two gates
	tx, err := login.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) }) // a no-op after open
	_, err = tx.Exec(t.Context(), "SET LOCAL ROLE werbot_system")
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), "LOCK TABLE "+pgx.Identifier{table}.Sanitize()+" IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	return tableGate{tx, table, func() (n int, err error) {
		err = login.QueryRow(t.Context(), `SELECT count(*) FROM pg_locks
			WHERE NOT granted AND relation = $1::regclass AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`, table).Scan(&n)
		return n, err
	}}
}

// reached returns once somebody waits for the table.
func (g tableGate) reached(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return g.waiting(t) > 0 }, 30*time.Second, 5*time.Millisecond, "the build does not wait for %s", g.table)
}

// waiting is how many wait for the table now.
func (g tableGate) waiting(t *testing.T) int {
	t.Helper()
	n, err := g.waits()
	assert.NoError(t, err)
	return n
}

func (g tableGate) open(t *testing.T) {
	t.Helper()
	require.NoError(t, g.Commit(t.Context()))
}

// build builds the snapshot of the pool in a goroutine; the result waits for it.
func (s supportPolicy) build(t *testing.T) (result func() *gatewayv1.Snapshot) {
	t.Helper()
	var snap *gatewayv1.Snapshot
	built := make(chan error, 1)
	go func() {
		var err error
		snap, err = buildSnapshot(s.owner, s.snaps, s.f.OrgID, s.f.GatewayID)
		built <- err
	}()
	return func() *gatewayv1.Snapshot {
		require.NoError(t, <-built)
		return snap
	}
}

// lets reports whether a gateway that has snap lets user, with the teams of snap, connect on
// port 22, and whether user is a member in snap.
func (s supportPolicy) lets(t *testing.T, snap *gatewayv1.Snapshot, user uuid.UUID) (allow, member bool) {
	t.Helper()
	pol, err := gateway.CompilePolicy(snap)
	require.NoError(t, err)
	web, ok := pol.Resource("web")
	require.True(t, ok)
	u := gateway.User{ID: user}
	if i := slices.Index(memberIDs(snap), user.String()); i >= 0 {
		member = true
		for _, id := range snap.GetMembers()[i].GetTeamIds() {
			u.TeamIDs = append(u.TeamIDs, uuid.MustParse(id))
		}
	}
	allow, _ = pol.Authorize(gateway.AccessRequest{User: u, Resource: web, IP: netip.MustParseAddr("10.1.2.3"), Time: time.Now(), Port: 22})
	return allow, member
}

// TestSupportJoinsDuringSnapshot: support that becomes a member while a snapshot is built is a
// member in it only together with the clause that leaves it out. The build waits while it
// reads the members, while it reads the policy, and after both.
func TestSupportJoinsDuringSnapshot(t *testing.T) {
	for _, table := range []string{"team_member", "custom_policy", "org_setting"} {
		t.Run(table, func(t *testing.T) {
			s := newSupportPolicy(t)
			dbtest.EndSupport(t, s.pool, s.request)
			s.request = dbtest.AskSupport(t, s.pool, s.request)
			gate := s.gate(t, table)
			result := s.build(t)
			gate.reached(t)
			dbtest.GrantSupport(t, s.pool, s.request)
			_, err := gate.Exec(t.Context(), joinTeam, s.f.OrgID, s.team, s.staff)
			require.NoError(t, err)
			gate.open(t)

			snap := result()
			require.NotEmpty(t, snap.GetCedarPolicies())
			if _, member := s.lets(t, snap, s.staff); member {
				assert.Contains(t, snap.GetCedarPolicies(), s.clause(), "a member of whom the policy does not know that it is support")
			}
			allow, member := s.lets(t, s.build(t)(), s.staff)
			assert.True(t, member, "in the next snapshot")
			assert.False(t, allow)
		})
	}
}

// TestSupportChangesDuringSnapshot: who is support when the members or when the rules are
// read gets nothing from a team or a permit, whatever happens in between. The person has the
// team in the members, and one of the two reads does not know it as support: the access
// ends before the rules are read and the next one starts after that, or a regular member
// goes and comes back as support.
func TestSupportChangesDuringSnapshot(t *testing.T) {
	type step func(t *testing.T, s *supportPolicy)
	next := func(t *testing.T, s *supportPolicy) {
		s.request = dbtest.AskSupport(t, s.pool, s.request)
		dbtest.GrantSupport(t, s.pool, s.request)
	}
	for name, c := range map[string]struct{ before, afterMembers, afterRules step }{
		"an access ends and the next one starts": {
			before:       func(*testing.T, *supportPolicy) {},
			afterMembers: func(t *testing.T, s *supportPolicy) { dbtest.EndSupport(t, s.pool, s.request) },
			afterRules:   next,
		},
		"a regular member comes back as support": {
			before: func(t *testing.T, s *supportPolicy) {
				dbtest.EndSupport(t, s.pool, s.request)
				s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.f.OrgID, s.staff)
				s.exec(t, joinTeam, s.f.OrgID, s.team, s.staff)
				allow, _ := s.lets(t, s.build(t)(), s.staff)
				require.True(t, allow, "a regular member")
			},
			afterMembers: func(t *testing.T, s *supportPolicy) {
				s.exec(t, "DELETE FROM membership WHERE user_id = $1 AND org_id = $2", s.staff, s.f.OrgID)
				next(t, s)
			},
			afterRules: func(*testing.T, *supportPolicy) {},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSupportPolicy(t)
			c.before(t, &s)
			rules, rest := s.gate(t, "mfa_rule"), s.gate(t, "org_setting") // read before the list of support, after the rules
			result := s.build(t)
			rules.reached(t)
			c.afterMembers(t, &s)
			rules.open(t)
			rest.reached(t)
			c.afterRules(t, &s)
			rest.open(t)

			snap := result()
			allow, member := s.lets(t, snap, s.staff)
			require.True(t, member)
			assert.False(t, allow, "support")
			assert.Contains(t, snap.GetCedarPolicies(), s.clause())
			allow, _ = s.lets(t, snap, s.f.MemberID)
			assert.True(t, allow, "a regular member in the same snapshot")
		})
	}
}

// TestMemberLeavesDuringSnapshot: whoever is disabled, removed or both while a snapshot is
// built gets nothing from it, by a binding of their own, their team or a permit: neither a
// regular member nor support. So does one who was disabled before and is removed then, also
// when the person is a member again, who has none of the bindings from before.
func TestMemberLeavesDuringSnapshot(t *testing.T) {
	type step func(t *testing.T, s *supportPolicy, user uuid.UUID)
	nothing := func(*testing.T, *supportPolicy, uuid.UUID) {}
	disable := func(t *testing.T, s *supportPolicy, user uuid.UUID) {
		s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'removed' WHERE org_id = $1 AND user_id = $2", s.f.OrgID, user)
	}
	remove := func(t *testing.T, s *supportPolicy, user uuid.UUID) {
		if user == s.staff {
			dbtest.EndSupport(t, s.pool, s.request)
			return
		}
		s.exec(t, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", s.f.OrgID, user)
	}
	for name, c := range map[string]struct{ before, during step }{
		"removed":              {nothing, remove},
		"disabled":             {nothing, disable},
		"disabled and removed": {nothing, func(t *testing.T, s *supportPolicy, user uuid.UUID) { disable(t, s, user); remove(t, s, user) }},
		"removed later":        {disable, remove},
		"back again": {disable, func(t *testing.T, s *supportPolicy, user uuid.UUID) {
			remove(t, s, user)
			if user == s.staff {
				s.request = dbtest.AskSupport(t, s.pool, s.request)
				dbtest.GrantSupport(t, s.pool, s.request)
				return
			}
			s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.f.OrgID, user)
		}},
	} {
		for _, who := range []string{"member", "member with a binding", "support"} {
			t.Run(name+"/"+who, func(t *testing.T) {
				s := newSupportPolicy(t)
				user := s.f.MemberID
				if who == "support" {
					user = s.staff
				}
				if who != "member" {
					s.bind(s.owner, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: user.String(), ResourceId: s.f.ResourceID.String()})
				}
				allow, _ := s.lets(t, s.build(t)(), user)
				require.True(t, allow, "control")
				c.before(t, &s, user)

				gate := s.gate(t, "lock") // read after the bindings
				result := s.build(t)
				gate.reached(t)
				c.during(t, &s, user)
				gate.open(t)
				snap := result()
				allow, member := s.lets(t, snap, user)
				require.True(t, member, "read before that")
				assert.False(t, allow)
				allow, _ = s.lets(t, snap, s.f.OwnerID)
				assert.True(t, allow, "somebody else in the same snapshot")
			})
		}
	}
}
