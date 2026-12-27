package supportaccess

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/instance"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// heldOwners has the owners of an organization, as a change of a role that waits.
const heldOwners = "SELECT FROM membership WHERE org_id = $1 AND $2::uuid IS NOT NULL AND role = 'owner' FOR UPDATE"

// ownPool gives the service a pool of its own with 20 connections.
func (s *stand) ownPool(t *testing.T) {
	t.Helper()
	cfg := s.svc.cfg
	cfg.Pool = s.server(t, 20)
	s.svc = New(cfg)
}

// browser is the context of user, an instance admin, in home with a browser session.
func (s *stand) browser(user uuid.UUID) context.Context {
	return principal.With(context.Background(), principal.Principal{UserID: user, OrgID: s.home, Role: principal.RoleOwner, InstanceAdmin: true, AuthMethod: principal.AuthMethodCookie})
}

// TestRemovalBesideDenials: an owner of a, together with staff, denies the request of
// staff again and again, 45 times at once, while something keeps the organization or its
// owners busy. The right of staff goes all the same.
func TestRemovalBesideDenials(t *testing.T) {
	for name, held := range map[string]string{"organization": heldOrg, "owners": heldOwners} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			s.ownPool(t)
			olaf, r := s.newStaff(t, "Olaf"), s.waiting(t)
			ofOlaf := s.waiting(t, by(olaf))
			release := s.hold(t, held, s.a.ID)
			ctx, stop := context.WithCancel(context.Background())
			var denials sync.WaitGroup
			for range 45 {
				denials.Go(func() {
					for ctx.Err() == nil {
						_, _ = s.svc.Deny(ctx, owner(s.a.ID, s.a.Owner), r.ID)
					}
				})
			}
			time.Sleep(700 * time.Millisecond)
			begin := time.Now()
			err := instance.New(s.svc.cfg.Pool, s.ids, nil, s.svc, nil).RemoveAdmin(s.browser(olaf), s.staff.String())
			took := time.Since(begin)
			stop()
			release()
			denials.Wait()
			require.NoError(t, err)
			t.Logf("it took %v", took)
			assert.Less(t, took, 5*time.Second)
			assert.False(t, one[bool](t, s, "SELECT instance_admin FROM users WHERE id = $1", s.staff))
			assert.Equal(t, "expired", s.now(t, r.ID).Status)
			assert.Equal(t, statusPending, s.now(t, ofOlaf.ID).Status)
			assert.Equal(t, []string{"support_access.request", "support_access.request", "support_access.expire"}, actions(s.events(t, &s.a.ID)))
		})
	}
}

// TestAccountIsFreeSoon: whatever else a decision or a new request waits for, it has the
// account of the requester for two seconds at most. It is refused as busy, changes
// nothing, and gets through later.
func TestAccountIsFreeSoon(t *testing.T) {
	const heldHome = "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE"
	for name, c := range map[string]struct {
		held string
		at   func(*stand) uuid.UUID
		do   func(s *stand, r Request) error
		want string
	}{
		"deny": {heldOwners, func(s *stand) uuid.UUID { return s.a.ID }, func(s *stand, r Request) error {
			_, err := s.svc.Deny(context.Background(), owner(s.a.ID, s.a.Owner), r.ID)
			return err
		}, "denied"},
		"approve": {heldHome, func(s *stand) uuid.UUID { return s.home }, func(s *stand, r Request) error {
			_, err := s.svc.Approve(context.Background(), owner(s.a.ID, s.a.Owner), r.ID)
			return err
		}, statusActive},
		"request": {heldHome, func(s *stand) uuid.UUID { return s.home }, func(s *stand, _ Request) error {
			in := s.ask()
			in.OrgID = s.b.ID
			_, err := s.svc.RequestAccess(s.as(s.staff), in)
			return err
		}, statusPending},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			r := s.waiting(t)
			before, events := dbtest.Rows(t, s.pool, s.a.ID), one[int](t, s, "SELECT count(*) FROM audit_event")
			release := s.hold(t, c.held, c.at(s))
			done := s.started(t, func() error { return c.do(s, r) })
			require.Empty(t, done, "control: it waits")
			begin := time.Now()
			_, err := s.sys.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR NO KEY UPDATE", s.staff)
			require.NoError(t, err)
			assert.Less(t, time.Since(begin), 2500*time.Millisecond)
			err = <-done
			assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(apperr.Busy(err)), "%v", err)
			assert.Equal(t, before, dbtest.Rows(t, s.pool, s.a.ID))
			assert.Equal(t, events, one[int](t, s, "SELECT count(*) FROM audit_event"))
			release()
			if name == "request" { // it would add rows to b
				return
			}
			require.NoError(t, c.do(s, r), "control: later")
			assert.Equal(t, c.want, s.now(t, r.ID).Status)
		})
	}
}

// TestDecisionsTakeTurns: of the decisions in one organization one has a connection, the
// next ones wait without, in order, and are refused after five seconds. A decision in
// another one, and every end of an access, waits for none of them.
func TestDecisionsTakeTurns(t *testing.T) {
	e := newElsewhere(t, (*stand).waiting)
	e.ownPool(t)
	olaf := e.newStaff(t, "Olaf")
	ofOlaf := e.waiting(t, by(olaf))
	second := dbtest.Org(t, e.pool)
	own := e.waiting(t, func(in *NewRequest) { in.OrgID = second })
	ofOlafInC := e.active(t, by(olaf), func(in *NewRequest) { in.OrgID = e.c })
	release := e.hold(t, heldOrg, e.c)
	const n = 12
	refusals := make(chan error, n)
	var began, ends sync.WaitGroup
	begin := time.Now()
	for range n {
		began.Go(func() {
			_, err := e.svc.Deny(context.Background(), owner(e.c, e.quinn), e.inC.ID)
			refusals <- err
		})
	}
	time.Sleep(500 * time.Millisecond)
	assert.EqualValues(t, 1, e.svc.cfg.Pool.Stat().AcquiredConns(), "one of them has a connection")

	at := time.Now()
	_, err := e.svc.Deny(t.Context(), owner(e.a.ID, e.a.Owner), ofOlaf.ID)
	require.NoError(t, err, "a request to another organization")
	assert.Less(t, time.Since(at), time.Second)
	for name, end := range map[string]func() error{
		"the end by an owner": func() error { _, err := e.svc.Revoke(t.Context(), owner(e.a.ID, e.a.Owner), e.inA.ID); return err },
		"the end by an owner of the busy organization": func() error {
			_, err := e.svc.Revoke(t.Context(), owner(e.c, e.quinn), ofOlafInC.ID)
			return err
		},
		"the end by staff": func() error {
			_, err := e.svc.End(t.Context(), principal.Principal{UserID: e.staff}, own.ID)
			return err
		},
		"the job": func() error { return e.svc.Expire(t.Context()) },
	} {
		ends.Go(func() {
			at := time.Now()
			assert.NoError(t, end(), name)
			assert.Less(t, time.Since(at), 4*time.Second, "%s waits for the account only", name)
		})
	}
	ends.Wait()

	began.Wait()
	assert.Less(t, time.Since(begin), 8*time.Second)
	full := 0
	for range n {
		err := <-refusals
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(apperr.Busy(err)), "%v", err)
		if errors.Is(err, dbx.ErrNoPlace) {
			full++
		}
	}
	assert.GreaterOrEqual(t, full, n-7, "without a place")
	assert.Equal(t, statusPending, e.now(t, e.inC.ID).Status)
	release()
	_, err = e.svc.Deny(t.Context(), owner(e.c, e.quinn), e.inC.ID)
	require.NoError(t, err, "control: later")
}

// TestOwnerGoneWhileWaiting: an owner loses the role while the decision waits for its
// turn. It is refused.
func TestOwnerGoneWhileWaiting(t *testing.T) {
	e := newElsewhere(t, (*stand).waiting)
	e.ownPool(t)
	d := dbtest.NewTenant(t, e.pool, "d")
	inD := e.waiting(t, func(in *NewRequest) { in.OrgID = d.ID })
	release := e.hold(t, heldOrg, e.c)
	first := e.started(t, func() error {
		_, err := e.svc.Deny(context.Background(), owner(e.c, e.quinn), e.inC.ID)
		return err
	})
	require.Empty(t, first, "control: it waits")
	next := make(chan error, 1)
	go func() {
		_, err := e.svc.Approve(context.Background(), owner(d.ID, d.Owner), inD.ID)
		next <- err
	}()
	time.Sleep(200 * time.Millisecond)
	e.exec(t, "UPDATE membership SET role = 'member' WHERE org_id = $1 AND user_id = $2", d.ID, d.Owner)
	release()
	require.NoError(t, <-first)
	require.ErrorIs(t, <-next, errNotOwner)
	assert.Equal(t, statusPending, e.now(t, inD.ID).Status)
}

// TestRemovalPassesLaterDecisions: the removal of the right waits for the decision that
// came before it, in the queue of the requester and with nothing locked, the installation
// neither. A decision on another server and a new request that come later wait behind it,
// although the account is free for a moment before, and find the right gone.
func TestRemovalPassesLaterDecisions(t *testing.T) {
	s := newStand(t)
	olaf, r := s.newStaff(t, "Olaf"), s.waiting(t)
	other := New(s.svc.cfg)
	login := dbtest.LoginPool(t, s.pool)
	queued := func(n int) {
		t.Helper()
		require.Eventually(t, func() bool {
			var got int
			return login.QueryRow(t.Context(), `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND objsubid = 2 AND classid = 1465079120
				AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&got) == nil && got == n
		}, 10*time.Second, 2*time.Millisecond, "%d in the queue", n)
	}
	release := s.hold(t, heldOrg, s.a.ID)
	deny := func(svc *Service) func() error {
		return func() error { _, err := svc.Deny(context.Background(), owner(s.a.ID, s.a.Owner), r.ID); return err }
	}
	first := s.started(t, deny(s.svc))
	require.Empty(t, first, "control: it waits for the organization")
	require.NoError(t, s.system(func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), "SET LOCAL lock_timeout = '100ms'"); err != nil {
			return err
		}
		return orgstate.QueueDecision(t.Context(), tx, s.staff)
	}), "decisions stand there together")
	removal, later, request := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	begin := time.Now()
	go func() { removal <- s.removeAdmin(olaf, s.staff) }()
	queued(1)
	require.NoError(t, s.system(func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "SELECT FROM installation FOR UPDATE NOWAIT")
		return err
	}), "the installation is free")
	go func() { later <- deny(other)() }()
	queued(2)
	go func() {
		in := s.ask()
		in.OrgID = s.b.ID
		_, err := New(s.svc.cfg).RequestAccess(s.as(s.staff), in)
		request <- err
	}()
	queued(3)

	require.NoError(t, <-removal)
	release() // the later ones go on
	assert.Less(t, time.Since(begin), 2*time.Second, "one decision has the account for a second here")
	require.ErrorIs(t, <-first, apperr.ErrUnavailable)
	require.ErrorIs(t, <-later, ErrNotPending)
	require.ErrorIs(t, <-request, apperr.ErrPermissionDenied)
	assert.Equal(t, "expired", s.now(t, r.ID).Status)
	assert.Equal(t, 1, one[int](t, s, "SELECT count(*) FROM support_access_request"))
}
