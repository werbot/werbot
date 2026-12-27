package supportaccess

import (
	"context"
	"errors"
	"maps"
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

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// gathering is a round: member and boss, an owner, both of the organizations a and c, and
// staff with an access to a.
type gathering struct {
	*stand
	c, ownerC, member, boss uuid.UUID
	access                  Request
}

// newGathering has new people in a and c.
func (s *stand) newGathering(t *testing.T, c, ownerC uuid.UUID) *gathering {
	t.Helper()
	by := *s
	by.staff = s.newStaff(t, "Kim")
	m := &gathering{stand: &by, c: c, ownerC: ownerC, member: dbtest.User(t, s.pool, s.a.ID, principal.RoleMember), boss: dbtest.User(t, s.pool, s.a.ID, principal.RoleOwner)}
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'owner'), ($1, $3, 'owner')", c, m.member, m.boss)
	m.access = m.active(t)
	return m
}

// ops are all ways in which these people are changed at the same time, by name.
func (m *gathering) ops(t *testing.T) map[string]func(context.Context) error {
	t.Helper()
	in := *m.stand // the same changes in c
	in.a = dbtest.Tenant{ID: m.c, Owner: m.ownerC}
	ops := map[string]func(context.Context) error{
		"revoke": func(ctx context.Context) error {
			_, err := m.svc.Revoke(ctx, owner(m.a.ID, m.a.Owner), m.access.ID)
			return err
		},
		"staff removed at home": func(ctx context.Context) error {
			return m.ids.RemoveMember(principal.With(ctx, principal.Principal{UserID: m.olaf(t).UserID, OrgID: m.home, Role: principal.RoleOwner}), m.staff)
		},
		"both signed out in one transaction": func(ctx context.Context) error { // as one SET of an identity provider
			return dbx.System(ctx, m.pool, dbx.ReasonSupport, func(tx pgx.Tx) error {
				for _, id := range []uuid.UUID{m.member, m.boss} {
					if err := m.ids.RevokeSessions(ctx, tx, m.a.ID, id, identity.ReasonIdP); err != nil {
						return err
					}
				}
				return nil
			})
		},
		"switch": func(ctx context.Context) error {
			by := *m.stand
			by.staff = m.member
			p, err := by.signedIn(ctx, m.a.ID)
			if err != nil {
				return errors.Join(err, apperr.ErrNotFound) // deleted meanwhile
			}
			_, err = m.ids.SwitchOrganization(principal.With(ctx, p), m.c, "test")
			return err
		},
		"expire": m.svc.Expire,
	}
	for name, change := range changes {
		for who, id := range map[string]uuid.UUID{"member": m.member, "boss": m.boss} {
			ops[who+" "+name+" in a"] = func(ctx context.Context) error { return change(ctx, m.stand, id) }
			ops[who+" "+name+" in c"] = func(ctx context.Context) error { return change(ctx, &in, id) }
		}
	}
	return ops
}

// TestMemberChangesMeetStartsWithoutDeadlock: changes of members and owners of two
// organizations, the deletion of their accounts, a switch, the end of a support access and
// the session starts of all these people meet on two servers. A change may refuse, as
// another one was first; none is the victim of a deadlock or waits until the end.
func TestMemberChangesMeetStartsWithoutDeadlock(t *testing.T) {
	const rounds, changesAtOnce = 60, 7
	s := newLossStand(t)
	c := dbtest.Org(t, s.pool)
	ownerC := dbtest.User(t, s.pool, c, principal.RoleOwner)
	first, second := s.server(t, 24), s.server(t, 24)
	var done atomic.Int64
	for round := range rounds {
		m := s.newGathering(t, c, ownerC)
		var stops []func()
		for _, f := range []struct{ org, user uuid.UUID }{{s.a.ID, m.member}, {c, m.member}, {s.a.ID, m.boss}, {c, m.boss}, {s.a.ID, m.staff}} {
			_, stop := s.floodOf(t, f.org, f.user, first, second)
			stops = append(stops, stop)
		}
		ops := m.ops(t)
		names := slices.Collect(maps.Keys(ops))
		rand.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
		names = names[:changesAtOnce]
		ctx, cancel := context.WithTimeout(t.Context(), revokeWithin)
		var all sync.WaitGroup
		for _, name := range names {
			delay := rand.N(10 * time.Millisecond) //nolint:gosec // only spreads them
			all.Go(func() {
				time.Sleep(delay)
				if err := ops[name](ctx); err != nil {
					assert.NotEqual(t, connect.CodeInternal, connect.CodeOf(apperr.ToConnect(err)), "round %d: %s of %v: %v", round, name, names, err)
				} else {
					done.Add(1)
				}
				assert.NoError(t, ctx.Err(), "round %d: %s of %v waited until the end", round, name, names)
			})
		}
		all.Wait()
		cancel()
		for _, stop := range stops {
			stop()
		}
		if t.Failed() {
			return
		}
	}
	assert.Greater(t, done.Load(), int64(rounds*changesAtOnce/3), "control: most changes go through")
	first.Close() // with it the server counts its deadlocks
	second.Close()
	assert.Zero(t, one[int](t, s, "SELECT deadlocks::int FROM pg_stat_database WHERE datname = current_database()"))
}
