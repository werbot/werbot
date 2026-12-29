package supportaccess

import (
	"context"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// roleWays are the ways in which people of an organization get another role, admin or
// member: each one signs in through an identity provider, all are in one group of a
// directory (SCIM) that changes, or boss, an owner, changes one after the other.
var roleWays = map[string]func(ctx context.Context, s *stand, org, boss uuid.UUID, role string, people []uuid.UUID) error{
	"sign-in": func(ctx context.Context, s *stand, org, _ uuid.UUID, role string, people []uuid.UUID) error {
		for _, id := range people {
			ref := provider(org)
			ref.Lookup = func(context.Context, string) (uuid.UUID, bool, error) { return id, true, nil }
			ref.Link = func(context.Context, pgx.Tx, uuid.UUID, string) error { return nil }
			if _, err := s.ids.ExternalLogin(ctx, ref, identity.ExternalIdentity{Subject: "x", Groups: []string{role}}, "test"); err != nil {
				return err
			}
		}
		return nil
	},
	"group": func(ctx context.Context, s *stand, org, _ uuid.UUID, role string, people []uuid.UUID) error {
		groups := map[uuid.UUID][]string{}
		for _, id := range people {
			groups[id] = []string{role}
		}
		return s.ids.ChangingGroups(ctx, org, func(ctx context.Context) error {
			return dbx.InOrg(ctx, s.pool, org, uuid.Nil, func(tx pgx.Tx) error {
				if _, err := s.ids.QueueRoles(ctx, tx, provider(org), groups); err != nil {
					return err
				}
				return s.ids.ApplyRoleMappings(ctx, tx, provider(org), groups)
			})
		})
	},
	"by hand": func(ctx context.Context, s *stand, org, boss uuid.UUID, role string, people []uuid.UUID) error {
		for _, id := range people {
			if err := s.ids.UpdateMemberRole(principal.With(ctx, owner(org, boss)), id, role); err != nil {
				return err
			}
		}
		return nil
	},
}

// provider makes the people of its group admin admins of org and the others members.
func provider(org uuid.UUID) identity.IdPRef {
	return identity.IdPRef{OrgID: org, IdPID: uuid.New(), Kind: "oidc", Mapping: []identity.ClaimMapping{{Claim: "groups", Regex: "admin", Role: principal.RoleAdmin}}}
}

// roleRound is one round of meetRoles: people are admins of the organizations homes,
// each with its owner, and ops change their accesses.
type roleRound struct {
	people []uuid.UUID
	homes  map[uuid.UUID]uuid.UUID
	ops    map[string]func(context.Context) error
}

// meetRoles runs rounds rounds. In each one the people lose and get their role in every
// way of roleWays and in every home while the ops of the round go on, all at the same time. Each
// home has a server of its own: one server changes only a few members and groups at once
// (dbx.MemberPlaces, dbx.GroupPlaces), so on one the changes would not meet. A call
// may refuse, but PostgreSQL ends none as a deadlock, none is an internal error, and
// none waits until the end.
func (s *stand) meetRoles(t *testing.T, rounds int, prepare func(t *testing.T) roleRound) {
	t.Helper()
	deadlocks := func() int {
		return one[int](t, s, "SELECT deadlocks::int FROM pg_stat_database WHERE datname = current_database()")
	}
	require.Zero(t, deadlocks(), "control")
	servers := map[uuid.UUID]*stand{}
	var calls, done atomic.Int64
	for round := range rounds {
		r := prepare(t)
		ctx, cancel := context.WithTimeout(t.Context(), revokeWithin)
		var all sync.WaitGroup
		run := func(name string, do func(context.Context) error) {
			calls.Add(1)
			delay := rand.N(15 * time.Millisecond) //nolint:gosec // only spreads them
			all.Go(func() {
				time.Sleep(delay)
				if err := do(ctx); err != nil {
					assert.NotEqual(t, connect.CodeInternal, connect.CodeOf(apperr.ToConnect(err)), "round %d: %s: %v", round, name, err)
				} else {
					done.Add(1)
				}
				assert.NoError(t, ctx.Err(), "round %d: %s waited until the end", round, name)
			})
		}
		for name, do := range r.ops {
			run(name, do)
		}
		for home, boss := range r.homes {
			if servers[home] == nil {
				other, on := s.replica(t), *s
				on.pool, on.ids, on.svc = other.svc.cfg.Pool, other.ids, other.svc
				servers[home] = &on
			}
			on := servers[home]
			for way, change := range roleWays {
				people := slices.Clone(r.people)
				rand.Shuffle(len(people), func(i, j int) { people[i], people[j] = people[j], people[i] })
				run(way+" ends the role", func(ctx context.Context) error { return change(ctx, on, home, boss, principal.RoleMember, people) })
				run(way+" gives the role", func(ctx context.Context) error { return change(ctx, on, home, boss, principal.RoleAdmin, people) })
			}
		}
		all.Wait()
		cancel()
		if t.Failed() {
			return
		}
	}
	assert.Greater(t, done.Load(), calls.Load()/2, "control: most calls go through")
	time.Sleep(1500 * time.Millisecond) // a connection reports its deadlocks once a second
	assert.Zero(t, deadlocks())
}

// customer is a new organization with an owner.
func (s *stand) customer(t *testing.T) (org, boss uuid.UUID) {
	t.Helper()
	org = dbtest.Org(t, s.pool)
	s.exec(t, "INSERT INTO org_setting (org_id) VALUES ($1) ON CONFLICT DO NOTHING", org)
	return org, dbtest.User(t, s.pool, org, principal.RoleOwner)
}

// TestRolesMeetAccessWithoutDeadlock: two people of support are admins of two
// organizations and lose that role in both, by a sign-in, a group and by hand, while an
// owner approves their request, the job ends an access whose time is over, and they
// take an emergency access.
func TestRolesMeetAccessWithoutDeadlock(t *testing.T) {
	s := newLossStand(t)
	s.svc.cfg.Channels = nil // the one of the stand is for one call at a time
	home, boss := s.customer(t)
	homes := map[uuid.UUID]uuid.UUID{home: boss, s.home: s.olaf(t).UserID}
	var started atomic.Int64
	s.meetRoles(t, 60, func(t *testing.T) roleRound {
		r := roleRound{homes: homes, ops: map[string]func(context.Context) error{"expire": s.svc.Expire, "expire on another server": s.svc.Expire}}
		runs, _ := s.customer(t)
		asked, decides := s.customer(t)
		over, _ := s.customer(t)
		for _, name := range []string{"Kim", "Lee"} {
			id := s.newStaff(t, name)
			r.people = append(r.people, id)
			for home := range homes {
				s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'admin') ON CONFLICT (org_id, user_id) DO UPDATE SET role = 'admin'", home, id)
			}
			to := func(org uuid.UUID) func(*NewRequest) {
				return func(in *NewRequest) { in.OrgID, in.RequestedBy = org, id }
			}
			s.active(t, to(runs))
			s.timeUp(t, s.active(t, to(over)))
			waits := s.waiting(t, to(asked))
			urgent, _ := s.customer(t)
			r.ops["approve "+name] = func(ctx context.Context) error {
				_, err := s.svc.Approve(ctx, owner(asked, decides), waits.ID)
				if err == nil {
					started.Add(1)
				}
				return err
			}
			r.ops["emergency "+name] = func(ctx context.Context) error {
				in := s.ask(emergency, to(urgent))
				_, err := s.svc.RequestAccess(principal.With(ctx, principal.Principal{UserID: id, OrgID: s.home, InstanceAdmin: true}), in)
				if err == nil {
					started.Add(1)
				}
				return err
			}
		}
		return r
	})
	assert.Positive(t, started.Load(), "control: accesses start")
}

// TestRoleMeetsApproval: an access that an owner approves at the same moment as the
// requester loses the role at home ends with the role when it came first. When it
// comes second it starts: as before, support needs the right of the installation and an
// own membership, not a role there.
func TestRoleMeetsApproval(t *testing.T) {
	for way, change := range roleWays {
		for _, first := range []string{"approval", "role"} {
			t.Run(way+", "+first+" first", func(t *testing.T) {
				s := newLossStand(t)
				s.exec(t, "UPDATE membership SET role = 'admin' WHERE user_id = $1", s.staff)
				r := s.waiting(t)
				approval := func() error {
					_, err := s.svc.Approve(context.Background(), owner(s.a.ID, s.a.Owner), r.ID)
					return err
				}
				role := func() error {
					return change(context.Background(), s, s.home, s.olaf(t).UserID, principal.RoleMember, []uuid.UUID{s.staff})
				}
				before, after, want := approval, role, "requester_not_admin"
				gate, id := "SELECT FROM support_access_request WHERE id = $1 FOR UPDATE", r.ID
				if first == "role" {
					before, after, want = role, approval, "open"
					gate, id = "SELECT FROM membership WHERE user_id = $1 FOR UPDATE", s.staff
				}
				firstErr, secondErr := dbtest.InOrder(t, s.sys, before, after, gate, id)
				require.NoError(t, firstErr)
				require.NoError(t, secondErr)
				assert.Equal(t, want, dbtest.SupportState(t, s.pool, r.ID))
				assert.Equal(t, "member", one[string](t, s, "SELECT role FROM membership WHERE user_id = $1 AND org_id = $2", s.staff, s.home))
			})
		}
	}
}

// TestRoleEndsLiveAccess: with the role at home the access is over at once: no sign-in
// opens it and the open one is refused. The job then closes the request and says why.
func TestRoleEndsLiveAccess(t *testing.T) {
	for way, change := range roleWays {
		t.Run(way, func(t *testing.T) {
			s := newLossStand(t)
			s.exec(t, "UPDATE membership SET role = 'admin' WHERE user_id = $1", s.staff)
			r := s.active(t)
			_, err := s.ids.Membership(t.Context(), s.a.ID, s.staff)
			require.NoError(t, err, "control")
			session := s.live(t, s.a.ID, s.staff)
			require.NoError(t, change(t.Context(), s, s.home, s.olaf(t).UserID, principal.RoleMember, []uuid.UUID{s.staff}))
			_, err = s.ids.Membership(t.Context(), s.a.ID, s.staff)
			require.Error(t, err)
			require.NoError(t, s.svc.Expire(t.Context()))
			assert.Equal(t, statusEnded, s.now(t, r.ID).Status)
			assert.Zero(t, s.members(t, r))
			events := s.events(t, &s.a.ID)
			assert.Equal(t, "requester_not_admin", events[len(events)-1].Data["reason"])
			assert.Equal(t, reasonEnded, s.asked(t, session))
		})
	}
}
