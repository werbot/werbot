package identity

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/identity/webauthntest"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// signInStand is an organization with a provider and the owner olga, whose
// session is ctx, and bob.
type signInStand struct {
	svc      *Service
	pool     *pgxpool.Pool
	org, bob uuid.UUID
	ctx      context.Context
	totp     string // bob's TOTP secret, if any
}

func newSignInStand(t *testing.T, role string, sso, factor bool) signInStand {
	t.Helper()
	svc, pool, _ := newTestService(t)
	s := signInStand{svc: svc, pool: pool, org: seedOrg(t, pool, "Acme")}
	seedProvider(t, pool, s.org, "Corp", true)
	seedUser(t, pool, s.org, "olga", principal.RoleOwner)
	s.bob = seedUser(t, pool, s.org, "bob", role)
	s.ctx, _ = loginCtx(t, svc, "olga")
	enforceSSO(t, pool, s.org, sso)
	if factor {
		s.totp = dbtest.Fixture{}.TOTP(t, pool, svc.cfg.Box, s.bob)
	}
	return s
}

func (s signInStand) login() (LoginResult, error) {
	return s.svc.Login(context.Background(), "bob@example.com", testPassword, "test")
}

// policyChange is a change after which bob may not use the password: commit is
// the use case, hold its effect in a transaction the test keeps open.
type policyChange struct {
	role   string // bob's before the change
	sso    bool   // the setting before the change
	commit func(signInStand) error
	hold   func(*testing.T, signInStand, pgx.Tx) error
}

var policyChanges = map[string]policyChange{
	"sso_enforced on": {role: principal.RoleMember,
		commit: func(s signInStand) error { return setSSO(s.ctx, s.svc, true) },
		hold: func(t *testing.T, s signInStand, tx pgx.Tx) error { // as UpdateSettings
			p, err := principal.Require(s.ctx)
			require.NoError(t, err)
			if _, err := newStore(tx).LockOrgSettings(s.ctx, s.org); err != nil {
				return err
			}
			return writeSSOEnforced(s.ctx, newStore(tx), p, false, true)
		}},
	"owner demoted": {role: principal.RoleOwner, sso: true,
		commit: func(s signInStand) error { return s.svc.UpdateMemberRole(s.ctx, s.bob, principal.RoleMember) },
		hold: func(t *testing.T, s signInStand, tx pgx.Tx) error { // as UpdateMemberRole
			p, err := principal.Require(s.ctx)
			require.NoError(t, err)
			st := newStore(tx)
			if _, err := lockTarget(s.ctx, st, p, s.bob); err != nil {
				return err
			}
			if err := st.UpdateMemberRole(s.ctx, dbq.UpdateMemberRoleParams{OrgID: s.org, UserID: s.bob, Role: principal.RoleMember}); err != nil {
				return err
			}
			return endFormerOwnerSessions(s.ctx, st, s.org, s.bob, principal.RoleOwner, principal.RoleMember)
		}},
}

// opened fails unless the held sign-in got a session: the change that follows
// must have one to end.
func opened(token string, err error) error {
	if err == nil && token == "" {
		return errors.New("no session")
	}
	return err
}

// TestPasswordLoginDuringPolicyChange: a password login that meets the change
// leaves no session, whichever commits first.
func TestPasswordLoginDuringPolicyChange(t *testing.T) {
	for name, c := range policyChanges {
		t.Run(name+", change first", func(t *testing.T) {
			s := newSignInStand(t, c.role, c.sso, false)
			var res LoginResult
			err := lockedDuring(t, s.pool, func() (err error) { res, err = s.login(); return err }, "",
				func(tx pgx.Tx) error { return c.hold(t, s, tx) }, nothing)
			require.ErrorIs(t, err, errInvalidCredentials, "the login waits and answers as for a wrong password")
			assert.Equal(t, LoginResult{}, res)
			assert.Zero(t, sessionsOf(t, s.pool, s.bob))
		})
		t.Run(name+", login first", func(t *testing.T) {
			s := newSignInStand(t, c.role, c.sso, false)
			require.NoError(t, lockedDuring(t, s.pool, func() error { return c.commit(s) }, "", func(tx pgx.Tx) error {
				res, _, err := s.svc.passwordSession(t.Context(), tx, s.bob, s.org, credentials{Email: "bob@example.com", PasswordHash: testPasswordHash()}, "test")
				return opened(res.Token, err)
			}, nothing))
			assert.Equal(t, 1, loginAudits(t, s.pool)-1, "control: the login committed") // olga's is the other
			assert.Zero(t, sessionsOf(t, s.pool, s.bob), "the change waits and ends the session")
		})
	}
}

// TestSecondFactorDuringPolicyChange: the same for the second factor of a
// password login that waited while the change was made.
func TestSecondFactorDuringPolicyChange(t *testing.T) {
	for name, c := range policyChanges {
		t.Run(name+", change first", func(t *testing.T) {
			s := newSignInStand(t, c.role, c.sso, true)
			res, err := s.login()
			require.NoError(t, err)
			proof := MFAProof{TOTP: codeAt(t, s.totp, currentStep())}
			err = lockedDuring(t, s.pool, func() error {
				_, err := s.svc.CompleteMFA(context.Background(), res.MFAToken, proof, "test")
				return err
			}, "",
				func(tx pgx.Tx) error { return c.hold(t, s, tx) }, nothing)
			require.ErrorIs(t, err, ErrSSORequired)
			assert.Zero(t, sessionsOf(t, s.pool, s.bob))
			assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM totp_secret WHERE last_step > 0"), "the factor is not spent")
		})
		t.Run(name+", second factor first", func(t *testing.T) {
			s := newSignInStand(t, c.role, c.sso, true)
			res, err := s.login()
			require.NoError(t, err)
			proof := MFAProof{TOTP: codeAt(t, s.totp, currentStep())}
			require.NoError(t, lockedDuring(t, s.pool, func() error { return c.commit(s) }, "", func(tx pgx.Tx) error {
				who, err := newStore(tx).GetMFALoginToken(t.Context(), hashSecret(res.MFAToken))
				if err != nil {
					return err
				}
				return opened(s.svc.mfaSession(t.Context(), tx, who, res.MFAToken, proof, factorTOTP, "test"))
			}, nothing))
			assert.Equal(t, 1, loginAudits(t, s.pool)-1, "control: the login committed")
			assert.Zero(t, sessionsOf(t, s.pool, s.bob), "the change waits and ends the session")
		})
	}
}

// TestParallelLoginsDoNotWait: a password login ends while another one of the
// same user is still open.
func TestParallelLoginsDoNotWait(t *testing.T) {
	s := newSignInStand(t, principal.RoleMember, false, false)
	tx, err := s.pool.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.WithoutCancel(t.Context())) //nolint:errcheck // a no-op after Commit
	res, _, err := s.svc.passwordSession(t.Context(), tx, s.bob, s.org, credentials{Email: "bob@example.com", PasswordHash: testPasswordHash()}, "test")
	require.NoError(t, opened(res.Token, err))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	res, err = s.svc.Login(ctx, "bob@example.com", testPassword, "test")
	require.NoError(t, err, "the second login waits for the first")
	assert.NotEmpty(t, res.Token)
	require.NoError(t, tx.Commit(t.Context()))
	assert.Equal(t, 2, sessionsOf(t, s.pool, s.bob))
}

// TestPasswordLoginDuringProviderLogin: a provider login may change the user
// (LockUser), so a password login waits for the end of its transaction; then
// both have their session.
func TestPasswordLoginDuringProviderLogin(t *testing.T) {
	s := newSignInStand(t, principal.RoleMember, false, false)
	ref := linkRef(s.pool, s.org, seedProvider(t, s.pool, s.org, "Second", true))
	require.NoError(t, lockedDuring(t, s.pool, func() error { _, err := s.login(); return err }, "",
		func(tx pgx.Tx) error {
			if _, err := s.svc.linkExternal(t.Context(), tx, ref, s.bob, externalIn("sub-bob", "bob@example.com")); err != nil {
				return err
			}
			return opened(s.svc.externalSession(t.Context(), tx, ref, s.bob, "", "test"))
		}, nothing))
	assert.Equal(t, 2, sessionsOf(t, s.pool, s.bob))
}

// TestParallelProviderLoginsChangeRole: two provider logins of one user whose
// mapping changes the role: the second waits for the user before it holds the
// membership, so the first changes the role without a deadlock.
func TestParallelProviderLoginsChangeRole(t *testing.T) {
	s := newSignInStand(t, principal.RoleMember, false, false)
	ref := linkRef(s.pool, s.org, seedProvider(t, s.pool, s.org, "Second", true), roleRule(principal.RoleAdmin))
	in := externalIn("sub-bob", "bob@example.com") // claims no role: member
	require.NoError(t, lockedDuring(t, s.pool, func() error { _, err := s.svc.ExternalLogin(context.Background(), ref, in, "test"); return err },
		"the first login changes the role without a deadlock",
		func(tx pgx.Tx) error { return newStore(tx).LockUser(t.Context(), s.bob) },
		func(tx pgx.Tx) error {
			role, err := s.svc.linkExternal(t.Context(), tx, ref, s.bob, roleIn(in, principal.RoleAdmin))
			assert.Equal(t, principal.RoleAdmin, role, "control: the first login changed the role")
			return err
		}))
	assert.Equal(t, principal.RoleMember, memberRole(t, s.pool, s.org, s.bob), "the second login set it back")
	assert.Equal(t, 1, sessionsOf(t, s.pool, s.bob))
}

// TestSignInDuringMemberRemoval: a member is removed (the membership locked,
// then deleted with what hangs on it) while the member signs in: the sign-in
// waits for the membership before it touches the link or the ceremony, so the
// removal ends without a deadlock and no session opens.
func TestSignInDuringMemberRemoval(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, signInStand) func() error{
		"password": func(_ *testing.T, s signInStand) func() error {
			return func() error { _, err := s.login(); return err }
		},
		"passkey": func(t *testing.T, s signInStand) func() error {
			a := webauthntest.New(t, testOrigin)
			registerPasskey(t, s.svc, principal.Principal{UserID: s.bob, OrgID: s.org, Role: principal.RoleMember}, a)
			res, err := s.login()
			require.NoError(t, err)
			proof := MFAProof{Assertion: a.Get(res.WebAuthnOptions)}
			return func() error {
				_, err := s.svc.CompleteMFA(context.Background(), res.MFAToken, proof, "test")
				return err
			}
		},
		"passkey after a form login": func(t *testing.T, s signInStand) func() error {
			a := webauthntest.New(t, testOrigin)
			p := principal.Principal{UserID: s.bob, OrgID: s.org, Role: principal.RoleMember}
			registerPasskey(t, s.svc, p, a)
			res, err := s.svc.ExternalLogin(t.Context(), formRef(t, s.svc, p), externalIn("sub-bob", "bob@example.com"), "test")
			require.NoError(t, err)
			proof := MFAProof{Assertion: a.Get(res.WebAuthnOptions)}
			return func() error {
				_, err := s.svc.CompleteMFA(context.Background(), res.MFAToken, proof, "test")
				return err
			}
		},
		"provider": func(t *testing.T, s signInStand) func() error {
			ref := linkRef(s.pool, s.org, seedProvider(t, s.pool, s.org, "Second", true))
			in := externalIn("sub-bob", "bob@example.com")
			_, err := extLogin(t, s.svc, ref, in)
			require.NoError(t, err, "control: bob is linked")
			return func() error { _, err := s.svc.ExternalLogin(context.Background(), ref, in, "test"); return err }
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSignInStand(t, principal.RoleMember, false, false)
			err := lockedDuring(t, s.pool, prepare(t, s), "the removal ends without a deadlock",
				lock("SELECT 1 FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE", s.org, s.bob),
				lock("DELETE FROM membership WHERE org_id = $1 AND user_id = $2", s.org, s.bob))
			require.ErrorIs(t, err, ErrMembershipDisabled)
			assert.Zero(t, sessionsOf(t, s.pool, s.bob))
		})
	}
}

// TestPasswordLoginDuringAccountDeletion: a login that meets the deletion of
// the account waits for it before it locks the membership, and opens nothing.
func TestPasswordLoginDuringAccountDeletion(t *testing.T) {
	s := newDeletionStand(t)
	err := lockedDuring(t, s.pool, func() error {
		_, err := s.svc.Login(context.Background(), "alice@example.com", testPassword, "test")
		return err
	}, "the deletion ends without a deadlock", s.locked, s.deleted)
	require.ErrorIs(t, err, ErrMembershipDisabled)
	assert.False(t, s.exists(t))
	assert.Equal(t, 1, s.removals(t, s.org))
}
