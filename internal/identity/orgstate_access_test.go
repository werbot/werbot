package identity

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// roleStand is an organization with an admin adam and a member bob, both in the
// team old and none in the team ops, whose provider maps the group ops-admins to
// the role admin.
type roleStand struct {
	*limitStand
	org, adam, bob, ops, old uuid.UUID
	ref                      IdPRef
}

func newRoleStand(t *testing.T, s *limitStand, org uuid.UUID) roleStand {
	t.Helper()
	r := roleStand{limitStand: s, org: org, adam: seedUser(t, s.pool, org, "adam", principal.RoleAdmin), bob: seedUser(t, s.pool, org, "bob", principal.RoleMember)}
	r.ops, r.old = seedTeam(t, s.pool, org, "ops"), seedTeam(t, s.pool, org, "old", r.adam, r.bob)
	r.ref = linkRef(s.pool, org, seedProvider(t, s.pool, org, "corp", true),
		ClaimMapping{Claim: "groups", Regex: "ops-admins", Role: principal.RoleAdmin},
		ClaimMapping{Claim: "groups", Regex: "ops-admins", TeamID: &r.ops}, ClaimMapping{Claim: "groups", Regex: "old", TeamID: &r.old})
	return r
}

func (r roleStand) inTx(fn func(tx pgx.Tx) error) error {
	return dbx.InOrg(r.t.Context(), r.svc.pool, r.org, uuid.Nil, fn)
}

func (r roleStand) setRole(user uuid.UUID, groups ...string) error {
	return r.inTx(func(tx pgx.Tx) error { return r.svc.ApplyRoleMapping(r.t.Context(), tx, r.ref, user, groups) })
}

func (r roleStand) setTeam(team, user uuid.UUID, member bool) error {
	return r.inTx(func(tx pgx.Tx) error { return r.svc.SetTeamMemberTx(r.t.Context(), tx, r.org, team, user, member) })
}

func (r roleStand) teams(user uuid.UUID) []uuid.UUID {
	r.t.Helper()
	ids, err := r.svc.UserTeams(r.t.Context(), r.org, user)
	require.NoError(r.t, err)
	return ids
}

// TestGroupsOfInactiveOrg: in an organization that is not active the groups of a
// provider give nobody a higher role or a team, also when the module goes on
// after the refusal, and take both away as ever; what changes nothing passes, so
// a provider may repeat itself. The refused change passes after the resumption.
func TestGroupsOfInactiveOrg(t *testing.T) {
	for state, want := range inactive {
		t.Run(state, func(t *testing.T) {
			s := newLimitStand(t)
			a := newRoleStand(t, s, s.a)
			s.setState(s.a, state)
			b := roleStand{limitStand: s, org: s.b, bob: seedUser(t, s.pool, s.b, "bert", principal.RoleMember)}
			b.ops = seedTeam(t, s.pool, s.b, "ops")
			b.ref = IdPRef{OrgID: s.b, IdPID: uuid.New(), Mapping: a.ref.Mapping[:1]}

			require.ErrorIs(t, a.setRole(a.bob, "ops-admins"), want)
			require.ErrorIs(t, a.setTeam(a.ops, a.bob, true), want)
			require.NoError(t, a.inTx(func(tx pgx.Tx) error { // a module that goes on
				assert.ErrorIs(t, a.svc.ApplyRoleMapping(t.Context(), tx, a.ref, a.bob, []string{"ops-admins"}), want)
				assert.ErrorIs(t, a.svc.SetTeamMemberTx(t.Context(), tx, a.org, a.ops, a.bob, true), want)
				return nil
			}))
			assert.Equal(t, principal.RoleMember, roleOf(t, s.pool, a.org, a.bob))
			assert.Equal(t, []uuid.UUID{a.old}, a.teams(a.bob))
			assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'member.role_update'", a.org))

			require.NoError(t, a.setRole(a.adam, "ops-admins"), "admin already")
			require.NoError(t, a.setTeam(a.old, a.bob, true), "in the team already")
			for range 2 {
				require.NoError(t, a.setRole(a.adam), "a lower role")
				require.NoError(t, a.setTeam(a.old, a.bob, false), "out of the team")
			}
			assert.Equal(t, principal.RoleMember, roleOf(t, s.pool, a.org, a.adam))
			assert.Empty(t, a.teams(a.bob))

			require.NoError(t, b.setRole(b.bob, "ops-admins"), "organization B")
			require.NoError(t, b.setTeam(b.ops, b.bob, true), "organization B")
			assert.Equal(t, principal.RoleAdmin, roleOf(t, s.pool, b.org, b.bob))

			s.setState(s.a, orgstate.Active)
			require.NoError(t, a.setRole(a.bob, "ops-admins"))
			require.NoError(t, a.setTeam(a.ops, a.bob, true))
			assert.Equal(t, principal.RoleAdmin, roleOf(t, s.pool, a.org, a.bob))
			assert.Equal(t, []uuid.UUID{a.ops}, a.teams(a.bob))
		})
	}
}

// TestGroupChangeBothWaysInactiveOrg: a request that takes a member out of one team
// and into another is refused as a whole in an organization that is not active, each
// time it comes, and does both after the resumption.
func TestGroupChangeBothWaysInactiveOrg(t *testing.T) {
	for state, want := range inactive {
		t.Run(state, func(t *testing.T) {
			s := newLimitStand(t)
			a := newRoleStand(t, s, s.a)
			move := func() error {
				return a.inTx(func(tx pgx.Tx) error {
					if err := s.svc.SetTeamMemberTx(t.Context(), tx, a.org, a.old, a.bob, false); err != nil {
						return err
					}
					return s.svc.SetTeamMemberTx(t.Context(), tx, a.org, a.ops, a.bob, true)
				})
			}
			s.setState(s.a, state)
			for range 2 {
				require.ErrorIs(t, move(), want)
				assert.Equal(t, []uuid.UUID{a.old}, a.teams(a.bob))
			}
			s.setState(s.a, orgstate.Active)
			require.NoError(t, move())
			assert.Equal(t, []uuid.UUID{a.ops}, a.teams(a.bob))
		})
	}
}

// TestLoginMappingInactiveOrg: a login through a provider goes on in an
// organization that is not active and takes away what the groups no longer give,
// but gives neither a role nor a team; the next login after the resumption does.
func TestLoginMappingInactiveOrg(t *testing.T) {
	for state := range inactive {
		t.Run(state, func(t *testing.T) {
			s := newLimitStand(t)
			a := newRoleStand(t, s, s.a)
			rules := a.ref.Mapping
			login := func(who string, groups ...string) {
				t.Helper()
				in := externalIn("sub-"+who, who+"@example.com")
				in.Groups = groups
				_, err := extLogin(t, s.svc, a.ref, in)
				require.NoError(t, err)
			}
			s.setState(s.a, state)
			login("bob", "ops-admins")
			login("adam")
			assert.Equal(t, principal.RoleMember, roleOf(t, s.pool, a.org, a.bob))
			assert.Equal(t, principal.RoleMember, roleOf(t, s.pool, a.org, a.adam), "a lower role")
			assert.Empty(t, a.teams(a.bob), "out of old, not in ops")
			for _, teams := range []bool{true, false} { // the rules of one kind only
				a.ref.Mapping = slices.DeleteFunc(slices.Clone(rules), func(r ClaimMapping) bool { return (r.TeamID != nil) != teams })
				login("bob", "ops-admins")
				assert.Equal(t, principal.RoleMember, roleOf(t, s.pool, a.org, a.bob), "team rules: %v", teams)
				assert.Empty(t, a.teams(a.bob), "team rules: %v", teams)
			}
			a.ref.Mapping = rules

			s.setState(s.a, orgstate.Active)
			login("bob", "ops-admins")
			assert.Equal(t, principal.RoleAdmin, roleOf(t, s.pool, a.org, a.bob))
			assert.Equal(t, []uuid.UUID{a.ops}, a.teams(a.bob))
		})
	}
}
