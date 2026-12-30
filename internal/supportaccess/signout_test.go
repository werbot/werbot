package supportaccess

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
)

// resetPassword sets a new password for staff by the emailed link.
func (s *stand) resetPassword(t *testing.T) error {
	t.Helper()
	require.NoError(t, s.ids.RequestPasswordReset(t.Context(), s.emailOf(t, s.staff)))
	mails := s.mails(t)
	link := mails[len(mails)-1].Data["url"]
	return s.ids.ResetPassword(t.Context(), link[strings.LastIndex(link, "/")+1:], "new correct horse")
}

// TestForcedSignOut: after their own organization has signed staff out, the access is
// over, and a new request gives a new one, which the next sign-out ends again. That
// another person of that organization is signed out, or staff by the customer, ends
// nothing.
func TestForcedSignOut(t *testing.T) {
	s := newLossStand(t)
	r := s.active(t)
	signOut := func(org, user uuid.UUID) {
		t.Helper()
		require.NoError(t, s.system(func(tx pgx.Tx) error {
			return s.ids.RevokeSessions(t.Context(), tx, org, user, identity.ReasonIdP)
		}))
	}
	signOut(s.home, one[uuid.UUID](t, s, "SELECT id FROM users WHERE name = 'Olaf'"))
	signOut(s.a.ID, s.staff)
	require.NoError(t, s.svc.Expire(t.Context()))
	_, err := s.ids.Membership(t.Context(), s.a.ID, s.staff)
	require.NoError(t, err)
	require.Equal(t, r, s.now(t, r.ID))

	signOut(s.home, s.staff)
	_, err = s.ids.Membership(t.Context(), s.a.ID, s.staff)
	require.Error(t, err)
	require.NoError(t, s.svc.Expire(t.Context()))
	require.Equal(t, "ended", s.now(t, r.ID).Status)
	again := s.active(t)
	_, err = s.ids.Membership(t.Context(), s.a.ID, s.staff)
	require.NoError(t, err)
	signOut(s.home, s.staff)
	_, err = s.ids.Membership(t.Context(), s.a.ID, s.staff)
	require.Error(t, err, "signed out for the second time")
	require.NoError(t, s.svc.Expire(t.Context()))
	require.Equal(t, "ended", s.now(t, again.ID).Status)
}

// TestForcedSignOutAfterAnother: a forced sign-out counts from its own time, also when
// another one was recorded after its transaction had begun: a sign-in between the two
// does not last.
func TestForcedSignOutAfterAnother(t *testing.T) {
	s := newLossStand(t)
	var between time.Time
	require.NoError(t, s.system(func(tx pgx.Tx) error {
		if err := s.atHome(tx); err != nil { // now() of it is from here
			return err
		}
		require.NoError(t, s.system(func(tx pgx.Tx) error { return losses["signed out"](s, tx) }))
		between = one[time.Time](t, s, "SELECT clock_timestamp()")
		return losses["signed out"](s, tx)
	}))
	assert.True(t, one[bool](t, s, "SELECT sessions_revoked_at >= $3 FROM membership WHERE org_id = $1 AND user_id = $2", s.home, s.staff, between))
}

// TestLossesEndOnce: staff loses the right twice, in every order of two ways, with a
// run of the job between them and without. The access ends once: one event, with the
// first reason and the time of the first loss.
func TestLossesEndOnce(t *testing.T) {
	inTx := func(way string) func(s *stand) error {
		return func(s *stand) error {
			return s.system(func(tx pgx.Tx) error { return losses[way](s, tx) })
		}
	}
	base := newLossStand(t)
	olaf := one[uuid.UUID](t, base, "SELECT id FROM users WHERE name = 'Olaf'")
	ways := map[string]struct {
		reason string
		lose   func(s *stand) error
	}{
		"disabled":       {"requester_disabled", inTx("disabled")},
		"signed out":     {"requester_signed_out", inTx("signed out")},
		"no admin":       {"requester_not_admin", inTx("no admin")},
		"password reset": {"requester_signed_out", func(s *stand) error { return s.resetPassword(t) }},
		"removed":        {"requester_removed", func(s *stand) error { return s.ids.RemoveMember(s.as(olaf), s.staff) }},
	}
	for first, a := range ways {
		for second, b := range ways {
			for _, run := range []bool{false, true} {
				s := *base
				s.staff = s.newStaff(t, "Kim")
				r := s.active(t)
				require.NoError(t, a.lose(&s), first)
				over := one[time.Time](t, &s, "SELECT expires_at FROM membership WHERE support_request_id = $1", r.ID)
				if run {
					require.NoError(t, s.svc.Expire(t.Context()))
				}
				if err := b.lose(&s); first == "removed" && second != "no admin" && second != "password reset" {
					require.ErrorIs(t, err, apperr.ErrNotFound, "control: no member any more")
				} else {
					require.NoError(t, err, "%s, then %s", first, second)
				}
				require.NoError(t, s.svc.Expire(t.Context()))
				var ends []event
				for _, e := range s.events(t, &s.a.ID) {
					if e.TargetID == r.ID.String() && e.Action != "support_access.request" && e.Action != "support_access.start" {
						ends = append(ends, e)
					}
				}
				require.Len(t, ends, 1, "%s, then %s, %v", first, second, run)
				assert.Equal(t, []any{"support_access.end", a.reason, nil}, []any{ends[0].Action, ends[0].Data["reason"], ends[0].Data["access_lost"]}, "%s, then %s", first, second)
				assert.WithinDuration(t, over, s.now(t, r.ID).ExpiresAt, 0)
			}
		}
	}
}

// TestClosedAfterLoss: whoever closes the request after staff has lost the right, the
// journals say why the access was over, and the request when.
func TestClosedAfterLoss(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		close  func(s *stand, r Request) error
		action string
		data   map[string]any
		inBoth bool
	}{
		"revoke": {func(s *stand, r Request) error {
			_, err := s.svc.Revoke(ctx, owner(s.a.ID, s.a.Owner), r.ID)
			return err
		}, "support_access.revoke", map[string]any{"access_lost": "requester_disabled"}, false},
		"end": {func(s *stand, r Request) error {
			_, err := s.svc.End(ctx, principal.Principal{UserID: s.staff}, r.ID)
			return err
		}, "support_access.end", map[string]any{"reason": "ended", "access_lost": "requester_disabled"}, true},
		"the time": {func(s *stand, r Request) error {
			if _, err := s.sys.Exec(ctx, "UPDATE support_access_request SET expires_at = now() WHERE id = $1", r.ID); err != nil {
				return err
			}
			return s.svc.Expire(ctx)
		}, "support_access.end", map[string]any{"reason": "expired", "access_lost": "requester_disabled"}, false},
		"the job": {func(s *stand, _ Request) error { return s.svc.Expire(ctx) },
			"support_access.end", map[string]any{"reason": "requester_disabled"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLossStand(t)
			r := s.active(t)
			require.NoError(t, s.system(func(tx pgx.Tx) error { return losses["disabled"](s, tx) }))
			over := one[time.Time](t, s, "SELECT expires_at FROM membership WHERE support_request_id = $1", r.ID)
			inInstance := len(s.events(t, nil))
			require.NoError(t, c.close(s, r))
			assert.WithinDuration(t, over, s.now(t, r.ID).ExpiresAt, 0)
			with := func(key string, value any) map[string]any {
				out := map[string]any{"support_request_id": r.ID.String(), key: value}
				for k, v := range c.data {
					out[k] = v
				}
				return out
			}
			last := s.lastEvent(t)
			assert.Equal(t, c.action, last.Action)
			assert.Equal(t, with("requester_name", s.name), last.Data)
			instance := s.events(t, nil)[inInstance:]
			if !c.inBoth {
				assert.Empty(t, instance)
				return
			}
			require.Len(t, instance, 1)
			assert.Equal(t, with("org_id", s.a.ID.String()), instance[0].Data)
		})
	}
}

// TestEndNotBeforeStart: the transaction that takes the right away began before the
// approval. The history has an access without a length, not one that ended before it
// started.
func TestEndNotBeforeStart(t *testing.T) {
	s := newLossStand(t)
	r := s.waiting(t)
	tx, err := s.sys.Begin(t.Context()) // now() of it is from here
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // done on success
	_, err = s.svc.Approve(t.Context(), owner(s.a.ID, s.a.Owner), r.ID)
	require.NoError(t, err)
	require.NoError(t, losses["signed out"](s, tx))
	require.NoError(t, tx.Commit(t.Context()))
	started := s.now(t, r.ID).StartedAt
	require.True(t, one[bool](t, s, "SELECT expires_at < $2 FROM membership WHERE support_request_id = $1", r.ID, started), "control")
	require.NoError(t, s.svc.Expire(t.Context()))
	got := s.now(t, r.ID)
	assert.Equal(t, "ended", got.Status)
	assert.WithinDuration(t, *started, got.ExpiresAt, 0)
}

// TestEndWithoutMembership: a request whose membership is gone still closes.
func TestEndWithoutMembership(t *testing.T) {
	s := newStand(t)
	r := s.active(t)
	s.exec(t, "DELETE FROM membership WHERE support_request_id = $1", r.ID)
	got, err := s.svc.Revoke(t.Context(), owner(s.a.ID, s.a.Owner), r.ID)
	require.NoError(t, err)
	assert.Equal(t, "revoked", got.Status)
}

// TestForcedSignOutMeetsSwitch: staff switches to the customer while their own
// organization signs them out and has ended the session that the switch replaces. The
// switch waits for the temporary membership, without a deadlock, and leads nowhere.
func TestForcedSignOutMeetsSwitch(t *testing.T) {
	s := newLossStand(t)
	s.active(t)
	now := time.Now()
	p := principal.Principal{UserID: s.staff, OrgID: s.home, Role: principal.RoleOwner, AuthMethod: principal.AuthMethodCookie, MFAAt: &now,
		SessionID: one[uuid.UUID](t, s, "INSERT INTO user_session (token_hash, user_id, org_id, expires_at, mfa_at) VALUES ('x', $1, $2, now() + interval '1 hour', now()) RETURNING id", s.staff, s.home)}
	toCustomer := func() error {
		_, err := s.ids.SwitchOrganization(principal.With(context.Background(), p), s.a.ID, "test")
		return err
	}
	var done <-chan error
	none := func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) error { return nil }
	s.ids.SetDeprovisionDeps(identity.DeprovisionDeps{RevokeAccess: none, EndAgentRuns: none,
		TerminateSessions: func(ctx context.Context, tx pgx.Tx, org, user uuid.UUID, reason string) (int, int, error) {
			done = s.started(t, toCustomer)
			assert.Empty(t, done, "it waits")
			return session.New(s.pool).TerminateUserSessions(ctx, tx, org, user, reason)
		}})
	require.NoError(t, s.system(func(tx pgx.Tx) error { return losses["signed out"](s, tx) }))
	require.ErrorIs(t, <-done, apperr.ErrNotFound)
	assert.Zero(t, one[int](t, s, "SELECT count(*) FROM user_session WHERE user_id = $1", s.staff))
}

// TestForcedSignOutKeepsOffAccount: a forced sign-out does not wait for the account of
// staff, which the deletion of the account locks before the memberships.
func TestForcedSignOutKeepsOffAccount(t *testing.T) {
	s := newLossStand(t)
	r := s.active(t)
	held, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer held.Rollback(context.Background()) //nolint:errcheck // only held a lock
	_, err = held.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR UPDATE", s.staff)
	require.NoError(t, err)
	require.NoError(t, s.system(func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), "SET LOCAL lock_timeout = '5s'"); err != nil {
			return err
		}
		return losses["signed out"](s, tx)
	}))
	require.NotZero(t, one[int](t, s, "SELECT count(*) FROM membership WHERE support_request_id = $1 AND disabled_at IS NOT NULL", r.ID))
}
