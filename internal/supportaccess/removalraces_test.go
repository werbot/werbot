package supportaccess

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/instance"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
)

// replica is one of several servers on the database of a stand.
type replica struct {
	svc  *Service
	ids  *identity.Service
	inst *instance.Service
}

func (s *stand) replica(t *testing.T) replica {
	t.Helper()
	cfg := s.svc.cfg
	cfg.Pool = s.server(t, 20)
	r := replica{svc: New(cfg), ids: identity.New(cfg.Pool, nil, identity.Config{WebURL: "https://w.example.test", Box: s.box})}
	none := func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) error { return nil }
	r.ids.SetDeprovisionDeps(identity.DeprovisionDeps{RevokeAccess: none, EndAgentRuns: none,
		TerminateSessions: session.New(cfg.Pool).TerminateUserSessions, EndSupportAccess: r.svc.AccountDeleted})
	r.inst = instance.New(cfg.Pool, r.ids, nil, r.svc, nil)
	return r
}

// TestRemovalMeetsEverything: on three servers the right of a person is taken away while
// the account is deleted, the person is signed out at home, asks for more access and ends
// one, and owners decide about the requests of that person and revoke the access. Each way
// gets through or finds that another one was first: nobody is told to come back later, as
// after a deadlock (40P01, an error of its own) or a wait that was given up. What is left
// gives no access. Without the deletion the right is gone.
func TestRemovalMeetsEverything(t *testing.T) {
	const rounds = 30
	s := newStand(t)
	olaf := s.browser(s.newStaff(t, "Olaf"))
	var servers [3]replica
	for i := range servers {
		servers[i] = s.replica(t)
	}
	first, second, third := servers[0], servers[1], servers[2]
	c, d := dbtest.NewTenant(t, s.pool, "c"), dbtest.NewTenant(t, s.pool, "d")
	in := func(org uuid.UUID) func(*NewRequest) { return func(in *NewRequest) { in.OrgID = org } }
	removed := 0
	for round := range rounds {
		s.staff = s.newStaff(t, "Sam")
		email := s.emailOf(t, s.staff)
		inA, inC := s.waiting(t), s.active(t, in(c.ID))
		ways := map[string]func() error{
			"removal":   func() error { return first.inst.RemoveAdmin(olaf, s.staff.String()) },
			"removal 2": func() error { return third.inst.RemoveAdmin(olaf, s.staff.String()) },
			"sign-out": func() error {
				return third.ids.RevokeUserSessions(context.Background(), s.home, s.staff, identity.ReasonIdP)
			},
			"approval": func() error {
				_, err := first.svc.Approve(context.Background(), owner(s.a.ID, s.a.Owner), inA.ID)
				return err
			},
			"denial": func() error {
				_, err := second.svc.Deny(context.Background(), owner(s.a.ID, s.second), inA.ID)
				return err
			},
			"revocation": func() error {
				_, err := third.svc.Revoke(context.Background(), owner(c.ID, c.Owner), inC.ID)
				return err
			},
			"end": func() error {
				_, err := second.svc.End(context.Background(), principal.Principal{UserID: s.staff}, inA.ID)
				return err
			},
			"request": func() error { _, err := second.svc.RequestAccess(s.as(s.staff), s.ask(in(d.ID))); return err },
		}
		if round%2 == 0 {
			ways["deletion"] = func() error { return second.inst.DeleteUser(olaf, email) }
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for name, way := range ways {
			wg.Go(func() {
				<-start
				time.Sleep(rand.N(20 * time.Millisecond)) //nolint:gosec // each is the first one now and then
				err := way()
				for _, late := range []error{apperr.ErrNotFound, apperr.ErrFailedPrecondition, apperr.ErrPermissionDenied} {
					if errors.Is(err, late) && name != "deletion" {
						return
					}
				}
				assert.NoError(t, err, "round %d: %s", round, name)
			})
		}
		close(start)
		wg.Wait()
		require.False(t, t.Failed())
		left := one[int](t, s, "SELECT count(*) FROM users WHERE id = $1", s.staff)
		require.Equal(t, round%2, left)
		require.Zero(t, one[int](t, s, "SELECT count(*) FROM users WHERE id = $1 AND instance_admin", s.staff))
		require.Zero(t, one[int](t, s, "SELECT count(*) FROM support_access_request WHERE status = 'pending'"))
		require.Zero(t, one[int](t, s, "SELECT count(*) FROM membership WHERE support_request_id IS NOT NULL AND disabled_at IS NULL AND expires_at > now()"))
		events := one[int](t, s, "SELECT count(*) FROM audit_event WHERE org_id IS NULL AND action = 'instance.admin.remove' AND target_id = $1", s.staff.String())
		require.LessOrEqual(t, events, 1)
		require.GreaterOrEqual(t, events, left, "one event of the removal")
		removed += events
	}
	t.Logf("the removal came through in %d of %d rounds", removed, rounds)
}
