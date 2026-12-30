package identity

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

const (
	nextPassword = "another horse battery"
	nextEmail    = "moved@example.com"
)

// passwordStand is an organization with bob, whose browser session is ctx and
// whose CLI session is cli; home is another organization of his.
type passwordStand struct {
	svc                 *Service
	pool                *pgxpool.Pool
	mails               *dbtest.Mails
	org, home, bob, cli uuid.UUID
	ctx                 context.Context
}

func newPasswordStand(t *testing.T) passwordStand {
	t.Helper()
	svc, pool, mails := newTestService(t)
	s := passwordStand{svc: svc, pool: pool, mails: mails, org: seedOrg(t, pool, "Acme"), home: seedOrg(t, pool, "Home")}
	seedUser(t, pool, s.org, "olga", principal.RoleOwner)
	s.bob = seedUser(t, pool, s.org, "bob", principal.RoleMember)
	join(t, pool, s.home, s.bob, principal.RoleMember)
	s.ctx = principal.With(context.Background(), sessionOf(t, svc, sessionIn(t, svc, pool, s.bob, s.org)))
	s.cli = dbtest.Fixture{OrgID: s.org}.MCPSession(t, pool, s.bob, dbtest.Agent(t, pool, s.org, s.bob, "ops"))
	return s
}

// accountChange replaces the password or the email, run by someone other than
// the operation it meets; bob signs in with email and password afterwards, and
// left is the number of his sessions that stay.
type accountChange struct {
	prepare         func(*testing.T, passwordStand) func() error
	conns           int64 // the connection of its transaction (dbtest.Ready)
	email, password string
	left            int
}

var accountChanges = map[string]accountChange{
	"reset": {email: "bob@example.com", password: nextPassword, conns: 1, prepare: func(t *testing.T, s passwordStand) func() error {
		require.NoError(t, s.svc.RequestPasswordReset(t.Context(), "bob@example.com"))
		raw := strings.TrimPrefix(s.mails.Of("password_reset")[0].Data["url"], resetURLPrefix)
		return func() error { return s.svc.ResetPassword(context.Background(), raw, nextPassword) }
	}},
	"new password": {email: "bob@example.com", password: nextPassword, conns: 2, left: 1, prepare: func(_ *testing.T, s passwordStand) func() error {
		return func() error { return s.svc.ChangePassword(s.ctx, testPassword, nextPassword) }
	}},
	"new email": {email: nextEmail, password: testPassword, conns: 1, prepare: func(t *testing.T, s passwordStand) func() error {
		raw := requestEmailChange(s.ctx, t, s.svc, s.mails, nextEmail)
		return func() error { return s.svc.ConfirmEmailChange(context.Background(), raw) }
	}},
}

// The rows at which an operation stops inside its transaction: a new password
// or email, after it has ended the browser sessions, at the CLI session; a
// sign-in, before it opens the session, at the membership.
const (
	cliGate    = "SELECT 1 FROM cli_session WHERE id = $1 FOR UPDATE"
	memberGate = "SELECT 1 FROM membership WHERE user_id = $1 FOR UPDATE"
	orgGate    = "SELECT 1 FROM organization WHERE name = $1 FOR UPDATE"
)

// oldPasswordUse is what someone who knows the old password and email does:
// prepare is run before the account changes, and refused answers the operation
// that meets the change too late.
type oldPasswordUse struct {
	prepare func(*testing.T, passwordStand) func() error
	gate    string
	arg     func(passwordStand) any
	refused error
}

func bobOf(s passwordStand) any { return s.bob }

var signIns = map[string]oldPasswordUse{
	"password login": {gate: memberGate, arg: bobOf, refused: errInvalidCredentials,
		prepare: func(_ *testing.T, s passwordStand) func() error { return s.login }},
	"password login before the second factor": {gate: memberGate, arg: bobOf, refused: errInvalidCredentials,
		prepare: func(t *testing.T, s passwordStand) func() error {
			dbtest.Fixture{}.TOTP(t, s.pool, s.svc.cfg.Box, s.bob)
			return s.login
		}},
	"second factor": {gate: memberGate, arg: bobOf, refused: errInvalidToken,
		prepare: func(t *testing.T, s passwordStand) func() error {
			secret := dbtest.Fixture{}.TOTP(t, s.pool, s.svc.cfg.Box, s.bob)
			res, err := s.svc.Login(t.Context(), "bob@example.com", testPassword, "test")
			require.NoError(t, err)
			proof := MFAProof{TOTP: codeAt(t, secret, currentStep())}
			return func() error {
				_, err := s.svc.CompleteMFA(context.Background(), res.MFAToken, proof, "test")
				return err
			}
		}},
	"invitation": {gate: orgGate, arg: func(passwordStand) any { return "Other" }, refused: errInvalidCredentials,
		prepare: func(t *testing.T, s passwordStand) func() error {
			seedUser(t, s.pool, seedOrg(t, s.pool, "Other"), "oscar", principal.RoleOwner)
			ctx, _ := loginCtx(t, s.svc, "oscar")
			raw := invite(ctx, t, s.svc, s.mails, "bob@example.com", principal.RoleMember)
			return func() error {
				token, err := s.svc.AcceptInvite(context.Background(), AcceptInput{Token: raw, Password: testPassword}, "test")
				return opened(token, err)
			}
		}},
	"switch": {gate: memberGate, arg: bobOf, refused: apperr.ErrUnauthenticated,
		prepare: func(t *testing.T, s passwordStand) func() error {
			p := sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, s.bob, s.org))
			return func() error {
				_, err := s.svc.SwitchOrganization(principal.With(context.Background(), p), s.home, "test")
				return err
			}
		}},
}

func (s passwordStand) login() error {
	_, err := s.svc.Login(context.Background(), "bob@example.com", testPassword, "test")
	return err
}

// requireChanged checks that the sessions of bob that c keeps stay and nothing
// else the old password and email opened, and that only the new ones sign in.
func (s passwordStand) requireChanged(t *testing.T, c accountChange) {
	t.Helper()
	assert.Equal(t, c.left, sessionsOf(t, s.pool, s.bob), "browser sessions")
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM cli_session WHERE user_id = $1 AND revoked_at IS NULL", s.bob), "CLI sessions")
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM one_time_token WHERE user_id = $1 AND kind = 'mfa_login' AND used_at IS NULL", s.bob), "second factor steps")
	require.ErrorIs(t, s.login(), errInvalidCredentials)
	_, err := s.svc.Login(t.Context(), c.email, c.password, "test")
	require.NoError(t, err, "control: the new password and email sign in")
}

// TestSignInDuringAccountChange: a sign-in with the old password and email that
// meets a new one leaves nothing, whichever commits first.
func TestSignInDuringAccountChange(t *testing.T) {
	for by, c := range accountChanges {
		for name, in := range signIns {
			t.Run(name+" before a "+by, func(t *testing.T) {
				s := newPasswordStand(t)
				signIn := in.prepare(t, s)
				change := dbtest.Ready(t, s.svc.pool, c.conns, func(own *pgxpool.Pool) func() error {
					late := s
					late.svc = New(own, s.mails, s.svc.cfg)
					late.svc.SetDeprovisionDeps(s.svc.deprov)
					return c.prepare(t, late)
				})
				first, second := dbtest.InOrder(t, s.pool, signIn, change, in.gate, in.arg(s))
				require.NoError(t, first, "control: the sign-in succeeds")
				require.NoError(t, second)
				s.requireChanged(t, c)
			})
			t.Run(name+" after a "+by, func(t *testing.T) {
				s := newPasswordStand(t)
				signIn, change := in.prepare(t, s), c.prepare(t, s)
				first, second := dbtest.InOrder(t, s.pool, change, signIn, cliGate, s.cli)
				require.NoError(t, first)
				require.ErrorIs(t, second, in.refused)
				s.requireChanged(t, c)
				assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM one_time_token WHERE kind = 'invite' AND used_at IS NOT NULL"),
					"a refused invitation stays unspent")
			})
		}
	}
}

// TestLoginDuringHarmlessChange: a new name of the user and a new email of
// another one do not stop a login.
func TestLoginDuringHarmlessChange(t *testing.T) {
	for name, change := range map[string]string{
		"own name":        "UPDATE users SET name = 'Robert' WHERE login = 'bob'",
		"another's email": "UPDATE users SET email = 'moved@example.com' WHERE login = 'olga'",
	} {
		t.Run(name, func(t *testing.T) {
			s := newPasswordStand(t)
			require.NoError(t, lockedDuring(t, s.pool, s.login, "", lock(change), nothing))
			assert.Equal(t, 2, sessionsOf(t, s.pool, s.bob))
		})
	}
}

// TestSecondFactorAfterAccountChange: a login that waits for its second factor
// ends with the password and email that began it. Nobody else's does.
func TestSecondFactorAfterAccountChange(t *testing.T) {
	for by, c := range accountChanges {
		t.Run(by, func(t *testing.T) {
			s := newPasswordStand(t)
			finish := signIns["second factor"].prepare(t, s)
			_, err := s.pool.Exec(t.Context(), `INSERT INTO one_time_token (token_hash, kind, org_id, user_id, expires_at)
				SELECT '\x01', 'mfa_login', $1, id, now() + interval '5 minutes' FROM users WHERE login = 'olga'`, s.org)
			require.NoError(t, err)
			require.NoError(t, c.prepare(t, s)())
			require.ErrorIs(t, finish(), errInvalidToken)
			s.requireChanged(t, c)
			assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM one_time_token WHERE token_hash = '\\x01' AND used_at IS NULL"), "olga's login goes on")
		})
	}
}

// credentialChanges are the changes that the old password allows, from a
// session of bob (ctx) that the account change they meet ends.
var credentialChanges = map[string]func(s passwordStand, ctx context.Context) error{
	"password": func(s passwordStand, ctx context.Context) error {
		return s.svc.ChangePassword(ctx, testPassword, "attacker horse battery")
	},
	"email": func(s passwordStand, ctx context.Context) error {
		if _, err := s.svc.UpdateProfile(ctx, "bob", "attacker@example.com", testPassword); err != nil {
			return err
		}
		mails := s.mails.Of("email_change")
		return s.svc.ConfirmEmailChange(context.Background(), strings.TrimPrefix(mails[len(mails)-1].Data["url"], emailChangeURLPrefix))
	},
}

// TestCredentialChangeAfterAccountChange: of two changes of one account that
// meet, the one that commits first wins; the other is refused as for a wrong
// password.
func TestCredentialChangeAfterAccountChange(t *testing.T) {
	for by, c := range accountChanges {
		for name, change := range credentialChanges {
			t.Run(name+" after a "+by, func(t *testing.T) {
				s := newPasswordStand(t)
				ctx := principal.With(context.Background(), sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, s.bob, s.home)))
				first, second := dbtest.InOrder(t, s.pool, c.prepare(t, s), func() error { return change(s, ctx) }, cliGate, s.cli)
				require.NoError(t, first)
				require.ErrorIs(t, second, errWrongPassword)
				s.requireChanged(t, c)
			})
		}
	}
}

// TestResetAfterCredentialChange: a reset ends what a new password did; a new
// email voids the links sent to the old one.
func TestResetAfterCredentialChange(t *testing.T) {
	meet := func(t *testing.T, change string) (passwordStand, error) {
		t.Helper()
		s := newPasswordStand(t)
		reset := accountChanges["reset"].prepare(t, s)
		first, second := dbtest.InOrder(t, s.pool, func() error { return credentialChanges[change](s, s.ctx) }, reset, cliGate, s.cli)
		require.NoError(t, first, "control: the old password is still right")
		return s, second
	}
	t.Run("password", func(t *testing.T) {
		s, err := meet(t, "password")
		require.NoError(t, err)
		s.requireChanged(t, accountChanges["reset"])
	})
	t.Run("email", func(t *testing.T) {
		s, err := meet(t, "email")
		require.ErrorIs(t, err, errInvalidToken)
		_, err = s.svc.Login(t.Context(), "attacker@example.com", testPassword, "test")
		require.NoError(t, err, "the password stays")
	})
}
