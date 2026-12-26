package identity

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// deletionStand is an organization with the owner olga and the ordinary member
// alice, whose live deletion token is confirm.
type deletionStand struct {
	svc        *Service
	pool       *pgxpool.Pool
	mails      *dbtest.Mails
	org, alice uuid.UUID
	ctx        context.Context
	confirm    string
}

func newDeletionStand(t *testing.T) deletionStand {
	t.Helper()
	svc, pool, q := newTestService(t)
	s := deletionStand{svc: svc, pool: pool, mails: q, org: seedOrg(t, pool, "Acme")}
	seedUser(t, pool, s.org, "olga", principal.RoleOwner)
	s.alice = seedUser(t, pool, s.org, "alice", principal.RoleMember)
	s.ctx, _ = loginCtx(t, svc, "alice")
	s.confirm = deletionToken(s.ctx, t, svc, q)
	return s
}

// otherServer is the service of another server on the same database: only the locks there
// keep it from the changes that s.svc makes, not the places of s.svc.
func (s deletionStand) otherServer() *Service {
	svc := New(s.pool, s.mails, s.svc.cfg)
	svc.deprov = s.svc.deprov
	return svc
}

// deletions are the two ways to delete the account of alice.
var deletions = map[string]func(deletionStand) error{
	"delete": func(s deletionStand) error { return s.deleteAlice() },
	"confirm": func(s deletionStand) error {
		return s.svc.ConfirmAccountDeletion(s.ctx, s.confirm)
	},
}

func (s deletionStand) deleteAlice() error {
	_, err := deleteUser(s.ctx, s.svc, "alice@example.com")
	return err
}

// locked and deleted are the two halves of DeleteUser of alice for lockedDuring.
func (s deletionStand) locked(tx pgx.Tx) error { return ensureDeletable(s.ctx, tx, s.alice) }

func (s deletionStand) deleted(tx pgx.Tx) error {
	_, err := s.svc.DeleteUser(s.ctx, tx, "alice@example.com")
	return err
}

func (s deletionStand) exists(t *testing.T) bool {
	t.Helper()
	return count(t, s.pool, "SELECT count(*) FROM users WHERE id = $1", s.alice) == 1
}

func (s deletionStand) removals(t *testing.T, org uuid.UUID) int {
	t.Helper()
	return count(t, s.pool, "SELECT count(*) FROM audit_event WHERE action = 'member.remove' AND org_id = $1", org)
}

func nothing(pgx.Tx) error { return nil }

// TestDeletionWaitsForNewOwnership: alice accepts an owner invitation or
// creates an organization while the account is deleted: the deletion waits,
// sees the new organization and is refused, so it keeps its owner.
func TestDeletionWaitsForNewOwnership(t *testing.T) {
	for name, remove := range deletions {
		t.Run(name+", owner invitation", func(t *testing.T) {
			s := newDeletionStand(t)
			other := seedOrg(t, s.pool, "Other")
			err := lockedDuring(t, s.pool, func() error { return remove(s) }, "", func(tx pgx.Tx) error {
				return joinInvited(s.ctx, tx, newStore(tx), s.alice, tokenClaims{OrgID: &other, Email: "alice@example.com", Role: principal.RoleOwner})
			}, nothing)
			require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
			assert.ErrorContains(t, err, "sole owner of an organization")
			assert.Equal(t, principal.RoleOwner, memberRole(t, s.pool, other, s.alice))
		})
		t.Run(name+", own organization", func(t *testing.T) {
			s := newDeletionStand(t)
			var own uuid.UUID
			err := lockedDuring(t, s.pool, func() error { return remove(s) }, "", func(tx pgx.Tx) (err error) {
				own, err = s.svc.CreateOrganization(s.ctx, tx, "Own", s.alice)
				return err
			}, nothing)
			require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
			assert.ErrorContains(t, err, "sole owner of an organization")
			assert.Equal(t, principal.RoleOwner, memberRole(t, s.pool, own, s.alice))
		})
	}
}

// TestDeletionAuditsNewMembership: an invitation accepted while DeleteUser
// runs: the deletion waits for it, and the organization that just got the
// member has the event of the removal too.
func TestDeletionAuditsNewMembership(t *testing.T) {
	s := newDeletionStand(t)
	other := seedOrg(t, s.pool, "Other")
	require.NoError(t, lockedDuring(t, s.pool, s.deleteAlice, "", func(tx pgx.Tx) error {
		return joinInvited(s.ctx, tx, newStore(tx), s.alice, tokenClaims{OrgID: &other, Email: "alice@example.com", Role: principal.RoleMember})
	}, nothing))
	assert.False(t, s.exists(t))
	assert.Equal(t, []int{1, 1}, []int{s.removals(t, s.org), s.removals(t, other)})
}

// TestNewMembershipWaitsForDeletion: the other way round: the deletion has
// done its checks. An organization created and an invitation accepted by alice
// wait for it and then fail, leaving nothing.
func TestNewMembershipWaitsForDeletion(t *testing.T) {
	for name, joinOrg := range map[string]func(deletionStand, uuid.UUID) error{
		"own organization": func(s deletionStand, _ uuid.UUID) error {
			return asInstance(s.ctx, s.svc, func(tx pgx.Tx) error {
				_, err := s.svc.CreateOrganization(s.ctx, tx, "Own", s.alice)
				return err
			})
		},
		"invitation": func(s deletionStand, other uuid.UUID) error {
			return asInstance(s.ctx, s.svc, func(tx pgx.Tx) error {
				return joinInvited(s.ctx, tx, newStore(tx), s.alice, tokenClaims{OrgID: &other, Email: "alice@example.com", Role: principal.RoleOwner})
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newDeletionStand(t)
			other := seedOrg(t, s.pool, "Other")
			err := lockedDuring(t, s.pool, func() error { return joinOrg(s, other) }, "the deletion ends", s.locked, s.deleted)
			if name == "own organization" {
				require.EqualError(t, err, "user not found: not found")
			} else {
				pgErr, ok := errors.AsType[*pgconn.PgError](err)
				require.True(t, ok, "%v", err)
				assert.Equal(t, "23503", pgErr.Code, "the account is gone; a deadlock would be 40P01")
			}
			assert.False(t, s.exists(t))
			assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM organization WHERE name = 'Own'"))
			assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM membership WHERE org_id = $1", other))
		})
	}
}

// TestTokensDuringAccountDeletion: every use of a token of alice (deletion,
// reset, email change, second factor) waits for a deletion of the account before it touches
// the token, so the cascade reaches the token without a deadlock, and then
// finds no token.
func TestTokensDuringAccountDeletion(t *testing.T) {
	for name, tc := range map[string]struct {
		admin   bool // alice is an instance admin, not the last one
		prepare func(t *testing.T, s deletionStand) (use func() error)
	}{
		"deletion": {prepare: func(_ *testing.T, s deletionStand) func() error {
			return func() error { return s.svc.ConfirmAccountDeletion(s.ctx, s.confirm) }
		}},
		"deletion of an instance admin": {admin: true, prepare: func(_ *testing.T, s deletionStand) func() error {
			return func() error { return s.svc.ConfirmAccountDeletion(s.ctx, s.confirm) }
		}},
		"password reset": {prepare: func(t *testing.T, s deletionStand) func() error {
			s.mails.Reset()
			raw := requestReset(t, s.svc, s.mails)
			return func() error { return s.svc.ResetPassword(s.ctx, raw, "new correct horse") }
		}},
		"email change": {prepare: func(t *testing.T, s deletionStand) func() error {
			raw := requestEmailChange(s.ctx, t, s.svc, s.mails, "new@example.com")
			return func() error { return s.svc.ConfirmEmailChange(context.Background(), raw) }
		}},
		"second factor": {prepare: func(t *testing.T, s deletionStand) func() error {
			secret := dbtest.Fixture{}.TOTP(t, s.pool, s.svc.cfg.Box, s.alice)
			raw, code := loginMFA(t, s.svc).MFAToken, codeAt(t, secret, currentStep())
			return func() error {
				_, err := s.svc.CompleteMFA(s.ctx, raw, MFAProof{TOTP: code}, "test")
				return err
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newDeletionStand(t)
			if tc.admin {
				setInstanceAdmin(t, s.pool, s.alice, true)
				setInstanceAdmin(t, s.pool, seedUser(t, s.pool, s.org, "bob", principal.RoleMember), true)
			}
			err := lockedDuring(t, s.pool, tc.prepare(t, s), "the cascade reaches the token without a deadlock", s.locked, s.deleted)
			assert.ErrorIs(t, err, apperr.ErrNotFound)
			assert.False(t, s.exists(t))
			assert.Equal(t, 1, s.removals(t, s.org))
		})
	}
}

// TestDeleteUserTwice: the second of two deletions of one account waits for
// the first and finds no user, so its caller audits nothing.
func TestDeleteUserTwice(t *testing.T) {
	s := newDeletionStand(t)
	err := lockedDuring(t, s.pool, s.deleteAlice, "the first deletion ends", s.locked, s.deleted)
	assert.ErrorIs(t, err, apperr.ErrNotFound)
	assert.Equal(t, 1, s.removals(t, s.org))
}

// TestDeletionTokenOnce: two confirmations with one token at the same time:
// one deletes the account, the other finds nothing.
func TestDeletionTokenOnce(t *testing.T) {
	s := newDeletionStand(t)
	second := make(chan error, 1)
	first := lockedDuring(t, s.pool, func() error { return s.svc.ConfirmAccountDeletion(s.ctx, s.confirm) }, "",
		func(tx pgx.Tx) error { return newStore(tx).LockUser(s.ctx, s.alice) },
		func(pgx.Tx) error {
			go func() { second <- s.otherServer().ConfirmAccountDeletion(s.ctx, s.confirm) }()
			login := dbtest.LoginPool(t, s.pool)
			require.Eventually(t, func() bool {
				return count(t, login, "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'") == 2
			}, 10*time.Second, 10*time.Millisecond, "both wait for the account")
			return nil
		})
	errs := []error{first, <-second}
	if errs[0] != nil {
		errs[0], errs[1] = errs[1], errs[0]
	}
	require.NoError(t, errs[0], "one of them deletes the account")
	assert.ErrorIs(t, errs[1], apperr.ErrNotFound)
	assert.False(t, s.exists(t))
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM audit_event WHERE action = 'profile.delete'"))
}

// TestInvalidDeletionTokenLocksNobody: an unknown token and the token of
// another user are refused at once while both accounts are locked elsewhere,
// and leave the other user's token usable.
func TestInvalidDeletionTokenLocksNobody(t *testing.T) {
	s := newDeletionStand(t)
	seedUser(t, s.pool, s.org, "bob", principal.RoleMember)
	bob, _ := loginCtx(t, s.svc, "bob")
	held, err := s.pool.Begin(t.Context())
	require.NoError(t, err)
	defer held.Rollback(context.WithoutCancel(t.Context())) //nolint:errcheck // a no-op after Rollback
	require.NoError(t, lock("SELECT 1 FROM users FOR UPDATE")(held))

	ctx, cancel := context.WithTimeout(bob, 10*time.Second)
	defer cancel()
	assert.ErrorIs(t, s.svc.ConfirmAccountDeletion(ctx, "unknown"), apperr.ErrNotFound)
	assert.ErrorIs(t, s.svc.ConfirmAccountDeletion(ctx, s.confirm), apperr.ErrNotFound)
	require.NoError(t, held.Rollback(t.Context()))
	require.NoError(t, s.svc.ConfirmAccountDeletion(s.ctx, s.confirm), "control: alice's own token")
}

// TestAccountDeletionDuringExternalLogin: an account deletion that starts in
// the middle of an external login waits for it: the login ends without a
// deadlock, also when it changes the role by the mapping and proves no email.
func TestAccountDeletionDuringExternalLogin(t *testing.T) {
	t.Run("instance admin at the link", func(t *testing.T) {
		s := newAdminStand(t)
		ref := linkRef(s.pool, s.org, seedProvider(t, s.pool, s.org, "corp", true))
		link, done := ref.Link, make(chan error, 1)
		ref.Link = func(ctx context.Context, tx pgx.Tx, userID uuid.UUID, subject string) error {
			if err := link(ctx, tx, userID, subject); err != nil {
				return err
			}
			go func() { _, err := deleteUser(s.ctx, s.svc, "alice@example.com"); done <- err }()
			endsOrWaits(t, s.pool, done)
			return nil
		}
		token, err := extLogin(t, s.svc, ref, externalIn("sub-alice", "alice@example.com"))
		require.NoError(t, err)
		assert.NotEmpty(t, token)
		require.NoError(t, <-done, "the deletion ends after the login")
		assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM users WHERE id = $1", s.alice))
	})
	t.Run("role changed, email not verified", func(t *testing.T) {
		s := newDeletionStand(t)
		ref := linkRef(s.pool, s.org, seedProvider(t, s.pool, s.org, "corp", true), roleRule(principal.RoleAdmin))
		in := externalIn("sub-alice", "alice@example.com")
		_, err := extLogin(t, s.svc, ref, in)
		require.NoError(t, err, "control: alice is linked")
		in.EmailVerified = false
		in = roleIn(in, principal.RoleAdmin)
		require.NoError(t, lockedDuring(t, s.pool, s.deleteAlice, "the login opens its session without a deadlock",
			func(tx pgx.Tx) error {
				role, err := s.svc.linkExternal(s.ctx, tx, ref, s.alice, in)
				assert.Equal(t, principal.RoleAdmin, role, "control: the login changed the membership")
				return err
			},
			func(tx pgx.Tx) error {
				_, err := s.svc.externalSession(s.ctx, tx, ref, s.alice, principal.RoleAdmin, "ua")
				return err
			}))
		assert.False(t, s.exists(t))
	})
}
