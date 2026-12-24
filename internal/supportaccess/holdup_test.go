package supportaccess

import (
	"context"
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
	"github.com/werbot/werbot/internal/platform/principal"
)

// What somebody has for as long as it likes: $1 is the organization, $2 staff.
const (
	heldOrg   = "SELECT FROM organization WHERE id = $1 AND $2::uuid IS NOT NULL FOR SHARE"
	heldQueue = "SELECT pg_advisory_xact_lock_shared(support_end_queue($1, $2))"
	heldRow   = "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR KEY SHARE"    // as an approval, a vote, a binding or a ticket
	heldSign  = "SELECT FROM user_session WHERE org_id = $1 AND user_id = $2 FOR KEY SHARE"  // as the ticket of a web terminal
	heldAgent = "SELECT FROM agent WHERE org_id = $1 AND sponsor_user_id = $2 FOR KEY SHARE" // as its run
)

// elsewhere is staff with an access to a, and with a request or an access to c, an
// organization of quinn, which comes after a in every order of locks.
type elsewhere struct {
	*stand
	c, quinn uuid.UUID
	inA, inC Request
	browser  principal.Principal // a sign-in of staff at home
}

func newElsewhere(t *testing.T, inC func(*stand, *testing.T, ...func(*NewRequest)) Request) *elsewhere {
	t.Helper()
	e := &elsewhere{stand: newLossStand(t)}
	for e.c.String() <= e.a.ID.String() {
		e.c = dbtest.Org(t, e.pool)
	}
	e.quinn = dbtest.User(t, e.pool, e.c, principal.RoleOwner)
	e.inA, e.inC = e.active(t), inC(e.stand, t, func(in *NewRequest) { in.OrgID = e.c })
	var err error
	e.browser, err = e.signedIn(t.Context(), e.home)
	require.NoError(t, err)
	e.exec(t, "INSERT INTO agent (org_id, sponsor_user_id, name) VALUES ($1, $2, 'ci')", e.home, e.staff)
	return e
}

// hold keeps the lock sql of staff in org until release.
func (s *stand) hold(t *testing.T, sql string, org uuid.UUID) (release func()) {
	t.Helper()
	tx, err := dbtest.SystemPool(t, s.pool).Begin(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(t.Context(), sql, org, s.staff)
	require.NoError(t, err)
	return func() { _ = tx.Rollback(context.Background()) }
}

// events of the end of r in the audit log of its organization.
func (s *stand) endsOf(t *testing.T, r Request) (out []string) {
	t.Helper()
	for _, e := range s.events(t, &r.OrgID) {
		if e.TargetID == r.ID.String() && e.Action != "support_access.request" && e.Action != "support_access.approve" && e.Action != "support_access.start" {
			out = append(out, e.Action)
		}
	}
	return out
}

// TestNothingHoldsUpRevoke: whatever staff, or a second person who owns another
// organization, does there, at home or with the account of staff, an owner of a ends the
// access to a. Each way is made to wait by a lock that nobody gives back before the access
// is over, so it keeps what it has locked until then. Only the clean-up may be left to
// the job. A way that has to end several accesses, or has more to do after that, gives up
// by itself (busy) and changes nothing.
func TestNothingHoldsUpRevoke(t *testing.T) {
	inTx := func(fn func(e *elsewhere, tx pgx.Tx) error) func(*elsewhere, *testing.T) error {
		return func(e *elsewhere, _ *testing.T) error {
			return e.system(func(tx pgx.Tx) error { return fn(e, tx) })
		}
	}
	deleteAccount := inTx(func(e *elsewhere, tx pgx.Tx) error {
		var email string
		if err := tx.QueryRow(context.Background(), "SELECT email FROM users WHERE id = $1", e.staff).Scan(&email); err != nil {
			return err
		}
		_, err := e.ids.DeleteUser(context.Background(), tx, email)
		return err
	})
	lose := func(way string) func(*elsewhere, *testing.T) error {
		return inTx(func(e *elsewhere, tx pgx.Tx) error { return losses[way](e.stand, tx) })
	}
	resets := func(e *elsewhere, t *testing.T) error { return e.resetPassword(t) }
	active := (*stand).active
	for name, c := range map[string]struct {
		inC  func(*stand, *testing.T, ...func(*NewRequest)) Request
		held string
		at   func(e *elsewhere) uuid.UUID
		way  func(e *elsewhere, t *testing.T) error
		busy bool
	}{
		"asks a again": {active, heldOrg, inA, func(e *elsewhere, _ *testing.T) error { _, err := e.create(e.ask()); return err }, false},
		"ends its access to a": {active, heldRow, inA, func(e *elsewhere, _ *testing.T) error {
			_, err := e.svc.End(context.Background(), principal.Principal{UserID: e.staff}, e.inA.ID)
			return err
		}, false},
		"c is deleted": {active, heldOrg, inC, func(e *elsewhere, t *testing.T) error {
			_, err := e.lifecycle(e.ids.RevokeOrgSessions).DeleteByAdmin(context.Background(), e.olaf(t), e.c)
			return err
		}, false},
		"c denies": {(*stand).waiting, heldOrg, inC, func(e *elsewhere, _ *testing.T) error {
			_, err := e.svc.Deny(context.Background(), owner(e.c, e.quinn), e.inC.ID)
			return err
		}, false},
		"c revokes beside votes and bindings": {active, heldRow, inC, func(e *elsewhere, _ *testing.T) error {
			_, err := e.svc.Revoke(context.Background(), owner(e.c, e.quinn), e.inC.ID)
			return err
		}, false},
		"switches to a": {active, heldSign, home, func(e *elsewhere, _ *testing.T) error {
			_, err := e.ids.SwitchOrganization(principal.With(context.Background(), e.browser), e.a.ID, "test")
			return err
		}, false},
		"account deleted, agent":     {active, heldAgent, home, deleteAccount, false},
		"account deleted, start":     {active, heldQueue, inC, deleteAccount, true},
		"account deleted, votes":     {active, heldRow, inC, deleteAccount, true},
		"disabled at home":           {active, heldQueue, inC, lose("disabled"), true},
		"disabled at home, sign-in":  {active, heldSign, home, lose("disabled"), false},
		"signed out at home":         {active, heldQueue, inC, lose("signed out"), true},
		"no admin any more":          {active, heldQueue, inC, lose("no admin"), true},
		"password reset, start":      {active, heldQueue, inC, resets, true},
		"password reset, sign-in":    {active, heldSign, home, resets, true},
		"password reset, membership": {active, "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE", home, resets, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newElsewhere(t, c.inC)
			release := e.hold(t, c.held, c.at(e))
			done := e.started(t, func() error { return c.way(e, t) })
			require.Empty(t, done, "control: it waits")

			var got Request
			begin, ended := time.Now(), make(chan error, 1)
			go func() {
				var err error
				got, err = e.svc.Revoke(context.Background(), owner(e.a.ID, e.a.Owner), e.inA.ID)
				ended <- err
			}()
			assert.Eventually(t, func() bool { _, err := e.ids.Membership(context.Background(), e.a.ID, e.staff); return err != nil },
				5*time.Second, 5*time.Millisecond, "nobody is let in any more")
			t.Logf("the access was over after %v", time.Since(begin))
			err := <-ended
			t.Logf("Revoke took %v", time.Since(begin))
			assert.Less(t, time.Since(begin), 10*time.Second, "2 for a way that gives up, 3 for the clean-up")
			if name == "ends its access to a" {
				require.ErrorIs(t, err, ErrNotActive, "it is over already")
			} else {
				require.NoError(t, err)
				assert.Equal(t, statusRevoked, got.Status)
			}
			_, err = e.ids.Membership(t.Context(), e.a.ID, e.staff)
			require.Error(t, err, "nobody is let in any more")

			if c.busy {
				err := <-done
				assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(apperr.Busy(err)), "%v", err)
				assert.Equal(t, statusActive, e.now(t, e.inC.ID).Status, "nothing is half done")
				for _, org := range []uuid.UUID{e.c, e.home} {
					_, err = e.ids.Membership(t.Context(), org, e.staff)
					require.NoError(t, err)
				}
				release()
			} else {
				release()
				<-done
			}
			require.NoError(t, e.svc.Expire(t.Context()))
			assert.Contains(t, []string{statusRevoked, statusEnded}, e.now(t, e.inA.ID).Status)
			assert.Zero(t, e.members(t, e.inA))
			assert.Len(t, e.endsOf(t, e.inA), 1)
		})
	}
}

func inA(e *elsewhere) uuid.UUID  { return e.a.ID }
func inC(e *elsewhere) uuid.UUID  { return e.c }
func home(e *elsewhere) uuid.UUID { return e.home }

// TestLossTakesTwoSeconds: whoever is disabled at home while a start holds up the end of
// each of two accesses, one after the other and each for less than the limit, is not
// disabled, and the commit says so after the limit of all of them together.
func TestLossTakesTwoSeconds(t *testing.T) {
	e := newElsewhere(t, (*stand).active)
	releaseA, releaseC := e.hold(t, heldQueue, e.a.ID), e.hold(t, heldQueue, e.c)
	done := e.started(t, func() error { return e.system(func(tx pgx.Tx) error { return losses["disabled"](e.stand, tx) }) })
	begin := time.Now() // the limit has begun just before
	time.Sleep(1500*time.Millisecond - time.Since(begin))
	releaseA()
	time.AfterFunc(1500*time.Millisecond, releaseC)
	err := <-done
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(apperr.Busy(err)), "%v", err)
	assert.Greater(t, time.Since(begin), 1700*time.Millisecond)
	assert.Less(t, time.Since(begin), 2900*time.Millisecond, "not one limit for each")
	_, err = e.ids.Membership(t.Context(), e.home, e.staff)
	require.NoError(t, err)
	assert.Equal(t, statusActive, e.now(t, e.inA.ID).Status)
}

// TestDeletionWaitsWithNothing: while the deletion of the account waits for a session
// start of staff in a, it has locked neither the temporary membership, which the start
// may still need, nor an owner of a.
func TestDeletionWaitsWithNothing(t *testing.T) {
	s := newLossStand(t)
	s.active(t)
	email := s.emailOf(t, s.staff)
	release := s.hold(t, heldQueue, s.a.ID)
	done := s.started(t, func() error {
		return s.system(func(tx pgx.Tx) error { _, err := s.ids.DeleteUser(context.Background(), tx, email); return err })
	})
	for name, user := range map[string]uuid.UUID{"staff": s.staff, "owner": s.a.Owner} {
		require.NoError(t, s.system(func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE NOWAIT", s.a.ID, user)
			return err
		}), name)
	}
	require.Empty(t, done, "control: it waits")
	release()
	require.NoError(t, <-done)
}

// TestCustomerDisablesSupport: SCIM of the customer disables staff although calls of staff
// that refer to its membership never leave a gap, and the job does the rest.
func TestCustomerDisablesSupport(t *testing.T) {
	s := newStand(t)
	r := s.active(t)
	release := s.hold(t, heldRow, s.a.ID)
	require.NoError(t, s.system(func(tx pgx.Tx) error {
		return s.ids.Deprovision(t.Context(), tx, s.a.ID, s.staff, identity.ReasonSCIM, "scim:1")
	}))
	_, err := s.ids.Membership(t.Context(), s.a.ID, s.staff)
	require.Error(t, err)
	release()
	require.NoError(t, s.svc.Expire(t.Context()))
	assert.Zero(t, s.members(t, r))
}

// TestAskAfterTheEnd: a command of staff that waits until its access is over is refused
// with a reason.
func TestAskAfterTheEnd(t *testing.T) {
	s := newStand(t)
	r := s.active(t)
	w := s.newStarter(t, s.a.ID, s.server(t, 4))
	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // done on success
	_, err = tx.Exec(t.Context(), "WITH m AS (DELETE FROM membership WHERE support_request_id = $1) UPDATE support_access_request SET status = 'revoked' WHERE id = $1", r.ID)
	require.NoError(t, err)
	done := s.started(t, func() error { return w.asks(context.Background(), 0) })
	require.Empty(t, done, "control: it waits")
	require.NoError(t, tx.Commit(t.Context()))
	require.ErrorIs(t, <-done, apperr.ErrPermissionDenied)
}
