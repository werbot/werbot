package identity

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// twin is an organization with the crowd of another one, and a team in which nobody is.
type twin struct {
	dbtest.Tenant
	team, staff uuid.UUID
}

// twins returns two organizations with the same n people, of every kind: members, admins by
// hand, owners, disabled ones. Each has an owner and a temporary member of its own.
func twins(t *testing.T, s commonStand, n int) (many, one twin, people []uuid.UUID) {
	t.Helper()
	exec := func(sql string, args ...any) {
		_, err := s.sys.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	build := func(name string) twin {
		w := twin{Tenant: dbtest.NewTenant(t, s.sys, name)}
		w.team = dbtest.Team(t, s.sys, w.ID)
		staff, request := dbtest.NewSupport(t, s.sys, w.Tenant)
		dbtest.GrantSupport(t, s.sys, request)
		w.staff = staff
		return w
	}
	many, one = build("many"), build("one")
	for i := range n {
		role := []string{principal.RoleMember, principal.RoleMember, principal.RoleAdmin, principal.RoleMember, principal.RoleOwner}[i%5]
		u := dbtest.User(t, s.sys, many.ID, role)
		exec("INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, $3)", one.ID, u, role)
		people = append(people, u)
		if i%7 == 0 {
			exec("UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", u)
		}
	}
	return many, one, people
}

// state is who has which role and is in the team of w, and the events since from. The own
// ids of w have names.
func (w twin) state(t *testing.T, s commonStand, from time.Time) (out string) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), `SELECT string_agg(r, E'\n' ORDER BY r) FROM (
		SELECT concat_ws(' ', 'member', user_id, role, disabled_at IS NULL, support_request_id IS NULL) r FROM membership WHERE org_id = $1
		UNION ALL SELECT concat_ws(' ', 'team', team_id, user_id) FROM team_member WHERE org_id = $1
		UNION ALL SELECT concat_ws(' ', 'event', actor_user_id, actor_kind, action, target_type, target_id, ip, data)
			FROM audit_event WHERE org_id = $1 AND created_at > $2)`, w.ID, from).Scan(&out))
	return strings.NewReplacer(w.ID.String(), "the organization", w.team.String(), "the team", w.Team.String(), "the other team", w.staff.String(), "the staff",
		w.Owner.String(), "the owner", w.Admin.String(), "the admin", w.Member.String(), "the member").Replace(out)
}

// step is one part of a change, which the caller of the two ways may refuse apart.
type step func(tx pgx.Tx) error

// change is a random change of members and roles.
type change struct {
	joins, leaves  []uuid.UUID
	admins, others map[uuid.UUID][]string // by the role that the groups give
}

func randomChange(round int, people, strangers []uuid.UUID) change {
	rnd := rand.New(rand.NewPCG(uint64(round), 47)) //nolint:gosec // the same in every run
	c := change{admins: map[uuid.UUID][]string{}, others: map[uuid.UUID][]string{}}
	for i, u := range slices.Concat(people, strangers) {
		names := [][]string{nil, {"admins"}, {"staff"}, {"x", "admins"}, {"x"}}[rnd.IntN(5)]
		if slices.Contains(names, "admins") {
			c.admins[u] = names
		} else {
			c.others[u] = names
		}
		if rnd.IntN(2) == 0 {
			c.leaves = append(c.leaves, u)
		} else if i < len(people) && rnd.IntN(3) > 0 {
			c.joins = append(c.joins, u)
		}
	}
	return c
}

// atOnce makes c in w by the calls for many.
func (c change) atOnce(ctx context.Context, svc *Service, w twin, ref IdPRef) []step {
	return []step{
		func(tx pgx.Tx) error { return svc.SetTeamMembersTx(ctx, tx, w.ID, w.team, c.joins, true) },
		func(tx pgx.Tx) error { return svc.SetTeamMembersTx(ctx, tx, w.ID, w.team, c.leaves, false) },
		func(tx pgx.Tx) error { return svc.ApplyRoleMappings(ctx, tx, ref, c.others) },
		func(tx pgx.Tx) error { return svc.ApplyRoleMappings(ctx, tx, ref, c.admins) },
	}
}

// oneByOne makes c in w person by person. Who is no member of w has nothing to leave.
func (c change) oneByOne(ctx context.Context, svc *Service, w twin, ref IdPRef) []step {
	team := func(users []uuid.UUID, member bool) step {
		return func(tx pgx.Tx) error {
			for _, u := range users {
				if err := svc.SetTeamMemberTx(ctx, tx, w.ID, w.team, u, member); err != nil && (member || !errors.Is(err, apperr.ErrNotFound)) {
					return err
				}
			}
			return nil
		}
	}
	roles := func(groups map[uuid.UUID][]string) step {
		return func(tx pgx.Tx) error {
			for u, names := range groups {
				if err := svc.ApplyRoleMapping(ctx, tx, ref, u, names); err != nil {
					return err
				}
			}
			return nil
		}
	}
	return []step{team(c.joins, true), team(c.leaves, false), roles(c.others), roles(c.admins)}
}

// begins are a transaction in an organization and one of the system, where only the
// statements themselves keep the organizations apart.
func (s commonStand) begins(ctx context.Context, org uuid.UUID) []func(func(pgx.Tx) error) error {
	return []func(func(pgx.Tx) error) error{
		func(fn func(pgx.Tx) error) error { return dbx.InOrg(ctx, s.app, org, uuid.Nil, fn) },
		func(fn func(pgx.Tx) error) error { return dbx.System(ctx, s.app, dbx.ReasonModule, fn) },
	}
}

// run runs steps in one transaction and says which the organization, not active, has refused.
func (w twin) run(t *testing.T, begin func(func(pgx.Tx) error) error, steps []step) (refused []bool) {
	t.Helper()
	require.NoError(t, begin(func(tx pgx.Tx) error {
		for _, fn := range steps {
			err := pgx.BeginFunc(t.Context(), tx, func(tx pgx.Tx) error { return fn(tx) })
			if err != nil && !errors.Is(err, orgstate.ErrSuspended) {
				return err
			}
			refused = append(refused, err != nil)
		}
		return nil
	}))
	return refused
}

// TestManyAsOneByOne: random people join a team, leave it and get the roles of random groups,
// in one organization by the calls for many and in its twin person by person. Teams, roles,
// events, refusals and whether the gateways are told are the same after each round, also in
// an organization that is not active. People of B and nobody are among them; B stays as it is.
func TestManyAsOneByOne(t *testing.T) {
	s := newCommonStand(t, 0)
	many, one, people := twins(t, s, 200)
	strangers := []uuid.UUID{many.Owner, many.staff, one.staff, s.b.Member, s.b.Owner, uuid.New()}
	b := s.rows(t, s.b.ID)
	ref := IdPRef{IdPID: uuid.New(), Mapping: []ClaimMapping{adminRule, {Claim: "groups", Regex: "staff", Role: principal.RoleMember}, {Claim: "groups", Regex: ".*", TeamID: &many.team}}}
	told, err := s.sys.Acquire(t.Context())
	require.NoError(t, err)
	defer told.Release()
	_, err = told.Exec(t.Context(), "LISTEN werbot_org_changed")
	require.NoError(t, err)
	events, signals, refusals := 0, 0, map[string]int{}
	for round := range 24 {
		state := []string{orgstate.Active, orgstate.Active, orgstate.Suspended}[round%3]
		_, err := s.sys.Exec(t.Context(), "UPDATE organization SET state = $2 WHERE id = ANY($1)", []uuid.UUID{many.ID, one.ID}, state)
		require.NoError(t, err)
		drain(t, told.Conn())
		c, from := randomChange(round, people, strangers), time.Now()
		ref.OrgID = many.ID
		all := many.run(t, s.begins(t.Context(), many.ID)[round%2], c.atOnce(t.Context(), s.svc, many, ref))
		ref.OrgID = one.ID
		single := one.run(t, s.begins(t.Context(), one.ID)[round%2], c.oneByOne(t.Context(), s.svc, one, ref))
		heard := drain(t, told.Conn())
		assert.Equal(t, single, all, "refusals")
		assert.Equal(t, slices.Contains(heard, one.ID.String()), slices.Contains(heard, many.ID.String()), "the gateways are told")
		require.Equal(t, one.state(t, s, from), many.state(t, s, from), "round %d, %s", round, state)
		events += count(t, s.sys, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND created_at > $2 AND action = 'member.role_update'", many.ID, from)
		signals += len(heard)
		refusals[fmt.Sprint(all)]++
	}
	t.Log(events, signals, refusals)
	assert.Greater(t, events, 500, "control: roles change")
	assert.NotZero(t, signals, "control")
	assert.NotZero(t, refusals["[true false false true]"], "control: not active, nobody joins or becomes an admin")
	assert.Equal(t, b, s.rows(t, s.b.ID))
}

// drain returns the notifications that have come.
func drain(t *testing.T, c *pgx.Conn) (all []string) {
	t.Helper()
	for {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		n, err := c.WaitForNotification(ctx)
		cancel()
		if err != nil {
			return all
		}
		all = append(all, n.Payload)
	}
}

// TestManyRefuse: a team or a person of B is refused as by the call for one person, before
// anything is written, and tx stays usable.
func TestManyRefuse(t *testing.T) {
	s := newCommonStand(t, 0)
	ours, theirs := dbtest.Team(t, s.sys, s.a.ID), dbtest.Team(t, s.sys, s.b.ID, s.b.Member)
	b := s.rows(t, s.b.ID)
	for _, begin := range s.begins(t.Context(), s.a.ID) {
		require.NoError(t, begin(func(tx pgx.Tx) error {
			for _, member := range []bool{true, false} {
				require.ErrorIs(t, s.svc.SetTeamMembersTx(t.Context(), tx, s.a.ID, theirs, []uuid.UUID{s.a.Member, s.b.Member}, member), apperr.ErrNotFound)
			}
			require.ErrorIs(t, s.svc.SetTeamMembersTx(t.Context(), tx, s.a.ID, ours, []uuid.UUID{s.a.Member, s.b.Member}, true), apperr.ErrNotFound)
			return nil
		}))
	}
	assert.Zero(t, count(t, s.sys, "SELECT count(*) FROM team_member WHERE team_id = $1", ours))
	assert.Equal(t, b, s.rows(t, s.b.ID))
}

// TestManyNotActive: in an organization that is not active one call takes the role from an
// admin and refuses it to a member, and tx stays usable.
func TestManyNotActive(t *testing.T) {
	s := newCommonStand(t, 0)
	_, err := s.sys.Exec(t.Context(), "UPDATE organization SET state = $2 WHERE id = $1", s.a.ID, orgstate.Suspended)
	require.NoError(t, err)
	ref := IdPRef{OrgID: s.a.ID, IdPID: uuid.New(), Mapping: []ClaimMapping{adminRule}}
	require.NoError(t, dbx.InOrg(t.Context(), s.app, s.a.ID, uuid.Nil, func(tx pgx.Tx) error {
		require.ErrorIs(t, s.svc.ApplyRoleMappings(t.Context(), tx, ref, map[uuid.UUID][]string{s.a.Admin: nil, s.a.Member: {"admins"}}), orgstate.ErrSuspended)
		return nil
	}))
	assert.Equal(t, 2, count(t, s.sys, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = ANY($2) AND role = 'member'", s.a.ID, []uuid.UUID{s.a.Admin, s.a.Member}))
	assert.Equal(t, 1, count(t, s.sys, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'member.role_update'", s.a.ID))
}

// TestManyGoByID: while somebody else has the membership in the middle, the calls for many have
// locked the one before it by id and not the one behind it, whatever the order of the list and
// on the disk.
func TestManyGoByID(t *testing.T) {
	s := newCommonStand(t, 0)
	team := dbtest.Team(t, s.sys, s.a.ID)
	var people []uuid.UUID
	for _, first := range []string{"f", "8", "1"} {
		id := uuid.MustParse(first + "0000000-0000-4000-8000-000000000001")
		_, err := s.sys.Exec(t.Context(), "INSERT INTO users (id, email, login, name, password_hash) VALUES ($1, $2 || '@x.test', $2, 'x', '')", id, "by-id-"+first)
		require.NoError(t, err)
		_, err = s.sys.Exec(t.Context(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.a.ID, id)
		require.NoError(t, err)
		people = append(people, id)
	}
	ref := IdPRef{OrgID: s.a.ID, IdPID: uuid.New(), Mapping: []ClaimMapping{adminRule}}
	admins := map[uuid.UUID][]string{people[0]: {"admins"}, people[1]: {"admins"}, people[2]: {"admins"}}
	for name, change := range map[string]func(tx pgx.Tx) error{
		"join":  func(tx pgx.Tx) error { return s.svc.SetTeamMembersTx(t.Context(), tx, s.a.ID, team, people, true) },
		"roles": func(tx pgx.Tx) error { return s.svc.ApplyRoleMappings(t.Context(), tx, ref, admins) },
	} {
		t.Run(name, func(t *testing.T) {
			held, err := s.sys.Begin(t.Context())
			require.NoError(t, err)
			defer held.Rollback(t.Context()) //nolint:errcheck // a no-op after the first one
			_, err = held.Exec(t.Context(), "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE", s.a.ID, people[1])
			require.NoError(t, err)
			done := make(chan error, 1)
			go func() { done <- dbx.InOrg(t.Context(), s.app, s.a.ID, uuid.Nil, change) }()
			var free []uuid.UUID
			assert.Eventually(t, func() bool {
				rows, _ := s.sys.Query(t.Context(), "SELECT user_id FROM membership WHERE org_id = $1 AND user_id = ANY($2) FOR UPDATE SKIP LOCKED", s.a.ID, people)
				free, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
				return err == nil && slices.Equal(free, people[:1])
			}, 3*time.Second, 20*time.Millisecond, "the last one by id is free, and no other")
			require.NoError(t, held.Rollback(t.Context()))
			require.NoError(t, <-done, free)
		})
	}
}
